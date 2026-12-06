package wasmedge

// #include "shims.h"
import "C"
import (
	"context"
	"errors"
	"maps"
	"runtime"
	"slices"
	"sync"
	"weak"
)

// Store wraps WasmEdge_StoreContext, which links named WebAssembly module
// instances.
//
// Instantiations in a store run one at a time, because WasmEdge 0.19.0
// corrupts its memory when they fail at the same time. This is also true for
// the instantiations by the VMs that share the store. A start function can
// instantiate more modules in the same store through its host callbacks. A
// registration of a module that already exists also waits for an
// instantiation in the store. This way, the instantiation can identify the
// modules that it imports from.
type Store struct {
	h            cHandle[*C.WasmEdge_StoreContext]
	registration *storeRegistrations
	vm           *VM
}

// made reports whether [NewStore] or [VM.Store] made s, unlike a zero Store,
// which acts as a closed one.
func (s *Store) made() bool {
	return s.registration != nil
}

type storeRegistrations struct {
	mu      sync.Mutex
	changed sync.Cond
	modules map[string]moduleRegistration
	pending map[string]struct{}
	readers map[string]int
	reset   storeReset
	sweepAt int
	// instantiating reports that native code instantiates a module in the
	// store. WasmEdge 0.19.0 recycles the module of an instantiation that
	// fails without a lock, so failures at the same time corrupt its memory.
	instantiating bool
	// isolated marks the store of a VM that keeps its modules to itself,
	// which no other VM or Executor can use. It never changes.
	isolated bool
}

// storeReset is a kind of reset of the modules of a store. A new VM on a
// shared store adds its built-in modules, so lookups of names that are
// already known stay valid. Cleanup unregisters every module.
type storeReset uint8

const (
	noReset storeReset = iota
	addingBuiltIns
	clearingModules
)

// storeNameStorage coordinates the native deletion of stores and the
// unregistration of modules. The lock also protects the native name strings
// that the binding copies while it finds the built-in modules of a new VM.
var storeNameStorage sync.RWMutex

// moduleRegistration records a module that the binding registered in a
// store. The store does not own the module. It also does not own the wrapper
// that the caller passed to the registration.
//
// The registration keeps the original Module owner reachable while the
// module stays registered. If not, the GC can collect that owner, which then
// deletes the module and unregisters it from the store. A module that a VM
// owns lives as long as its VM. For this reason, the registration refers to
// the VM through a weak pointer. Only a registration in another store keeps
// the VM alive, because the VM retains its own store.
type moduleRegistration struct {
	ptr    *C.WasmEdge_ModuleInstanceContext
	life   weak.Pointer[nativeLifetime]
	module *Module
	vm     weak.Pointer[VM]
	keep   *VM
}

// newImportRegistration records the module of ptr, with its pin, in the
// store whose registrations are r.
func newImportRegistration(ptr *C.WasmEdge_ModuleInstanceContext, pin nativeViewOwner, r *storeRegistrations) moduleRegistration {
	reg := newModuleRegistration(ptr, pin)
	if vm, ok := pin.owner.(*VM); ok && vm.storeRegistrations != r {
		reg.keep = vm
		vm.recordKeptBy(r)
	}
	return reg
}

func newModuleRegistration(ptr *C.WasmEdge_ModuleInstanceContext, pin nativeViewOwner) moduleRegistration {
	reg := moduleRegistration{ptr: ptr, life: weak.Make(pin.life)}
	switch owner := pin.owner.(type) {
	case *Module:
		reg.module = owner
	case *VM:
		reg.vm = weak.Make(owner)
	}
	return reg
}

func (r moduleRegistration) acquire() (nativeViewOwner, bool) {
	life := r.life.Value()
	if r.module != nil && life != nil && life.acquire() {
		return nativeViewOwner{owner: r.module, life: life}, true
	}
	if owner := r.vm.Value(); owner != nil && life != nil && life.acquire() {
		return nativeViewOwner{owner: owner, life: life}, true
	}
	return nativeViewOwner{}, false
}

// registrationSweep is the number of registrations at which a new one first
// drops those of modules that are gone. It is also the number of stores in
// VM.keptBy at which a new one first drops those that are gone.
const registrationSweep = 64

func newStoreRegistrations() *storeRegistrations {
	r := &storeRegistrations{
		modules: make(map[string]moduleRegistration),
		pending: make(map[string]struct{}),
		readers: make(map[string]int),
		sweepAt: registrationSweep,
	}
	r.changed.L = &r.mu
	return r
}

// wait waits until the registrations change. The caller holds r.mu. A host
// callback does not wait, because its caller can hold what the others wait
// for.
func (r *storeRegistrations) wait() bool {
	if inAnyCallback() {
		return false
	}
	r.changed.Wait()
	return true
}

// errClearing reports that a VM unregisters every module of the store. The
// Cleanup of the VM waits for the leases on its modules. The caller of a host
// callback can hold such a lease, and that callback can need the gate that an
// operation holds. The callback fails if it cannot take the gate at once. For
// this reason, such an operation must not wait for the Cleanup while it holds
// its gate. Instead, it releases its gate, waits, and tries again, as gated
// does.
var errClearing = errors.New("wasmedge: the registrations of the store are being cleared")

// errInstantiating reports that native code instantiates another module in
// the store. The start function of that module can need a gate through its
// host callbacks, which fail if they cannot take the gate at once. An
// operation that holds a gate waits for the instantiation as for errClearing.
var errInstantiating = errors.New("wasmedge: another module is being instantiated in the store")

// gated runs op, which takes a gate of a VM or an Executor. If op returns
// errClearing or errInstantiating, gated waits until that Cleanup or
// instantiation ends, and then runs op again. The wait does not hold the
// gate.
func (r *storeRegistrations) gated(op func() error) error {
	return r.gatedContext(nil, op)
}

// gatedContext is gated for an operation that ends with ctx, if ctx is not
// nil. Once ctx is done, gatedContext returns the error of ctx and does not
// wait.
func (r *storeRegistrations) gatedContext(ctx context.Context, op func() error) error {
	for {
		err := op()
		switch {
		case errors.Is(err, errClearing):
			err = r.awaitWhile(ctx, func() bool { return r.reset == clearingModules })
		case errors.Is(err, errInstantiating):
			err = r.awaitWhile(ctx, func() bool { return r.instantiating })
		default:
			return err
		}
		if err == nil && ctx != nil {
			err = ctx.Err()
		}
		if err != nil {
			return err
		}
	}
}

// awaitWhile waits while busy reports true. If ctx is not nil, the wait ends
// once ctx is done. busy reads r while awaitWhile holds r.mu.
func (r *storeRegistrations) awaitWhile(ctx context.Context, busy func() bool) error {
	if ctx != nil {
		stop := context.AfterFunc(ctx, func() {
			r.mu.Lock()
			r.changed.Broadcast()
			r.mu.Unlock()
		})
		defer stop()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for busy() {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if !r.wait() {
			return ErrResourceInUse
		}
	}
	return nil
}

// beginInstantiation marks a native instantiation in the store of ptr until
// the caller calls the returned function. The caller runs the instantiation
// through a shim, which records it for its thread.
//
// Instantiations in a store run one at a time. The exceptions are those that
// a start function makes through its host callbacks, on the thread of the
// instantiation that includes them. Registrations take the slot too. See
// inSlot.
func (r *storeRegistrations) beginInstantiation(ptr *C.WasmEdge_StoreContext) (func(), error) {
	if C.wasmedgego_InstantiatesInto(ptr) {
		return func() {}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.instantiating {
		return nil, errInstantiating
	}
	r.instantiating = true
	return func() {
		r.mu.Lock()
		r.instantiating = false
		r.changed.Broadcast()
		r.mu.Unlock()
	}, nil
}

// inSlot takes the instantiation slot of the store of ptr for a caller that
// reserved a name with finish. It returns a function that the caller calls
// instead of finish. A failure ends the reservation.
//
// The returned function records the registration before it frees the slot.
// If not, an instantiation in the store can resolve an import from the
// module before the binding records the module. That instantiation then does
// not link to the module.
func (r *storeRegistrations) inSlot(ptr *C.WasmEdge_StoreContext, finish func(moduleRegistration)) (func(moduleRegistration), error) {
	end, err := r.beginInstantiation(ptr)
	if err != nil {
		finish(moduleRegistration{})
		return nil, err
	}
	return func(reg moduleRegistration) {
		finish(reg)
		end()
	}, nil
}

// lookupBlocked reports whether a lookup of name must wait. A reset can
// replace modules that the binding did not record yet. Native code can
// already hold a module under a reserved name, before the binding knows its
// owner.
func (r *storeRegistrations) lookupBlocked(name string) (blocked, missing bool) {
	_, known := r.modules[name]
	if r.reset == clearingModules || (r.reset == addingBuiltIns && !known) {
		return true, false
	}
	_, pending := r.pending[name]
	return false, pending && !known
}

// awaitLookupContext waits until a lookup of name can run, or until ctx is
// done. The caller holds no gate, so a later lookup rarely waits.
func (r *storeRegistrations) awaitLookupContext(ctx context.Context, name string) error {
	return r.awaitWhile(ctx, func() bool {
		blocked, _ := r.lookupBlocked(name)
		return blocked
	})
}

// awaitLookup waits until a lookup of name can run. The caller holds r.mu.
func (r *storeRegistrations) awaitLookup(name string) error {
	for {
		blocked, missing := r.lookupBlocked(name)
		switch {
		case missing:
			return ErrNotFound
		case !blocked:
			return nil
		case !r.wait():
			return ErrNotFound
		}
	}
}

// awaitReset waits until no reset is in progress. The Cleanup of a VM waits
// for the leases on its modules. For this reason, a caller that leases a
// module that already exists calls awaitReset before it takes the lease. If a
// reset starts after that, begin finds it.
func (r *storeRegistrations) awaitReset() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.reset != noReset {
		if !r.wait() {
			return ErrResourceInUse
		}
	}
	return nil
}

// begin reserves only the name that the caller changes, because a start
// function can find and register other modules through its host callbacks.
// It waits for the built-in modules of a new VM, which the VM adds on its
// own. A name that is already in use is a conflict. The caller holds a gate,
// or a lease on the module that it registers. For this reason, begin returns
// errClearing during a Cleanup, and does not wait.
//
// begin needs a lease on ptr, the native store. The caller holds that lease
// until it calls the returned function.
func (r *storeRegistrations) begin(name string, ptr *C.WasmEdge_StoreContext) (func(moduleRegistration), error) {
	r.mu.Lock()
	for r.reset != noReset {
		if r.reset == clearingModules {
			r.mu.Unlock()
			return nil, errClearing
		}
		if !r.wait() {
			r.mu.Unlock()
			return nil, ErrResourceInUse
		}
	}
	if _, pending := r.pending[name]; pending || r.readers[name] != 0 {
		r.mu.Unlock()
		return nil, ErrResourceInUse
	}
	r.pending[name] = struct{}{}
	r.mu.Unlock()
	return func(reg moduleRegistration) {
		r.mu.Lock()
		if reg.ptr != nil {
			r.modules[name] = reg
			if len(r.modules) >= r.sweepAt {
				r.sweepLocked(ptr)
				r.sweepAt = max(registrationSweep, 2*len(r.modules))
			}
		}
		delete(r.pending, name)
		r.changed.Broadcast()
		r.mu.Unlock()
	}, nil
}

// holdName keeps name bound to the selected module until dispatch ends. The
// reason is that native VM dispatch finds the function by name again. The
// caller holds a gate. For this reason, holdName returns errClearing during a
// Cleanup, and does not wait.
func (r *storeRegistrations) holdName(name string) (func(), error) {
	r.mu.Lock()
	if r.reset == clearingModules {
		r.mu.Unlock()
		return nil, errClearing
	}
	if _, pending := r.pending[name]; pending {
		r.mu.Unlock()
		return nil, ErrResourceInUse
	}
	r.readers[name]++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.readers[name]--
		if r.readers[name] == 0 {
			delete(r.readers, name)
		}
		r.changed.Broadcast()
		r.mu.Unlock()
	}, nil
}

// beginAddingBuiltIns excludes registrations while a new VM registers its
// built-in modules, so that the binding records only those as VM-owned. The
// caller holds no executor gate, so it can wait until registrations finish.
func (r *storeRegistrations) beginAddingBuiltIns() (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.reset != noReset || len(r.pending) != 0 {
		if !r.wait() {
			return nil, ErrResourceInUse
		}
	}
	r.reset = addingBuiltIns
	return r.endReset, nil
}

// lockForNewVM takes pluginMu for reading and excludes registrations as
// beginAddingBuiltIns does. It does not wait for one of them while it holds
// the other:
//   - A CLI driver holds pluginMu as long as its program runs. Registrations
//     must not wait for that program.
//   - A registration runs a start function, whose host callbacks can load
//     plugins.
func (r *storeRegistrations) lockForNewVM() (endReset func(), err error) {
	for {
		endReset, err := r.beginAddingBuiltIns()
		if err != nil {
			return nil, err
		}
		if pluginMu.TryRLock() {
			return endReset, nil
		}
		endReset()
		pluginMu.RLock() // Wait for the holder.
		pluginMu.RUnlock()
	}
}

// beginClearing excludes all users while a VM unregisters every module. The
// caller holds the exclusive gate of the VM. For this reason, it must not
// wait for calls or registrations, which can need that gate. It also must
// not wait for the Cleanup of another VM. In that case, beginClearing
// returns errClearing. A new VM adds its modules on its own.
func (r *storeRegistrations) beginClearing() (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.reset != noReset {
		if r.reset == clearingModules {
			return nil, errClearing
		}
		if !r.wait() {
			return nil, ErrResourceInUse
		}
	}
	if len(r.pending) != 0 || len(r.readers) != 0 {
		return nil, ErrResourceInUse
	}
	r.reset = clearingModules
	return r.endReset, nil
}

func (r *storeRegistrations) endReset() {
	r.mu.Lock()
	r.reset = noReset
	r.changed.Broadcast()
	r.mu.Unlock()
}

func deleteStore(ptr *C.WasmEdge_StoreContext) {
	storeNameStorage.Lock()
	defer storeNameStorage.Unlock()
	C.WasmEdge_StoreDelete(ptr)
}

// NewStore creates an owned [*Store]. A module that an [*Executor] registers
// into the store stays alive while it is registered, even if the caller drops
// it. When the caller closes the store or the module, the registration ends.
func NewStore() (*Store, error) {
	ptr := C.WasmEdge_StoreCreate()
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	registrations := newStoreRegistrations()
	s := &Store{registration: registrations}
	s.h.initOwned(s, ptr, deleteStore, registrations.clear)
	return s, nil
}

// clear drops the registrations of a deleted store, with their owner pins.
func (r *storeRegistrations) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.modules)
}

// Close releases the native WasmEdge_StoreContext if s owns it.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	return s.h.closeWith(deleteStore)
}

// FindModule finds a registered [*Module] by name or returns [ErrNotFound].
func (s *Store) FindModule(name string) (*Module, error) {
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return nil, err
	}
	ptr, err := s.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	if s.vm != nil {
		s.h.releaseRLock()
		return s.vm.RegisteredModule(name)
	}
	defer s.h.releaseRLock()
	s.registration.mu.Lock()
	defer s.registration.mu.Unlock()
	if err := s.registration.awaitLookup(name); err != nil {
		return nil, err
	}

	reg, known := s.registration.modules[name]
	var owner nativeViewOwner
	var leased bool
	if known {
		if owner, leased = reg.acquire(); leased {
			defer owner.life.release()
		}
	}

	mPtr := C.wasmedgego_StoreFindModule(ptr, cname, cnameLen)
	runtime.KeepAlive(name)
	if known {
		if reg.ptr != mPtr {
			// The module is gone, for example because it is closed.
			r := s.registration
			if _, pending := r.pending[name]; !pending && r.reset == noReset {
				delete(r.modules, name)
			}
			return nil, ErrNotFound
		}
		// A closed module stays registered while the binding defers its native
		// deletion.
		if !leased {
			return nil, ErrNotFound
		}
		return newBorrowedModule((*C.WasmEdge_ModuleInstanceContext)(mPtr), owner), nil
	}
	// The binding records every module that it registers. It does not know
	// the owner of another module. The store does not keep such a module
	// alive.
	return nil, ErrNotFound
}

// ModuleNames lists the names of all modules registered in the store.
func (s *Store) ModuleNames() ([]string, error) {
	ptr, err := s.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer s.h.releaseRLock()

	return s.registration.names(ptr), nil
}

func (r *storeRegistrations) names(ptr *C.WasmEdge_StoreContext) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := r.sweepLocked(ptr)
	slices.Sort(names)
	return names
}

// sweepLocked drops the registrations of modules that the native store of
// ptr no longer holds under their names, such as closed modules. It returns
// the names of the other modules.
func (r *storeRegistrations) sweepLocked(ptr *C.WasmEdge_StoreContext) []string {
	var names []string
	for name, reg := range r.modules {
		cname, size, _ := goStringPtrAndLen(name)
		// Compare only the pointers. Do not dereference either module. The
		// name is Go-owned, even while the owner of the module closes or the
		// GC collects it.
		found := C.wasmedgego_StoreFindModule(ptr, cname, size)
		runtime.KeepAlive(name)
		if found == reg.ptr {
			names = append(names, name)
		} else if _, pending := r.pending[name]; !pending && r.reset == noReset {
			// No registration can publish a replacement while the caller
			// holds r.mu.
			delete(r.modules, name)
		}
	}
	return names
}

// recordKeptBy records that the store of r registered a module of vm, which
// keeps vm alive. As their number grows, it drops the records of the stores
// that the GC collected.
func (vm *VM) recordKeptBy(r *storeRegistrations) {
	vm.reg.mu.Lock()
	defer vm.reg.mu.Unlock()
	vm.keptBy[weak.Make(r)] = struct{}{}
	if len(vm.keptBy) >= vm.keptBySweepAt {
		maps.DeleteFunc(vm.keptBy, func(ref weak.Pointer[storeRegistrations], _ struct{}) bool {
			return ref.Value() == nil
		})
		vm.keptBySweepAt = max(registrationSweep, 2*len(vm.keptBy))
	}
}

// dropDeleted drops the registrations in other stores that keep vm alive,
// for the modules that vm deleted. Native code unregistered those modules
// from those stores.
func (vm *VM) dropDeleted() {
	vm.reg.mu.Lock()
	var stores []*storeRegistrations
	for ref := range vm.keptBy {
		if r := ref.Value(); r != nil {
			stores = append(stores, r)
		} else {
			delete(vm.keptBy, ref)
		}
	}
	vm.reg.mu.Unlock()
	for _, r := range stores {
		r.mu.Lock()
		for name, reg := range r.modules {
			if _, pending := r.pending[name]; pending || reg.keep != vm {
				continue
			}
			if life := reg.life.Value(); life == nil || life.isClosed() {
				delete(r.modules, name)
			}
		}
		r.mu.Unlock()
	}
}

func nativeStoreNames(ptr *C.WasmEdge_StoreContext) []string {
	storeNameStorage.RLock()
	defer storeNameStorage.RUnlock()
	return storeNamesLocked(ptr)
}

// storeNamesLocked lists the names that the native store of ptr holds
// modules under. The caller holds storeNameStorage.
func storeNamesLocked(ptr *C.WasmEdge_StoreContext) []string {
	n := C.WasmEdge_StoreListModuleLength(ptr)
	return collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
		return C.WasmEdge_StoreListModule(ptr, buf, l)
	})
}
