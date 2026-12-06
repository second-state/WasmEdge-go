package wasmedge

// #include "shims.h"
import "C"
import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"
)

// ExportedFunction pairs an exported function name with its borrowed
// [*FunctionType].
type ExportedFunction struct {
	Name string
	Type *FunctionType
}

// VM wraps WasmEdge_VMContext and provides a high-level facade to load,
// validate, instantiate, register, and execute WebAssembly modules.
type VM struct {
	h cHandle[*C.WasmEdge_VMContext]
	// reg.mu also guards keptBy and keptBySweepAt.
	reg                *vmRegistry
	storeRegistrations *storeRegistrations
	executorHooks      *executorHooks
	runMode            RunMode
	legacyElements     bool
	// isolated reports whether the VM keeps its modules to itself, which a
	// VM in RunModeLazyJIT does. See RunMode.
	isolated bool
	// loaderReset guards the native loader, which Cleanup resets and a
	// borrowed Loader can use.
	loaderReset sync.RWMutex
	// statsCost is the cost limit of the VM's statistics, which their views
	// share.
	statsCost *costLimit
	// keptBy holds the registrations of the other stores that registered
	// modules of the VM, which keep the VM alive. See recordKeptBy.
	keptBy        map[weak.Pointer[storeRegistrations]]struct{}
	keptBySweepAt int
	// store is the store of WithStore, which the VM keeps alive.
	store *Store
}

// vmRegistry holds the views of the modules registered in a VM, and the view
// of its active module. The GC cleanup of the VM closes the views, so the
// registry must not refer to the VM. After that, the binding can delete the
// modules that imported from the VM's modules.
type vmRegistry struct {
	mu          sync.Mutex
	moduleViews map[string]*nativeLifetime
	// importViews holds the views of the VM's own import modules, such as
	// its WASI module, that the store does not hold under their names.
	// Another VM registered its own module under each such name first.
	// Unlike the module of a stale registration, native code deletes such a
	// module only when one of these events occurs:
	//   - Cleanup runs.
	//   - The binding deletes the VM.
	//   - The VM unregisters the name while it has no module of its own
	//     registered under the name.
	importViews map[string]*nativeLifetime
	// instances holds the names under which the VM instantiated and
	// registered modules of its own. To unregister a name, native code
	// deletes such a module. If there is no such module, it deletes the VM's
	// own built-in or plugin module of that name.
	instances map[string]struct{}
	// detached holds the views that the VM detached and still invalidates,
	// which waits for the leases on them.
	detached []*nativeLifetime
	active   atomic.Pointer[nativeLifetime]
}

// closeCollected closes the views of a collected VM, which has no users, and
// returns them. The cleanup closes their links after it deletes the VM.
func (r *vmRegistry) closeCollected() []*nativeLifetime {
	r.mu.Lock()
	views := slices.Concat(slices.Collect(maps.Values(r.moduleViews)), slices.Collect(maps.Values(r.importViews)))
	r.moduleViews, r.importViews = nil, nil
	r.mu.Unlock()
	views = append(views, r.active.Load())
	for _, view := range views {
		view.markClosed()
	}
	return views
}

// closeLinks closes the links of views whose modules the VM deleted natively
// before the call. See nativeLifetime.closeLinks.
func closeLinks(views []*nativeLifetime) {
	for _, view := range views {
		view.closeLinks()
	}
}

type vmOptions struct {
	cfg   *Config
	store *Store
}

// VMOption configures a [*VM] during [NewVM].
type VMOption func(*vmOptions)

// WithConfig supplies a [*Config] to [NewVM].
func WithConfig(cfg *Config) VMOption {
	return func(o *vmOptions) { o.cfg = cfg }
}

// WithStore supplies an external [*Store] to [NewVM]. The VM keeps a Go
// reference to store for its lifetime. While the store is attached to the VM,
// [Store.Close] returns [ErrResourceInUse]. For the store of another VM, such
// as one from [VM.Store], [Store.Close] of the view does nothing. [VM.Close]
// of that VM returns ErrResourceInUse instead.
//
// A VM that keeps its modules to itself takes no store. No VM takes the store
// of such a VM. In both cases, [NewVM] returns [ErrWrongVMWorkflow]. See
// [RunMode].
func WithStore(store *Store) VMOption {
	return func(o *vmOptions) { o.store = store }
}

func deleteVM(ptr *C.WasmEdge_VMContext) {
	exec := C.WasmEdge_VMGetExecutorContext(ptr)
	releaseExecutor(exec)
	forgetWASIModule(ptr)
	storeNameStorage.Lock()
	defer storeNameStorage.Unlock()
	C.WasmEdge_VMDelete(ptr)
}

// vmWASIModule returns the WASI module of the VM, if any. The VM deletes this
// module on Cleanup and on the deletion of the VM.
func vmWASIModule(ptr *C.WasmEdge_VMContext) *C.WasmEdge_ModuleInstanceContext {
	return C.WasmEdge_VMGetImportModuleContext(ptr, C.enum_WasmEdge_HostRegistration(HostRegistrationWASI))
}

func forgetWASIModule(ptr *C.WasmEdge_VMContext) {
	if mPtr := vmWASIModule(ptr); mPtr != nil {
		wasiModules.Delete(mPtr)
	}
}

// vmSettings are the settings of a configuration that decide how the binding
// tracks a VM.
type vmSettings struct {
	mode           RunMode
	legacyElements bool
	// stats reports whether the executor of the VM has statistics.
	stats bool
}

func readVMSettings(cfg *C.WasmEdge_ConfigureContext) vmSettings {
	if cfg == nil {
		return vmSettings{mode: RunModeInterpreter}
	}
	return vmSettings{
		mode:           RunMode(C.WasmEdge_ConfigureGetRunMode(cfg)),
		legacyElements: legacyElements(cfg),
		stats:          configEnablesStatistics(cfg),
	}
}

// isolated reports whether the VM keeps its modules to itself. See RunMode.
func (s vmSettings) isolated() bool {
	return s.mode == RunModeLazyJIT
}

// NewVM creates an owned [*VM] configured with opts.
func NewVM(opts ...VMOption) (*VM, error) {
	var vo vmOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&vo)
		}
	}
	var cfgPtr *C.WasmEdge_ConfigureContext
	if vo.cfg != nil {
		var err error
		cfgPtr, err = vo.cfg.h.acquireRLock()
		if err != nil {
			return nil, err
		}
		defer vo.cfg.h.releaseRLock()
	}
	// The settings decide whether the VM can take a store. NewVM reads them
	// again below, at a point where the configuration cannot change.
	settings := readVMSettings(cfgPtr)
	var storePtr *C.WasmEdge_StoreContext
	var releaseStore func()
	var existing []string
	registrations := newStoreRegistrations()
	if vo.store != nil {
		switch {
		case !vo.store.made():
			return nil, ErrClosed
		case settings.isolated():
			return nil, errIsolated("WithStore")
		case vo.store.registration.isolated:
			return nil, errIsolated("WithStore of the store of such a VM")
		}
		var err error
		storePtr, err = vo.store.h.acquireRLock()
		if err != nil {
			return nil, err
		}
		defer vo.store.h.releaseRLock()
		// The GC cleanup of the VM keeps only the native store. The reason
		// is that store can keep the VM alive through a registration of a
		// module of the VM. A cleanup that keeps store then cannot run. The
		// VM itself keeps store.
		releaseStore, err = vo.store.h.retainNative()
		if err != nil {
			return nil, err
		}
		registrations = vo.store.registration
	}
	endReset, err := registrations.lockForNewVM()
	if err != nil {
		if releaseStore != nil {
			releaseStore()
		}
		return nil, err
	}
	defer endReset()
	createWASILoggers()

	// Native code registers the built-in modules of the VM in a shared store
	// under the names that are free. The deletion of a module frees its name,
	// so a deletion waits until native code creates the VM. As a result, the
	// names in use keep their modules, which are not the VM's.
	if storePtr != nil {
		storeNameStorage.RLock()
		existing = storeNamesLocked(storePtr)
	}
	// Native code copies the configuration, whose settings the binding
	// tracks, so the configuration must not change between the read and the
	// copy. Unlike the addition of the built-in modules to a shared store
	// above, the copy waits for no Go code.
	if vo.cfg != nil {
		vo.cfg.mu.RLock()
		settings = readVMSettings(cfgPtr)
	}
	var ptr *C.WasmEdge_VMContext
	if vo.store == nil || !settings.isolated() {
		ptr = C.WasmEdge_VMCreate(cfgPtr, storePtr)
	}
	if vo.cfg != nil {
		vo.cfg.mu.RUnlock()
	}
	if storePtr != nil {
		storeNameStorage.RUnlock()
	}
	pluginMu.RUnlock()
	if ptr == nil {
		if releaseStore != nil {
			releaseStore()
		}
		if vo.store != nil && settings.isolated() {
			return nil, errIsolated("WithStore")
		}
		return nil, ErrAllocationFailed
	}
	if vo.store == nil {
		registrations.isolated = settings.isolated()
	}
	reg := &vmRegistry{
		moduleViews: make(map[string]*nativeLifetime),
		importViews: make(map[string]*nativeLifetime),
		instances:   make(map[string]struct{}),
	}
	vm := &VM{
		reg:                reg,
		keptBy:             make(map[weak.Pointer[storeRegistrations]]struct{}),
		keptBySweepAt:      registrationSweep,
		storeRegistrations: registrations,
		executorHooks:      &executorHooks{},
		runMode:            settings.mode,
		legacyElements:     settings.legacyElements,
		isolated:           settings.isolated(),
		statsCost:          &costLimit{},
		store:              vo.store,
	}
	vm.reg.active.Store(&nativeLifetime{temporary: true})
	// The VM always passes its own statistics to its executor.
	var cost *costLimit
	if settings.stats {
		cost = vm.statsCost
	}
	trackExecutor(C.WasmEdge_VMGetExecutorContext(ptr), vm.executorHooks, settings.mode == RunModeLazyJIT, cost)
	vm.h.initOwned(vm, ptr, func(ptr *C.WasmEdge_VMContext) {
		views := reg.closeCollected()
		deleteVM(ptr)
		closeLinks(views)
		if releaseStore != nil {
			releaseStore()
		}
	}, func() {
		if releaseStore != nil {
			releaseStore()
		} else {
			// Native code deleted the VM's own store with the VM.
			registrations.clear()
		}
		vm.reg.mu.Lock()
		vm.executorHooks = nil
		vm.reg.mu.Unlock()
	})
	vm.recordBuiltIns(ptr, existing)
	return vm, nil
}

// Close releases the native WasmEdge_VMContext. From the VM's own callback,
// Close returns [ErrWrongVMWorkflow]. From another callback, it also returns
// ErrWrongVMWorkflow while a call holds a lease on the VM's modules. While a
// Close from another callback closes the modules, a call that starts to use
// them fails with [ErrResourceInUse].
//
// Close returns [ErrResourceInUse] while an [Executor] uses the statistics of
// the VM, through [WithStatistics] and [VM.Statistics]. It also returns
// ErrResourceInUse while another VM uses the store of the VM, through
// [WithStore] and [VM.Store].
func (vm *VM) Close() error {
	if vm == nil || vm.reg == nil { // a zero VM, which NewVM did not make
		return nil
	}
	// While a callback pauses the views of the VM, no operation of the VM
	// runs.
	err := vm.h.closeReserving(func(ptr *C.WasmEdge_VMContext) {
		closingViews()
		active := vm.reg.active.Load()
		active.waitClosed()
		views := vm.detachModuleViews()
		deleteVM(ptr)
		closeLinks(append(views, active))
	}, func(ptr *C.WasmEdge_VMContext) bool {
		return bool(C.wasmedgego_InExecutorCallback(C.WasmEdge_VMGetExecutorContext(ptr)))
	}, vm.pauseIdleViews)
	if err == nil {
		vm.dropDeleted()
	}
	return err
}

// gateAccess is a kind of access to the executor gate of a VM.
type gateAccess uint8

const (
	callAccess gateAccess = iota // a call
	// exclusiveAccess is for an operation that can replace modules. It is
	// also for an operation that native code runs under the exclusive lock of
	// the VM, such as a registration. That lock waits for the calls of the VM
	// and blocks reads of its metadata.
	exclusiveAccess
	stateAccess // a read of the active module
)

// lock takes the gate of the VM's executor for access. A host callback does
// not wait for the gate, because its caller can hold one of these:
//   - a lease on one of the VM's modules, which an exclusive operation that
//     holds the gate, or waits for it, can wait for
//   - a gate that the holder of this gate waits for through a callback of its
//     own
func (vm *VM) lock(ptr *C.WasmEdge_VMContext, access gateAccess) (func(), error) {
	exec := C.WasmEdge_VMGetExecutorContext(ptr)
	if !inAnyCallback() {
		switch access {
		case callAccess:
			return lockExecution(exec), nil
		case exclusiveAccess:
			return lockExclusiveExecution(exec), nil
		default:
			return lockVMState(exec), nil
		}
	}
	var unlock func()
	var ok bool
	switch access {
	case callAccess:
		unlock, ok = lockExecutionInCallback(exec)
	case exclusiveAccess:
		unlock, ok = tryLockExclusiveExecution(exec)
	default:
		unlock, ok = tryLockVMState(exec)
	}
	if !ok {
		return nil, ErrWrongVMWorkflow
	}
	return unlock, nil
}

// lockWithModule takes the gate of the VM exclusively. If ast is not nil, it
// also leases ast, for native code that writes ast in place if write is true.
// See lockTogether. releaseAST ends only the lease of ast.
func (vm *VM) lockWithModule(ptr *C.WasmEdge_VMContext, ast *ASTModule, write bool) (astPtr *C.WasmEdge_ASTModuleContext, unlock, releaseAST func(), err error) {
	if ast == nil {
		unlock, err = vm.lock(ptr, exclusiveAccess)
		return nil, unlock, func() {}, err
	}
	if inAnyCallback() { // which waits for neither
		if astPtr, releaseAST, err = ast.leaseWith(nil, write, gateLease{}); err != nil {
			return nil, nil, nil, err
		}
		if unlock, err = vm.lock(ptr, exclusiveAccess); err != nil {
			releaseAST()
			return nil, nil, nil, err
		}
		return astPtr, unlock, releaseAST, nil
	}
	state := lookupExecutor(C.WasmEdge_VMGetExecutorContext(ptr))
	if astPtr, releaseAST, err = ast.leaseWith(nil, write, gateLease{gate: &state.execution, write: true}); err != nil {
		return nil, nil, nil, err
	}
	state.vmState.Lock()
	return astPtr, state.unlockExclusive, releaseAST, nil
}

// acquireOperation acquires the VM for an operation that takes the executor
// gate. Such an operation can also take the native VM lock. For this reason,
// acquireOperation returns ErrWrongVMWorkflow in a callback of the VM's own
// executor.
func (vm *VM) acquireOperation() (*C.WasmEdge_VMContext, error) {
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	if C.wasmedgego_InExecutorCallback(C.WasmEdge_VMGetExecutorContext(ptr)) {
		vm.h.releaseRLock()
		return nil, ErrWrongVMWorkflow
	}
	return ptr, nil
}

// resetActiveView closes the view of the active instance and puts a new view
// in its place. The caller must have exclusive access to the executor.
func (vm *VM) resetActiveView() {
	vm.reg.active.Load().invalidate()
	vm.reg.active.Store(&nativeLifetime{temporary: true})
}

func (vm *VM) activePin() nativeViewOwner {
	return nativeViewOwner{owner: vm, life: vm.reg.active.Load()}
}

// pauseIdleViews pauses the views of the VM's modules for an operation of a
// host callback that closes them. The callback cannot wait for the leases on
// the views, because its own caller can hold one. For example, the caller can
// hold a lease on the module of a function reference that it passes. A paused
// view gets no new lease, so the operation also does not wait when it closes
// the view.
//
// pauseIdleViews returns a function that resumes the views if the operation
// fails later. If a call holds a lease on one of the views, it pauses none of
// them and returns ErrWrongVMWorkflow. The caller excludes the operations of
// the VM that pause views themselves.
func (vm *VM) pauseIdleViews() (resume func(), err error) {
	vm.reg.mu.Lock()
	defer vm.reg.mu.Unlock()
	views := map[*nativeLifetime]struct{}{vm.reg.active.Load(): {}}
	for _, view := range vm.reg.moduleViews {
		views[view] = struct{}{}
	}
	for _, view := range vm.reg.importViews {
		views[view] = struct{}{}
	}
	for _, view := range vm.reg.detached {
		views[view] = struct{}{}
	}
	var paused []*nativeLifetime
	resume = func() {
		for _, view := range paused {
			view.resume()
		}
	}
	for view := range views {
		if !view.pauseIdle() {
			resume()
			return nil, ErrWrongVMWorkflow
		}
		paused = append(paused, view)
	}
	return resume, nil
}

// closingViews runs when an operation starts to close views of a VM's
// modules. In a host callback, it runs after the operation finds no lease on
// the views and pauses them. Tests replace it.
var closingViews = func() {}

// pauseActiveView pauses the view of the active module. It returns a function
// that resumes the view, or resets it if the active module changed. WasmEdge
// creates the replacement while the previous instance is still alive. For
// this reason, a changed pointer identifies a replacement, even if the
// invocation of the new module failed.
func (vm *VM) pauseActiveView(ctx context.Context, ptr *C.WasmEdge_VMContext) (func(), error) {
	previous := C.WasmEdge_VMGetActiveModule(ptr)
	view := vm.reg.active.Load()
	if err := view.pause(ctx); err != nil {
		return nil, err
	}
	return func() {
		if previous != C.WasmEdge_VMGetActiveModule(ptr) {
			vm.resetActiveView()
			return
		}
		view.resume()
	}, nil
}

// detachModuleViews closes the views of the VM's modules, waits until no
// call uses them, and returns them. It is for an operation that deletes the
// modules natively and then closes the links of the views. The caller
// excludes the operations of the VM with h or with the exclusive gate. A
// Close from a callback can still read the views under reg.mu.
func (vm *VM) detachModuleViews() []*nativeLifetime {
	vm.reg.mu.Lock()
	views := slices.Concat(slices.Collect(maps.Values(vm.reg.moduleViews)), slices.Collect(maps.Values(vm.reg.importViews)))
	vm.reg.moduleViews = make(map[string]*nativeLifetime)
	vm.reg.importViews = make(map[string]*nativeLifetime)
	vm.reg.detached = append(vm.reg.detached, views...)
	vm.reg.mu.Unlock()
	vm.waitDetached(views)
	return views
}

// waitDetached closes views that the VM detached and waits until no call
// uses them. It is for an operation that deletes their modules natively and
// then closes their links. Until then, pauseIdleViews includes the views. The
// reason is that a host callback whose caller holds a lease on one cannot
// wait for the gate of the VM.
func (vm *VM) waitDetached(views []*nativeLifetime) {
	for _, view := range views {
		view.waitClosed()
	}
	vm.reg.mu.Lock()
	vm.reg.detached = slices.DeleteFunc(vm.reg.detached, func(view *nativeLifetime) bool {
		return slices.Contains(views, view)
	})
	vm.reg.mu.Unlock()
}

// dropStaleModule deletes the module that the VM registered under name if
// the store no longer holds a module under that name. In that case, another
// VM that shares the store unregistered the module with Cleanup or
// DeleteRegisteredModule. The VM still owns the module. Native code deletes
// the modules of a VM by name, the earliest first. If the old module stays,
// this order leaves a new module of that name registered with the view of
// the old one.
//
// The caller reserved name, so no VM clears the registrations of the store
// meanwhile. The caller also holds the instantiation slot of the store. It
// leases the module of registering, if any, which it registers again.
func (vm *VM) dropStaleModule(ptr *C.WasmEdge_VMContext, name string, cname *C.char, size C.uint32_t, registering *nativeLifetime) error {
	vm.reg.mu.Lock()
	view, instance := vm.staleModuleLocked(ptr, name, cname, size)
	// Skip the module that the caller registers again. If not, native code
	// deletes it. That module can have two lifetimes if it is the VM's own
	// import module.
	if view == nil || view == registering || (!instance && registering != nil && vm.reg.importViews[name] == registering) {
		vm.reg.mu.Unlock()
		return nil
	}
	views, instance, ok := vm.detachDeletedViewsLocked(name)
	vm.reg.mu.Unlock()
	if !ok {
		return ErrWrongVMWorkflow
	}
	closingViews()
	vm.waitDetached(views)
	vm.unregisterNatively(ptr, name, cname, size, instance)
	closeLinks(views)
	vm.dropDeleted()
	return nil
}

// staleModuleLocked returns the view of the module that the VM registered
// under name, if the store no longer holds a module under that name. If
// instance, the VM instantiated the module. If not, it is the VM's own import
// module. The caller holds reg.mu.
func (vm *VM) staleModuleLocked(ptr *C.WasmEdge_VMContext, name string, cname *C.char, size C.uint32_t) (view *nativeLifetime, instance bool) {
	view = vm.reg.moduleViews[name]
	if view == nil || C.wasmedgego_StoreFindModule(C.WasmEdge_VMGetStoreContext(ptr), cname, size) != nil {
		return nil, false
	}
	_, instance = vm.reg.instances[name]
	return view, instance
}

// staleInstance is dropStaleModule for a caller that instantiates a new module
// under name, which can fail. It does not delete a stale module that the VM
// instantiated, but returns its view. After the VM registered the new module,
// the caller calls replaceStaleInstance.
//
// staleInstance deletes a stale import module of the VM at once. Once the VM
// instantiated a module under the name, native code deletes that module
// first.
//
// A host callback cannot wait for the leases on the view. For this reason,
// staleInstance pauses the view in a host callback. The caller calls resume
// when the registration ends.
func (vm *VM) staleInstance(ptr *C.WasmEdge_VMContext, name string, cname *C.char, size C.uint32_t) (stale *nativeLifetime, resume func(), err error) {
	resume = func() {}
	vm.reg.mu.Lock()
	view, instance := vm.staleModuleLocked(ptr, name, cname, size)
	vm.reg.mu.Unlock()
	if !instance {
		return nil, resume, vm.dropStaleModule(ptr, name, cname, size, nil)
	}
	if inAnyCallback() {
		if !view.pauseIdle() {
			return nil, resume, ErrWrongVMWorkflow
		}
		resume = view.resume
	}
	return view, resume, nil
}

// replaceStaleInstance deletes the module of stale, which staleInstance
// returned, after the VM registered a new module under name. Native code
// deletes the earliest module of a name, which is the stale one, and then
// unregisters the name. For this reason, replaceStaleInstance registers the
// new module again. This fails only if the name is in use, and the caller
// reserved it.
func (vm *VM) replaceStaleInstance(ptr *C.WasmEdge_VMContext, name string, cname *C.char, size C.uint32_t, stale *nativeLifetime) error {
	views := []*nativeLifetime{stale}
	vm.reg.mu.Lock()
	delete(vm.reg.moduleViews, name)
	vm.reg.detached = append(vm.reg.detached, stale)
	vm.reg.mu.Unlock()
	closingViews()
	vm.waitDetached(views)
	storeNameStorage.Lock()
	mPtr := C.wasmedgego_VMGetRegisteredModule(ptr, cname, size)
	C.wasmedgego_VMDeleteRegisteredModule(ptr, cname, size)
	res := C.WasmEdge_VMRegisterModuleFromImport(ptr, mPtr)
	storeNameStorage.Unlock()
	runtime.KeepAlive(name)
	closeLinks(views)
	vm.dropDeleted()
	return checkResult(res)
}

// detachDeletedViewsLocked detaches the views of the module that native code
// deletes when the VM unregisters name. If instance, this is the module that
// the VM instantiated under the name. If not, it is the VM's own import
// module of that name. The views of that import module have two lifetimes if
// the VM registered the module under the name after it returned a view.
//
// A host callback cannot wait for the leases on the views. In a host
// callback, detachDeletedViewsLocked detaches no view and returns false while
// a call holds a lease on one. The caller holds reg.mu.
func (vm *VM) detachDeletedViewsLocked(name string) (views []*nativeLifetime, instance, ok bool) {
	_, instance = vm.reg.instances[name]
	if view := vm.reg.moduleViews[name]; view != nil {
		views = append(views, view)
	}
	if view := vm.reg.importViews[name]; view != nil && !instance {
		views = append(views, view)
	}
	if inAnyCallback() {
		for i, view := range views {
			if !view.pauseIdle() {
				for _, paused := range views[:i] {
					paused.resume()
				}
				return nil, false, false
			}
		}
	}
	delete(vm.reg.moduleViews, name)
	if !instance {
		delete(vm.reg.importViews, name)
	}
	delete(vm.reg.instances, name)
	vm.reg.detached = append(vm.reg.detached, views...)
	return views, instance, true
}

// unregisterNatively has native code unregister name. If instance, this
// deletes the module that the VM instantiated under name. If not, it deletes
// the VM's own built-in or plugin module of that name, if any. The binding
// forgets a WASI module before native code deletes it, because a new module
// can take its address.
func (vm *VM) unregisterNatively(ptr *C.WasmEdge_VMContext, name string, cname *C.char, size C.uint32_t, instance bool) {
	if mPtr := vmWASIModule(ptr); !instance && mPtr != nil && fromWasmEdgeString(C.WasmEdge_ModuleInstanceGetModuleName(mPtr)) == name {
		wasiModules.Delete(mPtr)
	}
	storeNameStorage.Lock()
	C.wasmedgego_VMDeleteRegisteredModule(ptr, cname, size)
	storeNameStorage.Unlock()
	runtime.KeepAlive(name)
}

func (vm *VM) registeredModulePin(name string) nativeViewOwner {
	view := vm.reg.moduleViews[name]
	if view == nil {
		view = &nativeLifetime{}
		vm.reg.moduleViews[name] = view
	}
	return nativeViewOwner{owner: vm, life: view}
}

// importModulePin pins the VM's own import module of name that the store
// does not hold under its name. The caller holds reg.mu.
func (vm *VM) importModulePin(name string) nativeViewOwner {
	view := vm.reg.importViews[name]
	if view == nil {
		view = &nativeLifetime{}
		vm.reg.importViews[name] = view
	}
	return nativeViewOwner{owner: vm, life: view}
}

func (vm *VM) recordNativeRegistration(ptr *C.WasmEdge_VMContext, name string, cmod *C.char, size C.uint32_t) moduleRegistration {
	mPtr := C.wasmedgego_VMGetRegisteredModule(ptr, cmod, size)
	runtime.KeepAlive(name)
	if mPtr == nil {
		return moduleRegistration{}
	}
	vm.reg.mu.Lock()
	defer vm.reg.mu.Unlock()
	return newModuleRegistration((*C.WasmEdge_ModuleInstanceContext)(mPtr), vm.registeredModulePin(name))
}

// recordBuiltIns records the built-in and plugin modules that native code
// registers in NewVM and Cleanup. A shared store must pin these VM-owned
// contexts as it pins explicit ones.
func (vm *VM) recordBuiltIns(ptr *C.WasmEdge_VMContext, existing []string) {
	if mPtr := vmWASIModule(ptr); mPtr != nil {
		wasiModules.Store(mPtr, false)
	}
	for _, name := range nativeStoreNames(C.WasmEdge_VMGetStoreContext(ptr)) {
		if slices.Contains(existing, name) {
			continue
		}
		cmod, size, err := goStringPtrAndLen(name)
		if err != nil {
			continue
		}
		reg := vm.recordNativeRegistration(ptr, name, cmod, size)
		if reg.ptr != nil {
			r := vm.storeRegistrations
			r.mu.Lock()
			r.modules[name] = reg
			r.mu.Unlock()
		}
	}
}

// Cleanup deletes the loaded, instantiated, and registered modules and
// resets the statistics. It then registers new WASI and plugin modules. The
// new WASI module needs [Module.InitWASI] again. Cleanup closes the views of
// the VM's modules that existed before the call.
//
// With a store from [WithStore], Cleanup unregisters every module of that
// store. This includes the modules that other VMs and executors registered.
// If Cleanup unregisters a module of another VM, that VM keeps the module
// until it registers another module under that name. This is also true if a
// VM that does not own the module unregisters it with DeleteRegisteredModule.
// If that later registration fails, the VM still keeps the module, unless it
// is the WASI module or a plugin module of the VM.
//
// On a store that other VMs or executors use, Cleanup returns
// [ErrResourceInUse] while one of them registers a module. It returns the
// same error while one of them calls a module by its name, as
// [VM.ExecuteRegistered] does. After this error, you can call Cleanup again.
func (vm *VM) Cleanup() error {
	ptr, err := vm.acquireOperation()
	if err != nil {
		return err
	}
	defer vm.h.releaseRLock()
	return vm.storeRegistrations.gated(func() error { return vm.cleanup(ptr) })
}

func (vm *VM) cleanup(ptr *C.WasmEdge_VMContext) error {
	unlock, err := vm.lock(ptr, exclusiveAccess)
	if err != nil {
		return err
	}
	defer unlock()
	r := vm.storeRegistrations
	finish, err := r.beginClearing()
	if err != nil {
		return err
	}
	defer finish()
	// Every view closes below, so no paused view needs to resume.
	if inAnyCallback() {
		if _, err := vm.pauseIdleViews(); err != nil {
			return err
		}
	}
	closingViews()
	active := vm.reg.active.Load()
	active.waitClosed()
	vm.reg.active.Store(&nativeLifetime{temporary: true})
	views := append(vm.detachModuleViews(), active)
	vm.reg.mu.Lock()
	clear(vm.reg.instances)
	vm.reg.mu.Unlock()

	forgetWASIModule(ptr)
	// Every deletion of a module, a store, or a VM needs storeNameStorage, so
	// take it last. The waits for a parse and for a CLI driver can be long.
	vm.loaderReset.Lock()
	pluginMu.RLock()
	createWASILoggers()
	storeNameStorage.Lock()
	C.WasmEdge_VMCleanup(ptr)
	storeNameStorage.Unlock()
	pluginMu.RUnlock()
	vm.loaderReset.Unlock()
	closeLinks(views)
	r.mu.Lock()
	clear(r.modules)
	r.mu.Unlock()
	vm.dropDeleted()
	vm.recordBuiltIns(ptr, nil)
	return nil
}

// RegisterFile loads, validates, instantiates, and registers a WebAssembly file
// under modName. If the start function terminates execution, it returns
// [ErrTerminate] and registers nothing. A native AOT library loads only in
// [RunModeAOT]. See [CompilerOutputNative]. In [RunModeJIT], the VM compiles
// the module. See [RunMode].
func (vm *VM) RegisterFile(modName, path string) error {
	cmod, cmodLen, err := goStringPtrAndLen(modName)
	if err != nil {
		return err
	}
	cpath, err := newCheckedCString(path, "path")
	if err != nil {
		return err
	}
	defer C.free(unsafe.Pointer(cpath))
	return noteNativeLibrary(vm.registerInstance(modName, cmod, cmodLen, nil, func(ptr *C.WasmEdge_VMContext, _ *C.WasmEdge_ASTModuleContext) C.WasmEdge_Result {
		return C.wasmedgego_VMRegisterModuleFromFile(ptr, cmod, cmodLen, cpath)
	}), path)
}

// RegisterBytes loads, validates, instantiates, and registers a WebAssembly
// binary slice under modName. If the start function terminates execution, it
// returns [ErrTerminate] and registers nothing. In [RunModeJIT], the VM
// compiles the module. See [RunMode].
func (vm *VM) RegisterBytes(modName string, wasm []byte) error {
	cmod, cmodLen, err := goStringPtrAndLen(modName)
	if err != nil {
		return err
	}
	cbuf, clen, err := goBytesPtrAndLen(wasm)
	if err != nil {
		return err
	}
	return vm.registerInstance(modName, cmod, cmodLen, nil, func(ptr *C.WasmEdge_VMContext, _ *C.WasmEdge_ASTModuleContext) C.WasmEdge_Result {
		res := C.wasmedgego_VMRegisterModuleFromBytes(ptr, cmod, cmodLen, cbuf, clen)
		runtime.KeepAlive(wasm)
		return res
	})
}

// RegisterAST instantiates and registers an [*ASTModule] under modName. If the
// start function terminates execution, it returns [ErrTerminate] and
// registers nothing. In [RunModeJIT], the VM compiles the module, unless it
// has AOT code from a [Loader] in [RunModeAOT]. See [RunMode].
func (vm *VM) RegisterAST(modName string, ast *ASTModule) error {
	if ast == nil {
		return fmt.Errorf("%w: nil ASTModule", ErrInvalidArgument)
	}
	cmod, cmodLen, err := goStringPtrAndLen(modName)
	if err != nil {
		return err
	}
	return vm.registerInstance(modName, cmod, cmodLen, ast, func(ptr *C.WasmEdge_VMContext, astPtr *C.WasmEdge_ASTModuleContext) C.WasmEdge_Result {
		return C.wasmedgego_VMRegisterModuleFromASTModule(ptr, cmod, cmodLen, astPtr)
	})
}

// registerInstance reserves modName, has native code instantiate and
// register a module under it, and records the module. While it does this, it
// holds the gate of the VM. If ast is not nil, it also leases ast until
// register, which validates ast in place, returns. Without the gate and
// without ast, it waits for another instantiation in the store, and for a VM
// that clears the registrations of the store. Such a VM waits for leases that
// the callbacks of calls hold.
func (vm *VM) registerInstance(modName string, cmod *C.char, cmodLen C.uint32_t, ast *ASTModule, register func(*C.WasmEdge_VMContext, *C.WasmEdge_ASTModuleContext) C.WasmEdge_Result) error {
	ptr, err := vm.acquireOperation()
	if err != nil {
		return err
	}
	defer vm.h.releaseRLock()
	return vm.storeRegistrations.gated(func() error {
		astPtr, unlock, releaseAST, err := vm.lockWithModule(ptr, ast, true)
		if err != nil {
			return err
		}
		defer releaseAST()
		defer unlock()
		sPtr := C.WasmEdge_VMGetStoreContext(ptr)
		finish, err := vm.storeRegistrations.begin(modName, sPtr)
		if err != nil {
			return err
		}
		if finish, err = vm.storeRegistrations.inSlot(sPtr, finish); err != nil {
			return err
		}
		var reg moduleRegistration
		defer func() { finish(reg) }()
		stale, resume, err := vm.staleInstance(ptr, modName, cmod, cmodLen)
		if err != nil {
			return err
		}
		defer resume()
		executor := C.WasmEdge_VMGetExecutorContext(ptr)
		if err := callGuest(executor, func() C.WasmEdge_Result { return register(ptr, astPtr) }); err != nil {
			return err
		}
		// A use of ast must not wait for the calls that use the stale module.
		releaseAST()
		if stale != nil {
			if err := vm.replaceStaleInstance(ptr, modName, cmod, cmodLen, stale); err != nil {
				return err
			}
		}
		vm.reg.mu.Lock()
		vm.reg.instances[modName] = struct{}{}
		vm.reg.mu.Unlock()
		reg = vm.recordNativeRegistration(ptr, modName, cmod, cmodLen)
		return nil
	})
}

// RegisterModule registers a host or instantiated [*Module] under its own
// module name. As [Executor.RegisterImport] does, it returns
// [ErrWrongVMWorkflow] for a view of the active module of a VM or a module
// from [CallFrame.Module].
//
// A VM that keeps its modules to itself registers only its own modules and
// host modules without tables or reference globals. Such host modules then
// cannot gain tables or reference globals. No other VM registers the modules
// of such a VM. For a registration that these rules do not allow,
// RegisterModule returns [ErrWrongVMWorkflow]. See [RunMode].
func (vm *VM) RegisterModule(mod *Module) error {
	if mod == nil {
		return fmt.Errorf("%w: nil Module", ErrInvalidArgument)
	}
	ptr, err := vm.acquireOperation()
	if err != nil {
		return err
	}
	defer vm.h.releaseRLock()
	return vm.registerExisting(ptr, mod, nil, func(mPtr *C.WasmEdge_ModuleInstanceContext) C.WasmEdge_Result {
		return C.WasmEdge_VMRegisterModuleFromImport(ptr, mPtr)
	})
}

// registerExisting registers mod with register under alias. If alias is nil,
// it registers mod under its own module name. It waits for another
// instantiation in the store without the gate of the VM. It registers mod in
// the instantiation slot of the store. See inSlot.
func (vm *VM) registerExisting(ptr *C.WasmEdge_VMContext, mod *Module, alias *string, register func(*C.WasmEdge_ModuleInstanceContext) C.WasmEdge_Result) error {
	return vm.storeRegistrations.gated(func() error {
		// The Cleanup of another VM on a shared store resets the
		// registrations and waits for the leases on its modules. For this
		// reason, wait for the reset before the lease and before the gate. A
		// callback whose caller holds such a lease can try to take the gate.
		// That callback fails while this registration holds the gate.
		if err := vm.storeRegistrations.awaitReset(); err != nil {
			return err
		}
		unlock, err := vm.lock(ptr, exclusiveAccess)
		if err != nil {
			return err
		}
		defer unlock()
		mPtr, err := mod.h.acquireRLock()
		if err != nil {
			return err
		}
		defer mod.h.releaseRLock()
		pin, err := mod.registrationOwner()
		if err != nil {
			return err
		}
		release, err := vm.checkRegistration(mod, mPtr, pin)
		if err != nil {
			return err
		}
		registered := false
		defer func() {
			if !registered {
				release()
			}
		}()
		name := fromWasmEdgeString(C.WasmEdge_ModuleInstanceGetModuleName(mPtr))
		if alias != nil {
			name = *alias
		}
		sPtr := C.WasmEdge_VMGetStoreContext(ptr)
		finish, err := vm.storeRegistrations.begin(name, sPtr)
		if err != nil {
			return err
		}
		if finish, err = vm.storeRegistrations.inSlot(sPtr, finish); err != nil {
			return err
		}
		var reg moduleRegistration
		defer func() { finish(reg) }()
		cname, size, err := goStringPtrAndLen(name)
		if err != nil {
			return err
		}
		if err := vm.dropStaleModule(ptr, name, cname, size, pin.life); err != nil {
			return err
		}
		runtime.KeepAlive(name)
		if err := checkResult(register(mPtr)); err != nil {
			return err
		}
		// The registration keeps the owner of the module alive. A VM that
		// owns the module drops the registration when it deletes the module.
		reg = newImportRegistration(mPtr, pin, vm.storeRegistrations)
		registered = true
		return nil
	})
}

// RegisterModuleWithAlias registers a host or instantiated [*Module] under
// alias, with the restrictions of [VM.RegisterModule].
func (vm *VM) RegisterModuleWithAlias(alias string, mod *Module) error {
	if mod == nil {
		return fmt.Errorf("%w: nil Module", ErrInvalidArgument)
	}
	calias, caliasLen, err := goStringPtrAndLen(alias)
	if err != nil {
		return err
	}
	ptr, err := vm.acquireOperation()
	if err != nil {
		return err
	}
	defer vm.h.releaseRLock()
	return vm.registerExisting(ptr, mod, &alias, func(mPtr *C.WasmEdge_ModuleInstanceContext) C.WasmEdge_Result {
		res := C.wasmedgego_VMRegisterModuleFromImportWithAlias(ptr, calias, caliasLen, mPtr)
		runtime.KeepAlive(alias)
		return res
	})
}

// checkRegistration makes sure that no other VM registers a module of a VM
// that keeps its modules to itself. Such a VM registers only its own modules
// and host modules that cannot hold references. The guests of the VM can fill
// a module that holds references with references to its functions. Other code
// can then call those functions. The caller calls release if the
// registration fails.
func (vm *VM) checkRegistration(mod *Module, mPtr *C.WasmEdge_ModuleInstanceContext, pin nativeViewOwner) (release func(), err error) {
	owner, ofVM := pin.owner.(*VM)
	switch {
	case ofVM && owner == vm:
		return func() {}, nil
	case ofVM && owner.isolated:
		return nil, errIsolated("registering a module of such a VM in another VM")
	case !vm.isolated:
		return func() {}, nil
	case ofVM || !mod.isHost():
		return nil, errIsolated("registering a module of another VM or an Executor in such a VM")
	}
	return mod.keepFreeOfReferences(mPtr)
}

// DeleteRegisteredModule unregisters modName from the VM. On a store that
// other VMs or executors use, it returns [ErrResourceInUse] while one of them
// registers a module under modName. It returns the same error while one of
// them calls a module by that name, as [VM.ExecuteRegistered] does. After
// this error, you can call DeleteRegisteredModule again.
func (vm *VM) DeleteRegisteredModule(modName string) error {
	cmod, cmodLen, err := goStringPtrAndLen(modName)
	if err != nil {
		return err
	}
	ptr, err := vm.acquireOperation()
	if err != nil {
		return err
	}
	defer vm.h.releaseRLock()
	return vm.storeRegistrations.gated(func() error {
		return vm.deleteRegisteredModule(ptr, modName, cmod, cmodLen)
	})
}

func (vm *VM) deleteRegisteredModule(ptr *C.WasmEdge_VMContext, modName string, cmod *C.char, cmodLen C.uint32_t) error {
	unlock, err := vm.lock(ptr, exclusiveAccess)
	if err != nil {
		return err
	}
	defer unlock()
	finish, err := vm.storeRegistrations.begin(modName, C.WasmEdge_VMGetStoreContext(ptr))
	if err != nil {
		return err
	}
	defer finish(moduleRegistration{})

	vm.reg.mu.Lock()
	views, instance, ok := vm.detachDeletedViewsLocked(modName)
	vm.reg.mu.Unlock()
	if !ok {
		return ErrWrongVMWorkflow
	}
	if len(views) != 0 {
		closingViews()
		vm.waitDetached(views)
	}
	vm.unregisterNatively(ptr, modName, cmod, cmodLen, instance)
	closeLinks(views)
	vm.storeRegistrations.mu.Lock()
	delete(vm.storeRegistrations.modules, modName)
	vm.storeRegistrations.mu.Unlock()
	vm.dropDeleted()
	return nil
}

// LoadFile loads a WebAssembly module from path as step 1 of step-by-step
// execution. It loads only core modules. This is also true when
// [ProposalComponent] is enabled. A native AOT library loads only in
// [RunModeAOT]. See [CompilerOutputNative].
func (vm *VM) LoadFile(path string) error {
	return vm.load(nil, func(ptr *C.WasmEdge_VMContext) error { return vm.loadFile(ptr, path) })
}

// The loaders below hold the gate of the VM exclusively.

func (vm *VM) loadFile(ptr *C.WasmEdge_VMContext, path string) error {
	cpath, err := newCheckedCString(path, "path")
	if err != nil {
		return err
	}
	defer C.free(unsafe.Pointer(cpath))
	return noteNativeLibrary(checkResult(C.WasmEdge_VMLoadWasmFromFile(ptr, cpath)), path)
}

// LoadBytes loads a WebAssembly binary slice as step 1 of step-by-step
// execution. It loads only core modules. This is also true when
// [ProposalComponent] is enabled.
func (vm *VM) LoadBytes(wasm []byte) error {
	return vm.load(nil, func(ptr *C.WasmEdge_VMContext) error { return vm.loadBytes(ptr, wasm) })
}

func (vm *VM) loadBytes(ptr *C.WasmEdge_VMContext, wasm []byte) error {
	cbuf, clen, err := goBytesPtrAndLen(wasm)
	if err != nil {
		return err
	}
	res := C.wasmedgego_VMLoadWasmFromBytes(ptr, cbuf, clen)
	runtime.KeepAlive(wasm)
	return checkResult(res)
}

// LoadAST loads a copy of an [*ASTModule] into the VM as step 1 of
// step-by-step execution. The VM does not need ast after that.
func (vm *VM) LoadAST(ast *ASTModule) error {
	load, err := astLoader(ast)
	if err != nil {
		return err
	}
	return vm.load(ast, load)
}

// astLoader returns a function that loads ast. Its caller leases ast and holds
// the gate of the VM exclusively.
func astLoader(ast *ASTModule) (func(*C.WasmEdge_VMContext) error, error) {
	if ast == nil {
		return nil, fmt.Errorf("%w: nil ASTModule", ErrInvalidArgument)
	}
	return func(ptr *C.WasmEdge_VMContext) error {
		astPtr, err := ast.h.acquireRLock()
		if err != nil {
			return err
		}
		defer ast.h.releaseRLock()
		return checkResult(C.WasmEdge_VMLoadWasmFromASTModule(ptr, astPtr))
	}, nil
}

// load calls load, which reads ast if ast is not nil.
func (vm *VM) load(ast *ASTModule, load func(*C.WasmEdge_VMContext) error) error {
	ptr, err := vm.acquireOperation()
	if err != nil {
		return err
	}
	defer vm.h.releaseRLock()
	_, unlock, releaseAST, err := vm.lockWithModule(ptr, ast, false)
	if err != nil {
		return err
	}
	defer releaseAST()
	defer unlock()
	return load(ptr)
}

// Validate validates the loaded WebAssembly module (step 2 of step-by-step
// execution).
func (vm *VM) Validate() error {
	ptr, err := vm.acquireOperation()
	if err != nil {
		return err
	}
	defer vm.h.releaseRLock()
	unlock, err := vm.lock(ptr, exclusiveAccess)
	if err != nil {
		return err
	}
	defer unlock()
	return checkResult(C.WasmEdge_VMValidate(ptr))
}

// Instantiate instantiates the validated WebAssembly module as the active
// anonymous module (step 3 of step-by-step execution). If the start function
// terminates execution, it returns [ErrTerminate] and the previous active
// module, if any, stays active.
func (vm *VM) Instantiate() error {
	ptr, err := vm.acquireOperation()
	if err != nil {
		return err
	}
	defer vm.h.releaseRLock()
	return vm.storeRegistrations.gated(func() error {
		unlock, err := vm.lock(ptr, exclusiveAccess)
		if err != nil {
			return err
		}
		defer unlock()
		return vm.instantiate(nil, ptr)
	})
}

// instantiate returns errInstantiating while native code instantiates another
// module in the store. The reason is that the caller holds the gate of the
// VM. When ctx, if not nil, is done, instantiate ends its wait for the leases
// on the active module.
func (vm *VM) instantiate(ctx context.Context, ptr *C.WasmEdge_VMContext) error {
	resume, err := vm.pauseActiveView(ctx, ptr)
	if err != nil {
		return err
	}
	defer resume()
	finish, err := vm.storeRegistrations.beginInstantiation(C.WasmEdge_VMGetStoreContext(ptr))
	if err != nil {
		return err
	}
	defer finish()
	executor := C.WasmEdge_VMGetExecutorContext(ptr)
	endGuest, err := beginGuestCall(ctx, executor)
	if err != nil {
		return err
	}
	defer endGuest()
	if ctx == nil || ctx.Done() == nil {
		return checkGuestResult(C.wasmedgego_VMInstantiate(ptr), executor)
	}
	// The cancellation probes run on the same executor and read its
	// metering configuration too. Keep them inside the guest call lease.
	stopper, err := newExecutorStopper(executor)
	if err != nil {
		return err
	}
	defer stopper.close()
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan struct{})
	var instantiated error
	go func() {
		defer close(done)
		instantiated = checkGuestResult(C.wasmedgego_VMInstantiate(ptr), executor)
	}()
	select {
	case <-done:
		return instantiated
	case <-ctx.Done():
		repeatStopRequest(func() bool { stopper.stop(); return true }, done)
		if instantiated != nil && instantiated != ErrTerminate {
			return errors.Join(ctx.Err(), instantiated)
		}
		return ctx.Err()
	}
}

// Execute invokes funcName on the active instantiated module. If execution
// terminates cleanly, it returns no values and a nil error.
func (vm *VM) Execute(funcName string, params ...Value) ([]Value, error) {
	ptr, err := vm.acquireOperation()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	unlock, err := vm.lock(ptr, callAccess)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return vm.execute(ptr, nil, funcName, params)
}

func (vm *VM) execute(ptr *C.WasmEdge_VMContext, modName *string, funcName string, params []Value) ([]Value, error) {
	cfn, cfnLen, err := goStringPtrAndLen(funcName)
	if err != nil {
		return nil, err
	}
	cparams, err := valuesToC(params)
	if err != nil {
		return nil, err
	}
	owner := vm.activePin()
	var ftPtr *C.WasmEdge_FunctionTypeContext
	var cmod *C.char
	var cmodLen C.uint32_t
	if modName == nil {
		ftPtr = C.wasmedgego_VMGetFunctionType(ptr, cfn, cfnLen)
	} else {
		cmod, cmodLen, err = goStringPtrAndLen(*modName)
		if err != nil {
			return nil, err
		}
		fn, fPtr, release, err := vm.holdRegisteredFunction(*modName, funcName)
		if err != nil {
			return nil, err
		}
		defer release()
		ftPtr = C.WasmEdge_FunctionInstanceGetFunctionType(fPtr)
		owner = fn.pinTarget()
	}
	if err := checkGuestArgs(params, owner.life); err != nil {
		return nil, err
	}
	var retLen C.uint32_t
	if ftPtr != nil {
		retLen = C.WasmEdge_FunctionTypeGetReturnsLength(ftPtr)
	}
	var pParams *C.WasmEdge_Value
	if len(cparams) > 0 {
		pParams = unsafe.SliceData(cparams)
	}
	var crets []C.WasmEdge_Value
	var pRets *C.WasmEdge_Value
	if retLen > 0 {
		crets = make([]C.WasmEdge_Value, int(retLen))
		pRets = unsafe.SliceData(crets)
	}
	n := C.uint32_t(len(cparams))
	err = callGuest(C.WasmEdge_VMGetExecutorContext(ptr), func() C.WasmEdge_Result {
		if modName == nil {
			return C.wasmedgego_VMExecute(ptr, cfn, cfnLen, pParams, n, pRets, retLen)
		}
		return C.wasmedgego_VMExecuteRegistered(ptr, cmod, cmodLen, cfn, cfnLen, pParams, n, pRets, retLen)
	})
	runtime.KeepAlive(modName)
	runtime.KeepAlive(funcName)
	runtime.KeepAlive(cparams)
	runtime.KeepAlive(params)
	if err == ErrTerminate {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return invocationValues(crets, params, owner), nil
}

// ExecuteRegistered invokes funcName, which the registered module modName
// exports. If execution terminates cleanly, it returns no values and a nil
// error.
func (vm *VM) ExecuteRegistered(modName, funcName string, params ...Value) ([]Value, error) {
	ptr, err := vm.acquireOperation()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	var results []Value
	err = vm.storeRegistrations.gated(func() error {
		unlock, err := vm.lock(ptr, callAccess)
		if err != nil {
			return err
		}
		defer unlock()
		results, err = vm.execute(ptr, &modName, funcName, params)
		return err
	})
	return results, err
}

// RunFile loads, validates, instantiates, and invokes funcName from a
// WebAssembly file. One-shot runs accept core modules. This is also true when
// [ProposalComponent] is enabled. If the start function or the call
// terminates execution, it returns no values and a nil error. A native AOT
// library loads only in [RunModeAOT]. See [CompilerOutputNative].
func (vm *VM) RunFile(path, funcName string, params ...Value) ([]Value, error) {
	return vm.run(nil, func(ptr *C.WasmEdge_VMContext) error { return vm.loadFile(ptr, path) }, funcName, params)
}

// RunBytes loads, validates, instantiates, and invokes funcName from a
// WebAssembly binary slice. If the start function or the call terminates
// execution, it returns no values and a nil error.
func (vm *VM) RunBytes(wasm []byte, funcName string, params ...Value) ([]Value, error) {
	return vm.run(nil, func(ptr *C.WasmEdge_VMContext) error { return vm.loadBytes(ptr, wasm) }, funcName, params)
}

// RunAST loads, validates, instantiates, and invokes funcName from an
// [*ASTModule]. If the start function or the call terminates execution, it
// returns no values and a nil error.
func (vm *VM) RunAST(ast *ASTModule, funcName string, params ...Value) ([]Value, error) {
	load, err := astLoader(ast)
	if err != nil {
		return nil, err
	}
	return vm.run(ast, load, funcName, params)
}

// run prepares the module that load loads, and calls funcName. load reads ast
// if ast is not nil. run can call load again until the call of funcName.
func (vm *VM) run(ast *ASTModule, load func(*C.WasmEdge_VMContext) error, funcName string, params []Value) ([]Value, error) {
	// The run calls a module that it instantiates.
	if err := checkGuestArgs(params, nil); err != nil {
		return nil, err
	}
	ptr, err := vm.acquireOperation()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	var results []Value
	err = vm.storeRegistrations.gated(func() error {
		_, unlock, releaseAST, err := vm.lockWithModule(ptr, ast, false)
		if err != nil {
			return err
		}
		defer releaseAST()
		defer unlock()
		if err := vm.prepareRun(nil, ptr, load, releaseAST); err != nil {
			if err == ErrTerminate {
				return nil
			}
			return err
		}
		results, err = vm.execute(ptr, nil, funcName, params)
		return err
	})
	return results, err
}

// launchAsync starts an asynchronous call. If load is not nil, it first
// prepares the module that load loads. load reads ast if ast is not nil.
func (vm *VM) launchAsync(ctx context.Context, params []Value, ast *ASTModule, load func(*C.WasmEdge_VMContext) error, start func(*C.WasmEdge_VMContext, *C.WasmEdge_Value, C.uint32_t) (*C.WasmEdge_Async, func(), error)) (*Async, error) {
	if load != nil {
		// The run calls a module that it instantiates.
		if err := checkGuestArgs(params, nil); err != nil {
			return nil, err
		}
	}
	// A run prepares its module before the call starts. If not, native code
	// instantiates the module on a thread of its own, at the same time as the
	// other instantiations in the store. In RunModeLazyJIT, native code also
	// runs the module in the interpreter. Without the gate, the preparation
	// waits for those instantiations, and for a VM that clears the
	// registrations of the store.
	var async *Async
	err := vm.storeRegistrations.gatedContext(ctx, func() error {
		ptr, err := vm.acquireOperation()
		if err != nil {
			return err
		}
		var prepareCall func(func()) error
		if load != nil {
			prepareCall = func(releaseAST func()) error { return vm.prepareRun(ctx, ptr, load, releaseAST) }
		}
		async, err = startNativeAsync(ctx, C.WasmEdge_VMGetExecutorContext(ptr), params, nil, vm.h.releaseRLock, ast, prepareCall,
			func(cparams *C.WasmEdge_Value, n C.uint32_t) (*C.WasmEdge_Async, func(), error) {
				return start(ptr, cparams, n)
			}, vm.activePin)
		return err
	})
	return async, err
}

// AsyncExecute asynchronously invokes funcName on the active instantiated
// module. The asynchronous methods of a VM wait for exclusive use of the
// native executor. They keep it until the asynchronous call finishes, so
// other calls on the VM wait. Metadata reads such as [VM.ActiveModule] do not
// wait, except during an AsyncRun or Run...Context method, which can replace
// the active module.
func (vm *VM) AsyncExecute(funcName string, params ...Value) (*Async, error) {
	return vm.asyncExecute(nil, funcName, params...)
}

func (vm *VM) asyncExecute(ctx context.Context, funcName string, params ...Value) (*Async, error) {
	cfn, cfnLen, err := goStringPtrAndLen(funcName)
	if err != nil {
		return nil, err
	}
	return vm.launchAsync(ctx, params, nil, nil, func(ptr *C.WasmEdge_VMContext, cparams *C.WasmEdge_Value, n C.uint32_t) (*C.WasmEdge_Async, func(), error) {
		// The call holds the executor, so the active module stays.
		if err := checkGuestArgs(params, vm.reg.active.Load()); err != nil {
			return nil, nil, err
		}
		a := C.wasmedgego_VMAsyncExecute(ptr, cfn, cfnLen, cparams, n)
		runtime.KeepAlive(funcName)
		return a, nil, nil
	})
}

// AsyncExecuteRegistered asynchronously invokes funcName on the registered
// module modName.
func (vm *VM) AsyncExecuteRegistered(modName, funcName string, params ...Value) (*Async, error) {
	return vm.asyncExecuteRegistered(nil, modName, funcName, params...)
}

func (vm *VM) asyncExecuteRegistered(ctx context.Context, modName, funcName string, params ...Value) (*Async, error) {
	cmod, cmodLen, err := goStringPtrAndLen(modName)
	if err != nil {
		return nil, err
	}
	cfn, cfnLen, err := goStringPtrAndLen(funcName)
	if err != nil {
		return nil, err
	}
	var async *Async
	err = vm.storeRegistrations.gatedContext(ctx, func() error {
		ptr, err := vm.acquireOperation()
		if err != nil {
			return err
		}
		// The call finds modName while it holds the executor. Before that,
		// wait until a new VM of the store adds its modules, or until ctx is
		// done.
		if ctx != nil && !inAnyCallback() {
			if err := vm.storeRegistrations.awaitLookupContext(ctx, modName); err != nil {
				vm.h.releaseRLock()
				return err
			}
		}
		var owner nativeViewOwner
		async, err = startNativeAsync(ctx, C.WasmEdge_VMGetExecutorContext(ptr), params, nil, vm.h.releaseRLock, nil, nil,
			func(cparams *C.WasmEdge_Value, n C.uint32_t) (*C.WasmEdge_Async, func(), error) {
				fn, _, release, err := vm.holdRegisteredFunction(modName, funcName)
				if err != nil {
					return nil, nil, err
				}
				owner = fn.pinTarget()
				if err := checkGuestArgs(params, owner.life); err != nil {
					release()
					return nil, nil, err
				}
				a := C.wasmedgego_VMAsyncExecuteRegistered(ptr, cmod, cmodLen, cfn, cfnLen, cparams, n)
				runtime.KeepAlive(modName)
				runtime.KeepAlive(funcName)
				return a, release, nil
			}, func() nativeViewOwner { return owner })
		return err
	})
	return async, err
}

// AsyncRunFile asynchronously loads, instantiates, and runs funcName from path.
// It prepares the module and runs its start function before it returns. The
// Async can cancel only the call of funcName.
func (vm *VM) AsyncRunFile(path, funcName string, params ...Value) (*Async, error) {
	return vm.asyncRunFile(nil, path, funcName, params...)
}

func (vm *VM) asyncRunFile(ctx context.Context, path, funcName string, params ...Value) (*Async, error) {
	return vm.asyncRun(ctx, nil, func(ptr *C.WasmEdge_VMContext) error { return vm.loadFile(ptr, path) }, funcName, params)
}

// AsyncRunBytes asynchronously loads, instantiates, and runs funcName from
// wasm bytes. It prepares the module and runs its start function before it
// returns. The Async can cancel only the call of funcName.
func (vm *VM) AsyncRunBytes(wasm []byte, funcName string, params ...Value) (*Async, error) {
	return vm.asyncRunBytes(nil, wasm, funcName, params...)
}

func (vm *VM) asyncRunBytes(ctx context.Context, wasm []byte, funcName string, params ...Value) (*Async, error) {
	return vm.asyncRun(ctx, nil, func(ptr *C.WasmEdge_VMContext) error { return vm.loadBytes(ptr, wasm) }, funcName, params)
}

// AsyncRunAST asynchronously instantiates and runs funcName from ast.
// It prepares the module and runs its start function before it returns. The
// Async can cancel only the call of funcName.
func (vm *VM) AsyncRunAST(ast *ASTModule, funcName string, params ...Value) (*Async, error) {
	return vm.asyncRunAST(nil, ast, funcName, params...)
}

func (vm *VM) asyncRunAST(ctx context.Context, ast *ASTModule, funcName string, params ...Value) (*Async, error) {
	load, err := astLoader(ast)
	if err != nil {
		return nil, err
	}
	return vm.asyncRun(ctx, ast, load, funcName, params)
}

// asyncRun prepares the module that load loads, and starts an asynchronous
// call of funcName. load reads ast if ast is not nil.
func (vm *VM) asyncRun(ctx context.Context, ast *ASTModule, load func(*C.WasmEdge_VMContext) error, funcName string, params []Value) (*Async, error) {
	if _, _, err := goStringPtrAndLen(funcName); err != nil {
		return nil, err
	}
	return vm.launchAsync(ctx, params, ast, load, func(ptr *C.WasmEdge_VMContext, cparams *C.WasmEdge_Value, n C.uint32_t) (*C.WasmEdge_Async, func(), error) {
		return asyncExecutePrepared(ptr, funcName, cparams, n)
	})
}

// asyncExecutePrepared starts a run whose module the binding already
// prepared.
func asyncExecutePrepared(ptr *C.WasmEdge_VMContext, funcName string, cparams *C.WasmEdge_Value, n C.uint32_t) (*C.WasmEdge_Async, func(), error) {
	cfn, cfnLen, err := goStringPtrAndLen(funcName)
	if err != nil {
		return nil, nil, err
	}
	a := C.wasmedgego_VMAsyncExecute(ptr, cfn, cfnLen, cparams, n)
	runtime.KeepAlive(funcName)
	return a, nil, nil
}

// prepareRun loads, validates, and instantiates a module. When ctx, if not
// nil, is done, prepareRun ends its wait for the leases on the active module.
//
// After the load, prepareRun calls releaseAST, which ends the lease of the
// ASTModule that load reads, if any. By then, the VM has a copy of the module.
// As a result, the other uses of the ASTModule do not wait for the start
// function or for the calls that use the active module.
func (vm *VM) prepareRun(ctx context.Context, ptr *C.WasmEdge_VMContext, load func(*C.WasmEdge_VMContext) error, releaseAST func()) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	err := load(ptr)
	releaseAST()
	if err == nil && (ctx == nil || ctx.Err() == nil) {
		err = checkResult(C.WasmEdge_VMValidate(ptr))
	}
	if ctx != nil && ctx.Err() != nil {
		if err != nil {
			return errors.Join(ctx.Err(), err)
		}
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	return vm.instantiate(ctx, ptr)
}

func runAsyncWithContext(ctx context.Context, start func() (*Async, error)) ([]Value, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a, err := start()
	if err != nil {
		return nil, err
	}
	defer a.Close()
	return a.WaitContext(ctx)
}

// ExecuteContext invokes funcName on the active module and cancels execution
// if ctx is done.
func (vm *VM) ExecuteContext(ctx context.Context, funcName string, params ...Value) ([]Value, error) {
	return runAsyncWithContext(ctx, func() (*Async, error) {
		return vm.asyncExecute(ctx, funcName, params...)
	})
}

// ExecuteRegisteredContext invokes modName.funcName and cancels execution if
// ctx is done. In that case, it also ends its wait for a VM that clears the
// registrations of the store.
func (vm *VM) ExecuteRegisteredContext(ctx context.Context, modName, funcName string, params ...Value) ([]Value, error) {
	return runAsyncWithContext(ctx, func() (*Async, error) {
		return vm.asyncExecuteRegistered(ctx, modName, funcName, params...)
	})
}

// RunFileContext loads, instantiates, and invokes funcName from path, and
// stops if ctx is done. In that case, it can interrupt the start function,
// but not JIT compilation. It also ends the waits for these items:
//   - another instantiation in the store
//   - a VM that clears the registrations of the store
//   - the leases on the active module that the run replaces
func (vm *VM) RunFileContext(ctx context.Context, path, funcName string, params ...Value) ([]Value, error) {
	return runAsyncWithContext(ctx, func() (*Async, error) {
		return vm.asyncRunFile(ctx, path, funcName, params...)
	})
}

// RunBytesContext loads, instantiates, and invokes funcName from wasm bytes,
// and stops if ctx is done. In that case, it can interrupt the start
// function, but not JIT compilation. It also ends the waits that
// [VM.RunFileContext] lists.
func (vm *VM) RunBytesContext(ctx context.Context, wasm []byte, funcName string, params ...Value) ([]Value, error) {
	return runAsyncWithContext(ctx, func() (*Async, error) {
		return vm.asyncRunBytes(ctx, wasm, funcName, params...)
	})
}

// RunASTContext instantiates and invokes funcName from ast, and stops if ctx
// is done. In that case, it can interrupt the start function, but not JIT
// compilation. It also ends the wait for a concurrent writer of ast, and the
// waits that [VM.RunFileContext] lists.
func (vm *VM) RunASTContext(ctx context.Context, ast *ASTModule, funcName string, params ...Value) ([]Value, error) {
	return runAsyncWithContext(ctx, func() (*Async, error) {
		return vm.asyncRunAST(ctx, ast, funcName, params...)
	})
}

// FunctionType finds the [*FunctionType] of funcName in the active module.
func (vm *VM) FunctionType(funcName string) (*FunctionType, error) {
	cfn, cfnLen, err := goStringPtrAndLen(funcName)
	if err != nil {
		return nil, err
	}
	ptr, err := vm.acquireOperation()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	unlock, err := vm.lock(ptr, stateAccess)
	if err != nil {
		return nil, err
	}
	defer unlock()

	ftPtr := C.wasmedgego_VMGetFunctionType(ptr, cfn, cfnLen)
	runtime.KeepAlive(funcName)
	if ftPtr == nil {
		return nil, codeError(ErrFuncNotFound)
	}
	return newBorrowedFunctionType(ftPtr, vm.activePin()), nil
}

// RegisteredFunctionType finds the [*FunctionType] of funcName in modName.
func (vm *VM) RegisteredFunctionType(modName, funcName string) (*FunctionType, error) {
	fn, err := vm.registeredFunction(modName, funcName)
	if errors.Is(err, ErrNotFound) {
		return nil, codeError(ErrFuncNotFound)
	}
	if err != nil {
		return nil, err
	}
	return fn.Type()
}

func (vm *VM) registeredFunction(modName, funcName string) (*Function, error) {
	mod, err := vm.RegisteredModule(modName)
	if err != nil {
		return nil, err
	}
	fn, err := mod.FindFunction(funcName)
	if errors.Is(err, ErrNotFound) {
		return nil, codeError(ErrFuncNotFound)
	}
	return fn, err
}

func (vm *VM) holdRegisteredFunction(modName, funcName string) (*Function, *C.WasmEdge_FunctionInstanceContext, func(), error) {
	releaseName, err := vm.storeRegistrations.holdName(modName)
	if err != nil {
		return nil, nil, nil, err
	}
	fn, err := vm.registeredFunction(modName, funcName)
	if err != nil {
		releaseName()
		if errors.Is(err, ErrNotFound) {
			err = missingRegisteredModule()
		}
		return nil, nil, nil, err
	}
	ptr, err := fn.h.acquireRLock()
	if err != nil {
		releaseName()
		return nil, nil, nil, err
	}
	return fn, ptr, func() {
		fn.h.releaseRLock()
		releaseName()
	}, nil
}

func missingRegisteredModule() error {
	return codeError(ErrWrongInstanceAddress)
}

// ExportedFunctions lists all exported functions and their signatures on the
// active module.
func (vm *VM) ExportedFunctions() ([]ExportedFunction, error) {
	ptr, err := vm.acquireOperation()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	unlock, err := vm.lock(ptr, stateAccess)
	if err != nil {
		return nil, err
	}
	defer unlock()

	n := C.WasmEdge_VMGetFunctionListLength(ptr)
	if n == 0 {
		return nil, nil
	}
	cnames := make([]C.WasmEdge_String, int(n))
	cftypes := make([]*C.WasmEdge_FunctionTypeContext, int(n))
	actual := C.WasmEdge_VMGetFunctionList(ptr, unsafe.SliceData(cnames), unsafe.SliceData(cftypes), n)
	count := int(min(n, actual))
	out := make([]ExportedFunction, count)
	for i := range count {
		out[i] = ExportedFunction{
			Name: fromWasmEdgeString(cnames[i]),
			Type: newBorrowedFunctionType(cftypes[i], vm.activePin()),
		}
	}
	return out, nil
}

// ImportModule returns the borrowed built-in host [*Module] that the VM
// registers in advance for reg, such as [HostRegistrationWASI]. If the
// [*Config] does not enable reg, it returns [ErrNotFound].
//
// In a store that several VMs share, the first VM registers the module under
// its name. The guests of every VM import that module. ImportModule then
// returns the registered module.
func (vm *VM) ImportModule(reg HostRegistration) (*Module, error) {
	if !reg.known() {
		return nil, unknownValue(reg)
	}
	ptr, err := vm.acquireOperation()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	mod, name, err := vm.ownImportModule(ptr, reg)
	if mod == nil && err == nil {
		mod, err = vm.RegisteredModule(name)
	}
	return mod, err
}

// ownImportModule returns this VM's module for reg, or only its name if the
// store has another module registered under that name.
func (vm *VM) ownImportModule(ptr *C.WasmEdge_VMContext, reg HostRegistration) (*Module, string, error) {
	unlock, err := vm.lock(ptr, stateAccess)
	if err != nil {
		return nil, "", err
	}
	defer unlock()
	mPtr := C.WasmEdge_VMGetImportModuleContext(ptr, C.enum_WasmEdge_HostRegistration(reg))
	if mPtr == nil {
		return nil, "", ErrNotFound
	}
	name := fromWasmEdgeString(C.WasmEdge_ModuleInstanceGetModuleName(mPtr))
	cname, size, err := goStringPtrAndLen(name)
	if err != nil {
		return nil, "", err
	}
	registered := C.wasmedgego_StoreFindModule(C.WasmEdge_VMGetStoreContext(ptr), cname, size)
	runtime.KeepAlive(name)
	if registered != nil && registered != mPtr {
		return nil, name, nil
	}
	vm.reg.mu.Lock()
	defer vm.reg.mu.Unlock()
	// A registration that the VM recorded under the name ends with its
	// module, which native code deletes by name. This is also true if
	// another VM unregistered the name after that.
	if registered == mPtr || vm.reg.moduleViews[name] != nil {
		// The views from before the registration of the module under its
		// name share their lifetime with the views from after it.
		if view := vm.reg.importViews[name]; view != nil && vm.reg.moduleViews[name] == nil {
			delete(vm.reg.importViews, name)
			vm.reg.moduleViews[name] = view
		}
		return newBorrowedModule(mPtr, vm.registeredModulePin(name)), name, nil
	}
	return newBorrowedModule(mPtr, vm.importModulePin(name)), name, nil
}

// WASIModule is a convenience shorthand for
// `vm.ImportModule(HostRegistrationWASI)`.
func (vm *VM) WASIModule() (*Module, error) {
	return vm.ImportModule(HostRegistrationWASI)
}

// ActiveModule returns the borrowed active instantiated [*Module], or
// [ErrNotFound].
func (vm *VM) ActiveModule() (*Module, error) {
	ptr, err := vm.acquireOperation()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	unlock, err := vm.lock(ptr, stateAccess)
	if err != nil {
		return nil, err
	}
	defer unlock()

	mPtr := C.WasmEdge_VMGetActiveModule(ptr)
	if mPtr == nil {
		return nil, ErrNotFound
	}
	return newBorrowedModule((*C.WasmEdge_ModuleInstanceContext)(mPtr), vm.activePin()), nil
}

// RegisteredModule returns a borrowed [*Module] registered under modName, or
// [ErrNotFound].
func (vm *VM) RegisteredModule(modName string) (*Module, error) {
	cmod, cmodLen, err := goStringPtrAndLen(modName)
	if err != nil {
		return nil, err
	}
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	r := vm.storeRegistrations
	// Cleanup takes reg.mu during its reset, so wait for a reset without
	// reg.mu.
	for {
		r.mu.Lock()
		err := r.awaitLookup(modName)
		r.mu.Unlock()
		if err != nil {
			return nil, err
		}
		vm.reg.mu.Lock()
		r.mu.Lock()
		if blocked, _ := r.lookupBlocked(modName); !blocked {
			break
		}
		r.mu.Unlock()
		vm.reg.mu.Unlock()
	}
	defer vm.reg.mu.Unlock()
	defer r.mu.Unlock()
	if _, missing := r.lookupBlocked(modName); missing {
		return nil, ErrNotFound
	}
	reg, known := r.modules[modName]
	var owner nativeViewOwner
	if known {
		var ok bool
		owner, ok = reg.acquire()
		if !ok {
			return nil, ErrNotFound
		}
		defer owner.life.release()
	}

	mPtr := C.wasmedgego_VMGetRegisteredModule(ptr, cmod, cmodLen)
	runtime.KeepAlive(modName)
	if mPtr == nil {
		return nil, ErrNotFound
	}
	// The binding records every module that it registers. The owner of a
	// module that the binding did not register is unknown. That module can
	// have an owner other than the VM.
	if !known || reg.ptr != mPtr {
		return nil, ErrNotFound
	}
	return newBorrowedModule((*C.WasmEdge_ModuleInstanceContext)(mPtr), owner), nil
}

// RegisteredModuleNames lists the names of all registered modules in the VM.
func (vm *VM) RegisteredModuleNames() ([]string, error) {
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()

	return vm.storeRegistrations.names(C.WasmEdge_VMGetStoreContext(ptr)), nil
}

// Store returns the borrowed [*Store] associated with the VM. No other VM or
// [Executor] can use the store of a VM that keeps its modules to itself,
// except to find its modules. See [RunMode].
func (vm *VM) Store() (*Store, error) {
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	sPtr := C.WasmEdge_VMGetStoreContext(ptr)
	if sPtr == nil {
		return nil, ErrNotFound
	}
	s := &Store{vm: vm, registration: vm.storeRegistrations}
	s.h.initBorrowed(sPtr, vm.h.pinTarget(vm))
	return s, nil
}

// Loader returns the borrowed [*Loader] associated with the VM.
func (vm *VM) Loader() (*Loader, error) {
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	lPtr := C.WasmEdge_VMGetLoaderContext(ptr)
	if lPtr == nil {
		return nil, ErrNotFound
	}
	l := &Loader{aot: vm.runMode == RunModeAOT, legacyElements: vm.legacyElements}
	l.h.initBorrowed(lPtr, vm.h.pinTarget(vm))
	return l, nil
}

// Validator returns the borrowed [*Validator] associated with the VM.
func (vm *VM) Validator() (*Validator, error) {
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	vPtr := C.WasmEdge_VMGetValidatorContext(ptr)
	if vPtr == nil {
		return nil, ErrNotFound
	}
	v := &Validator{}
	v.h.initBorrowed(vPtr, vm.h.pinTarget(vm))
	return v, nil
}

// Executor returns the borrowed [*Executor] associated with the VM.
func (vm *VM) Executor() (*Executor, error) {
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	ePtr := C.WasmEdge_VMGetExecutorContext(ptr)
	if ePtr == nil {
		return nil, ErrNotFound
	}
	e := &Executor{}
	e.h.initBorrowed(ePtr, vm.h.pinTarget(vm))
	return e, nil
}

// Statistics returns the borrowed [*Statistics] associated with the VM.
func (vm *VM) Statistics() (*Statistics, error) {
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	stPtr := C.WasmEdge_VMGetStatisticsContext(ptr)
	if stPtr == nil {
		return nil, ErrNotFound
	}
	st := &Statistics{cost: vm.statsCost}
	st.h.initBorrowed(stPtr, vm.h.pinTarget(vm))
	return st, nil
}
