package wasmedge

// #include "shims.h"
import "C"
import (
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"slices"
	"sync"
	"unsafe"
)

// PageSize is the size of a WebAssembly linear memory page in bytes (64 KiB).
const PageSize = 65536

// wasiMu orders changes of native WASI environments with reads of them.
var wasiMu sync.Mutex

// ErrNotFound reports that a lookup by name finds no module, export, plugin,
// or resource.
var ErrNotFound = errors.New("wasmedge: item not found")

// WASIConfig configures a WASI host module. It contains these settings:
//   - the arguments
//   - the environment variables ("KEY=VALUE")
//   - the preopened directories ("GUEST_PATH:HOST_PATH" or "DIR")
//   - optional custom file descriptors for standard I/O
type WASIConfig struct {
	Args     []string
	Envs     []string
	Preopens []string
	// StdinFd, StdoutFd, and StderrFd are custom stdio file descriptors. If
	// all three are nil, WasmEdge uses the standard descriptors (0, 1, 2). If
	// any is non-nil, the unset descriptors default to 0 (stdin), 1 (stdout),
	// and 2 (stderr).
	//
	// WasmEdge uses each descriptor as it is. It does not duplicate or close
	// the descriptor. Keep the descriptor open while any guest can use the
	// module. Also keep the [os.File] that owns it reachable during that time.
	// A guest can use the module even after the module is closed, because the
	// modules that import from it keep it alive. If you do not keep the
	// descriptor open, guest I/O can reach any file that later reuses the
	// descriptor number.
	StdinFd  *int32
	StdoutFd *int32
	StderrFd *int32
}

func (cfg WASIConfig) resolveFds() (stdin, stdout, stderr C.int32_t, custom bool) {
	if cfg.StdinFd == nil && cfg.StdoutFd == nil && cfg.StderrFd == nil {
		return 0, 1, 2, false
	}
	inFd, outFd, errFd := int32(0), int32(1), int32(2)
	if cfg.StdinFd != nil {
		inFd = *cfg.StdinFd
	}
	if cfg.StdoutFd != nil {
		outFd = *cfg.StdoutFd
	}
	if cfg.StderrFd != nil {
		errFd = *cfg.StderrFd
	}
	return C.int32_t(inFd), C.int32_t(outFd), C.int32_t(errFd), true
}

func wasiHandlers(in, out, stderr C.int32_t, custom bool) ([3]C.uint64_t, error) {
	var handlers [3]C.uint64_t
	for i, fd := range [...]C.int32_t{in, out, stderr} {
		if !bool(C.wasmedgego_WASIResolveFd(fd, C.bool(custom), &handlers[i])) {
			return handlers, fmt.Errorf("%w: invalid WASI descriptor %d for stdio %d", ErrInvalidArgument, fd, i)
		}
	}
	return handlers, nil
}

// firstPreopenFd is the descriptor of the first preopened directory. WASI
// numbers the preopened directories from the descriptor after stdio.
const firstPreopenFd = 3

// boundWASIPreopens counts, up to want, the preopened directories that the
// WASI module of ptr received from an initialization that started with no
// preopened directories. WasmEdge numbers the directories that it opens from
// firstPreopenFd upward. It skips the other directories with only a log
// message.
func boundWASIPreopens(ptr *C.WasmEdge_ModuleInstanceContext, want int) int {
	var handler C.uint64_t
	bound := 0
	for bound < want && C.WasmEdge_ModuleInstanceWASIGetNativeHandler(ptr, C.int32_t(firstPreopenFd+bound), &handler) == 0 {
		bound++
	}
	return bound
}

func errUnboundPreopens(bound, want int) error {
	return fmt.Errorf("%w: WasmEdge could not open %d of %d WASI preopened directories", ErrInvalidArgument, want-bound, want)
}

func checkWASIHandlers(ptr *C.WasmEdge_ModuleInstanceContext, handlers [3]C.uint64_t, allowMissing bool) error {
	for i, want := range handlers {
		var got C.uint64_t
		if C.WasmEdge_ModuleInstanceWASIGetNativeHandler(ptr, C.int32_t(i), &got) != 0 {
			if allowMissing {
				continue
			}
			return fmt.Errorf("%w: WASI stdio %d was not installed", ErrInvalidArgument, i)
		}
		if got != want {
			return fmt.Errorf("%w: WASI stdio %d already uses another descriptor; create a new WASI module", ErrWrongVMWorkflow, i)
		}
	}
	return nil
}

// Module wraps WasmEdge_ModuleInstanceContext. It represents one of these
// modules:
//   - a host module (import object)
//   - a WASI or plugin module
//   - an instantiated WebAssembly module
type Module struct {
	h cHandle[*C.WasmEdge_ModuleInstanceContext]
	// node defers the native deletion of an owned module.
	node *linkNode
	// host reports whether the module is a host module, which runs no guest
	// code.
	host bool
}

// errIsolated reports an operation that can let other code reach the modules
// of a VM that keeps them to itself. See [RunMode].
func errIsolated(op string) error {
	return fmt.Errorf("%w: %s: a VM in RunModeLazyJIT, or one that compiles code to update statistics, keeps its modules to itself", ErrWrongVMWorkflow, op)
}

// hostAddMu orders the additions of tables and globals to host modules
// against their registration in a VM that keeps its modules to itself.
var hostAddMu sync.Mutex

// isHost reports whether m is, or is a view of, a host module.
func (m *Module) isHost() bool {
	owner, ok := m.pinTarget().owner.(*Module)
	return ok && owner.host
}

// errNotHostModule reports an addition to a module that is not a host module
// from NewModule, NewModuleWithData, or NewWASIModule. An example is a view of
// a guest module from CallFrame.Module. Native code does not finalize that
// guest module until its start function returns.
func errNotHostModule() error {
	return fmt.Errorf("%w: only a host module from NewModule, NewModuleWithData, or NewWASIModule takes additions", ErrWrongVMWorkflow)
}

// keepFreeOfReferences checks that the host module of mPtr, which m leases,
// has no table or global that can hold a reference. If not, a VM that keeps
// its modules to itself can store references to its functions there. Other
// modules and Go code can then call those functions. keepFreeOfReferences
// keeps the module in that state until the caller calls the returned
// release. A registration that fails calls release.
//
// The functions of a plugin can keep a reference that they get, and call it
// later through another executor. Go functions cannot do this. For this
// reason, a plugin module must have no function that takes or returns a
// reference.
func (m *Module) keepFreeOfReferences(mPtr *C.WasmEdge_ModuleInstanceContext) (release func(), err error) {
	hostAddMu.Lock()
	defer hostAddMu.Unlock()
	if C.WasmEdge_ModuleInstanceListTableLength(mPtr) != 0 {
		return nil, errIsolated("registering a host module with a table")
	}
	if owner, ok := m.pinTarget().owner.(*Module); !ok || owner.node == nil || !owner.node.goHost {
		n := C.WasmEdge_ModuleInstanceListFunctionLength(mPtr)
		names := collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
			return C.WasmEdge_ModuleInstanceListFunction(mPtr, buf, l)
		})
		for _, name := range names {
			cname, cnameLen, err := goStringPtrAndLen(name)
			if err != nil {
				return nil, err
			}
			fPtr := C.wasmedgego_ModuleInstanceFindFunction(mPtr, cname, cnameLen)
			runtime.KeepAlive(name)
			if fPtr != nil && hasRefTypes(C.WasmEdge_FunctionInstanceGetFunctionType(fPtr), true) {
				return nil, errIsolated("registering a plugin module whose functions take or return references")
			}
		}
	}
	n := C.WasmEdge_ModuleInstanceListGlobalLength(mPtr)
	names := collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
		return C.WasmEdge_ModuleInstanceListGlobal(mPtr, buf, l)
	})
	for _, name := range names {
		cname, cnameLen, err := goStringPtrAndLen(name)
		if err != nil {
			return nil, err
		}
		gPtr := C.wasmedgego_ModuleInstanceFindGlobal(mPtr, cname, cnameLen)
		runtime.KeepAlive(name)
		if gPtr != nil && valTypeFromC(C.WasmEdge_GlobalTypeGetValType(C.WasmEdge_GlobalInstanceGetGlobalType(gPtr))).IsRef() {
			return nil, errIsolated("registering a host module with a reference global")
		}
	}
	view := m.h.view
	view.mu.Lock()
	view.referenceFree++
	view.mu.Unlock()
	return func() {
		view.mu.Lock()
		view.referenceFree--
		view.mu.Unlock()
	}, nil
}

// mustStayReferenceFree reports whether a VM that keeps its modules to itself
// registered the host module that m leases. The caller holds hostAddMu.
func (m *Module) mustStayReferenceFree() bool {
	m.h.view.mu.Lock()
	defer m.h.view.mu.Unlock()
	return m.h.view.referenceFree != 0
}

// wasiModules holds the native WASI modules that the binding created or that
// a VM registered. For each module, it records whether the module received
// preopened directories, which guests can close or renumber. Native WasmEdge
// reports no WASI stdio for a WASI module that is not initialized. WASI stdio
// is the only other sign of a WASI module.
//
// The binding removes an entry before the deletion of its module. The reason
// is that a new module can reuse its address. wasiMu orders the changes of
// an entry's value.
var wasiModules sync.Map // *C.WasmEdge_ModuleInstanceContext -> bool

func errNotWASIModule() error {
	return fmt.Errorf("%w: not a WASI module", ErrWrongVMWorkflow)
}

func isWASIModule(ptr *C.WasmEdge_ModuleInstanceContext) bool {
	_, ok := wasiModules.Load(ptr)
	return ok
}

// hasWASIPreopens reports whether the WASI module of ptr received preopened
// directories. The caller holds wasiMu.
func hasWASIPreopens(ptr *C.WasmEdge_ModuleInstanceContext) bool {
	if preopens, ok := wasiModules.Load(ptr); ok && preopens.(bool) {
		return true
	}
	var preopen C.uint64_t
	return C.WasmEdge_ModuleInstanceWASIGetNativeHandler(ptr, firstPreopenFd, &preopen) == 0
}

// A linkNode is a native module in the graph of the modules that
// [Executor.Instantiate] and [Executor.Register] link. Native WasmEdge keeps
// a module alive while the modules that import from it are alive, even after
// the module closes. References from the tables and globals of other modules
// to its functions or GC objects do not keep it alive.
//
// A module can store such references in the tables and globals that it
// imports. It can also pass them to the functions that it imports, which can
// store them. The node of such a module is a writer. The binding deletes a
// writer natively only after no open module can reach it. A module reaches
// the modules that it imported from, and the writers that stored references
// in it.
type linkNode struct {
	// linkGraph.mu guards the fields.
	open      bool        // Go code can call into the module
	held      int         // instantiations that can link to the module
	providers []*linkNode // the modules that it imported from
	writers   []*linkNode // the writers that imported from it
	writes    bool        // it can store references in a provider
	deleted   bool
	// goHost marks a host module of Go functions, which keep no references
	// to guest functions or objects. It never changes.
	goHost bool
	// ptr is the module that the binding deletes, or nil for one that its
	// owner, such as a VM, deletes.
	ptr *C.WasmEdge_ModuleInstanceContext
}

var linkGraph = struct {
	mu      sync.Mutex
	roots   map[*linkNode]struct{} // linked nodes that are open or held
	pending map[*linkNode]struct{} // closed writers that are not deleted
}{roots: make(map[*linkNode]struct{}), pending: make(map[*linkNode]struct{})}

func (n *linkNode) updateRootLocked() {
	if n.open || n.held > 0 {
		linkGraph.roots[n] = struct{}{}
	} else {
		delete(linkGraph.roots, n)
	}
}

func linkLocked(importer, provider *linkNode, writes bool) {
	if !slices.Contains(importer.providers, provider) {
		importer.providers = append(importer.providers, provider)
	}
	if writes {
		importer.writes = true
		if !slices.Contains(provider.writers, importer) {
			provider.writers = append(provider.writers, importer)
		}
	}
	importer.updateRootLocked()
	provider.updateRootLocked()
}

// sweepLocked marks as deleted the closed writers that no open or held module
// reaches. It returns the modules to delete natively.
func sweepLocked() []*C.WasmEdge_ModuleInstanceContext {
	if len(linkGraph.pending) == 0 {
		return nil
	}
	reached := make(map[*linkNode]bool)
	var stack []*linkNode
	for n := range linkGraph.roots {
		reached[n] = true
		stack = append(stack, n)
	}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, next := range slices.Concat(n.providers, n.writers) {
			if !reached[next] {
				reached[next] = true
				stack = append(stack, next)
			}
		}
	}
	var deletes []*C.WasmEdge_ModuleInstanceContext
	for n := range linkGraph.pending {
		if !reached[n] {
			n.deleted = true
			delete(linkGraph.pending, n)
			deletes = append(deletes, n.ptr)
		}
	}
	return deletes
}

// deleteModulesLocked deletes the modules of ptrs natively, which
// unregisters them from their stores. The caller holds linkGraph.mu. If not,
// an instantiation that holds a module only after a sweep can link to it
// natively before its deletion. Through that module, the instantiation can
// then reach the writers that the sweep freed.
func deleteModulesLocked(ptrs []*C.WasmEdge_ModuleInstanceContext) {
	for _, ptr := range ptrs {
		deleteModule(ptr)
	}
}

// linkClosed runs when a module closes on the Go side, after the close
// releases the graph of linked modules. Tests replace it.
var linkClosed = func() {}

// close ends the Go side of an owned module. It deletes the module natively
// at once, unless the module is a writer. A writer waits until no open module
// reaches it.
func (n *linkNode) close() {
	linkGraph.mu.Lock()
	n.open = false
	n.updateRootLocked()
	var deletes []*C.WasmEdge_ModuleInstanceContext
	if n.writes {
		linkGraph.pending[n] = struct{}{}
	} else {
		n.deleted = true
		deletes = append(deletes, n.ptr)
	}
	deleteModulesLocked(append(deletes, sweepLocked()...))
	linkGraph.mu.Unlock()
	linkClosed()
}

// linkNode returns the node of the module that l guards.
func (l *nativeLifetime) linkNode() *linkNode {
	linkGraph.mu.Lock()
	defer linkGraph.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.node == nil {
		l.node = &linkNode{open: !l.closed}
	}
	return l.node
}

// closeLinks closes the node of the module that l guards, once l is closed.
// It closes the node only if the owner of l deletes the module, as a VM
// deletes its own modules. The owner calls closeLinks after it deletes the
// module natively, which unregisters the module. If not, a module that links
// to it can reach the writers that the sweep frees.
func (l *nativeLifetime) closeLinks() {
	linkGraph.mu.Lock()
	l.mu.Lock()
	n := l.node
	l.mu.Unlock()
	if n == nil || n.ptr != nil || !n.open {
		linkGraph.mu.Unlock()
		return
	}
	n.open = false
	n.updateRootLocked()
	deleteModulesLocked(sweepLocked())
	linkGraph.mu.Unlock()
	linkClosed()
}

// providerLinks holds the nodes of the modules that an instantiation imports
// from, until the new module links to them. This way, the binding deletes
// none of them with references that the new module can reach.
type providerLinks struct {
	registrations *storeRegistrations
	sPtr          *C.WasmEdge_StoreContext
	imports       map[string]importRefs
	// stores reports whether the module can put references outside itself,
	// without which it writes no provider.
	stores bool
	held   map[string]*linkNode
}

// holdProviders reads the imports of the module of ast through the lease on
// aPtr, which the caller holds during the instantiation.
func holdProviders(store *Store, sPtr *C.WasmEdge_StoreContext, ast *ASTModule, aPtr *C.WasmEdge_ASTModuleContext) *providerLinks {
	p := &providerLinks{registrations: store.registration, sPtr: sPtr, imports: moduleImports(aPtr, ast.validated.Load()), held: make(map[string]*linkNode)}
	for _, refs := range p.imports {
		if refs.storage || refs.calls {
			p.stores = ast.storesReferencesOutside(aPtr)
			break
		}
	}
	for name := range p.imports {
		if n := p.registered(name); n != nil {
			linkGraph.mu.Lock()
			n.held++
			n.updateRootLocked()
			linkGraph.mu.Unlock()
			p.held[name] = n
		}
	}
	return p
}

// registered returns the node of the module that the store holds under name,
// if the binding registered it.
func (p *providerLinks) registered(name string) *linkNode {
	r := p.registrations
	r.mu.Lock()
	reg, known := r.modules[name]
	r.mu.Unlock()
	cname, size, err := goStringPtrAndLen(name)
	// The linker resolves an import through the store.
	if !known || err != nil || C.wasmedgego_StoreFindModule(p.sPtr, cname, size) != reg.ptr {
		return nil
	}
	runtime.KeepAlive(name)
	if life := reg.life.Value(); life != nil {
		return life.linkNode()
	}
	return nil
}

// release links m, the module that the instantiation made, if any, to the
// modules that it imported from and ends the holds.
func (p *providerLinks) release(m *linkNode) {
	// A held module that closed meanwhile is no longer registered. Also link
	// to a module that took its name.
	replaced := make(map[string]*linkNode)
	if m != nil {
		for name := range p.imports {
			if n := p.registered(name); n != nil && n != p.held[name] {
				replaced[name] = n
			}
		}
	}
	linkGraph.mu.Lock()
	if m != nil {
		for name, refs := range p.imports {
			for _, n := range []*linkNode{p.held[name], replaced[name]} {
				if n != nil {
					linkLocked(m, n, p.stores && (refs.storage || (refs.calls && !n.goHost)))
				}
			}
		}
	}
	for _, n := range p.held {
		n.held--
		n.updateRootLocked()
	}
	deleteModulesLocked(sweepLocked())
	linkGraph.mu.Unlock()
}

// importRefs reports how a module can put references into one provider. If
// storage is true, the module can store them in a table or a mutable
// reference global that it imports. If calls is true, it can pass them to
// code of the provider. It can call such code in these ways:
//   - through an imported function or tag with a parameter of a reference type
//   - through the function references in an imported global of a reference
//     type
//   - through the function references that an imported function returns
//
// Only the code of a guest module or a native plugin can keep such
// references.
type importRefs struct {
	storage, calls bool
}

// moduleImports reports the modules that the module of aPtr imports from,
// and how it can put references into each. Native code resolves the type of
// a tag only when it validates the module. For this reason, a tag of a module
// that [Validator.Validate] did not validate counts as a tag that takes
// references. If a VM validates the module in place, its tags still count
// that way. This is only conservative.
func moduleImports(aPtr *C.WasmEdge_ASTModuleContext, validated bool) map[string]importRefs {
	n := C.WasmEdge_ASTModuleListImportsLength(aPtr)
	if n == 0 {
		return nil
	}
	cimps := make([]*C.WasmEdge_ImportTypeContext, int(n))
	actual := C.WasmEdge_ASTModuleListImports(aPtr, unsafe.SliceData(cimps), n)
	imports := make(map[string]importRefs)
	for _, imp := range cimps[:int(min(n, actual))] {
		name := fromWasmEdgeString(C.WasmEdge_ImportTypeGetModuleName(imp))
		refs := imports[name]
		switch ExternalType(C.WasmEdge_ImportTypeGetExternalType(imp)) {
		case ExternalTable:
			refs.storage = true
		case ExternalGlobal:
			switch gt := C.WasmEdge_ImportTypeGetGlobalType(aPtr, imp); {
			case gt == nil:
				refs.storage = true
			case !valTypeFromC(C.WasmEdge_GlobalTypeGetValType(gt)).IsRef():
			case Mutability(C.WasmEdge_GlobalTypeGetMutability(gt)) == MutabilityVar:
				refs.storage = true
			default:
				refs.calls = true
			}
		case ExternalFunction:
			refs.calls = refs.calls || hasRefTypes(C.WasmEdge_ImportTypeGetFunctionType(aPtr, imp), true)
		case ExternalTag:
			if !validated {
				refs.calls = true
				break
			}
			tt := C.WasmEdge_ImportTypeGetTagType(aPtr, imp)
			refs.calls = refs.calls || tt == nil || hasRefTypes(C.WasmEdge_TagTypeGetFunctionType(tt), false)
		}
		imports[name] = refs
	}
	return imports
}

// hasRefTypes reports whether the function type of ft is unknown, or has a
// parameter of a reference type. With results, a result of a reference type
// also counts.
func hasRefTypes(ft *C.WasmEdge_FunctionTypeContext, results bool) bool {
	if ft == nil {
		return true
	}
	isRef := func(t C.WasmEdge_ValType) bool { return valTypeFromC(t).IsRef() }
	if n := C.WasmEdge_FunctionTypeGetParametersLength(ft); n != 0 {
		types := make([]C.WasmEdge_ValType, int(n))
		n = C.WasmEdge_FunctionTypeGetParameters(ft, unsafe.SliceData(types), n)
		if slices.ContainsFunc(types[:int(n)], isRef) {
			return true
		}
	}
	if n := C.WasmEdge_FunctionTypeGetReturnsLength(ft); results && n != 0 {
		types := make([]C.WasmEdge_ValType, int(n))
		n = C.WasmEdge_FunctionTypeGetReturns(ft, unsafe.SliceData(types), n)
		return slices.ContainsFunc(types[:int(n)], isRef)
	}
	return false
}

func deleteModule(ptr *C.WasmEdge_ModuleInstanceContext) {
	wasiModules.Delete(ptr)
	storeNameStorage.Lock()
	defer storeNameStorage.Unlock()
	C.WasmEdge_ModuleInstanceDelete(ptr)
}

func newOwnedModule(ptr *C.WasmEdge_ModuleInstanceContext) *Module {
	node := &linkNode{open: true, ptr: ptr}
	m := &Module{node: node}
	m.h.initOwned(m, ptr, func(*C.WasmEdge_ModuleInstanceContext) { node.close() }, nil)
	m.h.view.node = node
	return m
}

func newBorrowedModule(ptr *C.WasmEdge_ModuleInstanceContext, owner nativeViewOwner) *Module {
	if ptr == nil {
		return nil
	}
	m := &Module{}
	m.h.initBorrowed(ptr, owner)
	return m
}

// NewModule creates a mutable host [*Module] with the given export name.
// Until the first execution of the module, you can add host instances to it
// with [Module.AddFunction], [Module.AddTable], [Module.AddMemory], and
// [Module.AddGlobal].
func NewModule(name string) (*Module, error) {
	return createHostModule(name, nil, false)
}

// NewModuleWithData creates a mutable host [*Module] and attaches the Go
// value hostData to it. [Module.HostData] returns that value.
func NewModuleWithData(name string, hostData any) (*Module, error) {
	return createHostModule(name, hostData, true)
}

func createHostModule(name string, hostData any, hasUserData bool) (*Module, error) {
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return nil, err
	}
	stateID := allocModuleHostState(hostData, hasUserData)
	ptr := C.wasmedgego_ModuleInstanceCreateWithData(cname, cnameLen, C.uintptr_t(stateID))
	runtime.KeepAlive(name)
	if ptr == nil {
		goModuleHostDataFinalizer(C.uintptr_t(stateID))
		return nil, ErrAllocationFailed
	}
	m := newOwnedModule(ptr)
	m.host = true
	m.node.goHost = true
	return m, nil
}

// NewWASIModule creates an owned WASI host [*Module] initialized with cfg. It
// returns [ErrInvalidArgument] if WasmEdge cannot open a preopened directory.
func NewWASIModule(cfg WASIConfig) (*Module, error) {
	cargs, err := newCStringArray(cfg.Args, "Args")
	if err != nil {
		return nil, err
	}
	defer cargs.free()

	cenvs, err := newCStringArray(cfg.Envs, "Envs")
	if err != nil {
		return nil, err
	}
	defer cenvs.free()

	cpre, err := newCStringArray(cfg.Preopens, "Preopens")
	if err != nil {
		return nil, err
	}
	defer cpre.free()

	inFd, outFd, errFd, custom := cfg.resolveFds()
	handlers, err := wasiHandlers(inFd, outFd, errFd, custom)
	if err != nil {
		return nil, err
	}
	var ptr *C.WasmEdge_ModuleInstanceContext
	if custom {
		ptr = C.WasmEdge_ModuleInstanceCreateWASIWithFds(
			cargs.ptr(), cargs.len(),
			cenvs.ptr(), cenvs.len(),
			cpre.ptr(), cpre.len(),
			inFd, outFd, errFd,
		)
	} else {
		ptr = C.WasmEdge_ModuleInstanceCreateWASI(
			cargs.ptr(), cargs.len(),
			cenvs.ptr(), cenvs.len(),
			cpre.ptr(), cpre.len(),
		)
	}
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	if err := checkWASIHandlers(ptr, handlers, false); err != nil {
		deleteModule(ptr)
		return nil, err
	}
	if bound := boundWASIPreopens(ptr, len(cfg.Preopens)); bound != len(cfg.Preopens) {
		deleteModule(ptr)
		return nil, errUnboundPreopens(bound, len(cfg.Preopens))
	}
	wasiModules.Store(ptr, len(cfg.Preopens) != 0)
	m := newOwnedModule(ptr)
	m.host = true
	return m, nil
}

// Close releases the native WasmEdge_ModuleInstanceContext if m owns it.
//
// A module from [Executor.Instantiate] or [Executor.Register] can put
// references to its functions into a module that it imports from:
//   - in a table or global that it imports
//   - as arguments of a function that it imports
//
// For this reason, the binding deletes such a module natively only after no
// open module can reach those references. See the package documentation.
// Until then, the registered name of the module stays in use.
func (m *Module) Close() error {
	if m == nil {
		return nil
	}
	return m.h.closeWith(func(*C.WasmEdge_ModuleInstanceContext) { m.node.close() })
}

// InitWASI initializes a WASI [*Module], such as one from [VM.WASIModule],
// with the given [WASIConfig]. It can also initialize the module again. For a
// module that is not a WASI module, it returns [ErrWrongVMWorkflow]. Use
// [NewWASIModule] when a standard descriptor already maps to a different
// native handler.
//
// You can set the preopened directories of a module only once. InitWASI with
// Preopens returns [ErrWrongVMWorkflow] for a module that already received
// preopened directories. This is also true after its guests closed them. A
// call without Preopens keeps the current directories open. Use
// [NewWASIModule] to change them.
//
// If WasmEdge cannot open a preopened directory, InitWASI returns
// [ErrInvalidArgument]. In that case, the module keeps the directories that
// WasmEdge opened, if any.
//
// InitWASI waits for the operations of the VM that owns the module, such as a
// module from [VM.WASIModule]. A guest of another VM or [Executor] must not
// use the module while InitWASI runs.
func (m *Module) InitWASI(cfg WASIConfig) error {
	if vm, ok := m.h.currentOwner().(*VM); ok {
		vmPtr, err := vm.acquireOperation()
		if err != nil {
			return err
		}
		defer vm.h.releaseRLock()
		unlock, err := vm.lock(vmPtr, exclusiveAccess)
		if err != nil {
			return err
		}
		defer unlock()
	}
	wasiMu.Lock()
	defer wasiMu.Unlock()
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return err
	}
	defer m.h.releaseRLock()
	if !isWASIModule(ptr) && !hasWASIStdioLocked(ptr) {
		return errNotWASIModule()
	}

	cargs, err := newCStringArray(cfg.Args, "Args")
	if err != nil {
		return err
	}
	defer cargs.free()

	cenvs, err := newCStringArray(cfg.Envs, "Envs")
	if err != nil {
		return err
	}
	defer cenvs.free()

	cpre, err := newCStringArray(cfg.Preopens, "Preopens")
	if err != nil {
		return err
	}
	defer cpre.free()

	inFd, outFd, errFd, custom := cfg.resolveFds()
	handlers, err := wasiHandlers(inFd, outFd, errFd, custom)
	if err != nil {
		return err
	}
	if err := checkWASIHandlers(ptr, handlers, true); err != nil {
		return err
	}
	// WasmEdge adds preopens, but it does not replace the descriptors that
	// exist. For this reason, it ignores a new directory, and the old one
	// stays open.
	if len(cfg.Preopens) != 0 && hasWASIPreopens(ptr) {
		return fmt.Errorf("%w: WASI preopens are already set; create a new WASI module", ErrWrongVMWorkflow)
	}
	if custom {
		C.WasmEdge_ModuleInstanceInitWASIWithFds(
			ptr,
			cargs.ptr(), cargs.len(),
			cenvs.ptr(), cenvs.len(),
			cpre.ptr(), cpre.len(),
			inFd, outFd, errFd,
		)
	} else {
		C.WasmEdge_ModuleInstanceInitWASI(
			ptr,
			cargs.ptr(), cargs.len(),
			cenvs.ptr(), cenvs.len(),
			cpre.ptr(), cpre.len(),
		)
	}
	bound := boundWASIPreopens(ptr, len(cfg.Preopens))
	if bound != 0 && isWASIModule(ptr) {
		wasiModules.Store(ptr, true)
	}
	if err := checkWASIHandlers(ptr, handlers, false); err != nil {
		return err
	}
	if bound != len(cfg.Preopens) {
		err := errUnboundPreopens(bound, len(cfg.Preopens))
		if bound != 0 {
			err = fmt.Errorf("%w; create a new WASI module to change the preopens", err)
		}
		return err
	}
	return nil
}

// WASIExitCode returns the exit code that a WASI module records after `_start`
// runs. For a module that is not a WASI module, such as an instantiated
// WebAssembly module, it returns [ErrWrongVMWorkflow].
func (m *Module) WASIExitCode() (uint32, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer m.h.releaseRLock()
	// Native WasmEdge reports EXIT_FAILURE for any other module.
	if !isWASIModule(ptr) && !hasWASIStdio(ptr) {
		return 0, errNotWASIModule()
	}
	return uint32(C.WasmEdge_ModuleInstanceWASIGetExitCode(ptr)), nil
}

// hasWASIStdio reports whether ptr is a WASI module with standard input
// installed, which every initialized WASI module has.
func hasWASIStdio(ptr *C.WasmEdge_ModuleInstanceContext) bool {
	wasiMu.Lock()
	defer wasiMu.Unlock()
	return hasWASIStdioLocked(ptr)
}

// hasWASIStdioLocked is hasWASIStdio for a caller that holds wasiMu.
func hasWASIStdioLocked(ptr *C.WasmEdge_ModuleInstanceContext) bool {
	var handler C.uint64_t
	return C.WasmEdge_ModuleInstanceWASIGetNativeHandler(ptr, 0, &handler) == 0
}

// WASINativeHandler resolves a WASI virtual file descriptor to its host OS
// descriptor or handle.
func (m *Module) WASINativeHandler(fd int32) (uint64, error) {
	wasiMu.Lock()
	defer wasiMu.Unlock()
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer m.h.releaseRLock()
	var native C.uint64_t
	rc := C.WasmEdge_ModuleInstanceWASIGetNativeHandler(ptr, C.int32_t(fd), &native)
	if rc != 0 {
		return 0, ErrNotFound
	}
	return uint64(native), nil
}

// Name returns the module instance's exported module name.
func (m *Module) Name() (string, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return "", err
	}
	defer m.h.releaseRLock()
	return fromWasmEdgeString(C.WasmEdge_ModuleInstanceGetModuleName(ptr)), nil
}

// HostData returns the user data that [NewModuleWithData] attached, if any.
func (m *Module) HostData() (any, bool, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, false, err
	}
	stateID := uintptr(C.wasmedgego_ModuleInstanceGetHostData(ptr))
	m.h.releaseRLock()

	st, ok := getModuleHostState(stateID)
	if !ok {
		return nil, false, nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.userData, st.hasUserData, nil
}

// AddFunction exports fn under name and transfers ownership of fn into m on
// success. In WasmEdge 0.18.1, AddFunction fails with [ErrWrongVMWorkflow] for
// an already-finalized module, and the caller keeps ownership of fn. A Go host
// function requires a module from [NewModule] or [NewModuleWithData].
//
// AddFunction, [Module.AddTable], [Module.AddMemory], and [Module.AddGlobal]
// add only to these modules:
//   - a host module from [NewModule], [NewModuleWithData], or
//     [NewWASIModule]
//   - a view of such a host module
//
// They return [ErrWrongVMWorkflow] for another module, such as a guest module
// from [CallFrame.Module] while its start function runs.
func (m *Module) AddFunction(name string, fn *Function) error {
	if fn == nil {
		return fmt.Errorf("%w: nil Function", ErrInvalidArgument)
	}
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return err
	}
	mPtr, err := m.h.acquireRLock()
	if err != nil {
		return err
	}
	defer m.h.releaseRLock()
	if !m.isHost() {
		return errNotHostModule()
	}

	if err := fn.h.lockTransfer(); err != nil {
		return err
	}
	defer fn.h.unlockTransfer()
	if fn.h.closed || fn.h.ptr == nil {
		return ErrClosed
	}
	if !fn.h.owned {
		return fmt.Errorf("%w: cannot add borrowed Function to Module", ErrInvalidArgument)
	}

	hostID := fn.hostID
	var state *moduleHostState
	if hostID != 0 {
		state, _ = getModuleHostState(uintptr(C.wasmedgego_ModuleInstanceGetHostData(mPtr)))
		if state == nil {
			return fmt.Errorf("%w: module cannot own Go host callbacks", ErrWrongVMWorkflow)
		}
	}
	res := C.wasmedgego_ModuleInstanceAddFunction(mPtr, cname, cnameLen, fn.h.ptr)
	runtime.KeepAlive(name)
	if err := checkResult(res); err != nil {
		return err
	}

	fn.hostID = 0
	fn.h.disownLocked()
	if state != nil {
		state.mu.Lock()
		state.hostFuncIDs = append(state.hostFuncIDs, hostID)
		state.mu.Unlock()
	}
	return nil
}

// AddTable exports tbl under name and transfers ownership of tbl into m on
// success. If a VM that keeps its modules to itself registered m, AddTable
// returns [ErrWrongVMWorkflow].
func (m *Module) AddTable(name string, tbl *Table) error {
	if tbl == nil {
		return fmt.Errorf("%w: nil Table", ErrInvalidArgument)
	}
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return err
	}
	mPtr, err := m.h.acquireRLock()
	if err != nil {
		return err
	}
	defer m.h.releaseRLock()
	if !m.isHost() {
		return errNotHostModule()
	}

	if err := tbl.h.lockTransfer(); err != nil {
		return err
	}
	defer tbl.h.unlockTransfer()
	if tbl.h.closed || tbl.h.ptr == nil {
		return ErrClosed
	}
	if !tbl.h.owned {
		return fmt.Errorf("%w: cannot add borrowed Table to Module", ErrInvalidArgument)
	}

	if tbl.slots.hasReferences() {
		return fmt.Errorf("%w: container still retains a function reference", ErrResourceInUse)
	}

	hostAddMu.Lock()
	defer hostAddMu.Unlock()
	if m.mustStayReferenceFree() {
		return errIsolated("adding a table to a host module that such a VM registered")
	}
	res := C.wasmedgego_ModuleInstanceAddTable(mPtr, cname, cnameLen, tbl.h.ptr)
	runtime.KeepAlive(name)
	if err := checkResult(res); err != nil {
		return err
	}
	tbl.h.disownLocked()
	return nil
}

// AddMemory exports mem under name and transfers ownership of mem into m on
// success.
func (m *Module) AddMemory(name string, mem *Memory) error {
	if mem == nil {
		return fmt.Errorf("%w: nil Memory", ErrInvalidArgument)
	}
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return err
	}
	mPtr, err := m.h.acquireRLock()
	if err != nil {
		return err
	}
	defer m.h.releaseRLock()
	if !m.isHost() {
		return errNotHostModule()
	}

	if err := mem.h.lockTransfer(); err != nil {
		return err
	}
	defer mem.h.unlockTransfer()
	if mem.h.closed || mem.h.ptr == nil {
		return ErrClosed
	}
	if !mem.h.owned {
		return fmt.Errorf("%w: cannot add borrowed Memory to Module", ErrInvalidArgument)
	}

	res := C.wasmedgego_ModuleInstanceAddMemory(mPtr, cname, cnameLen, mem.h.ptr)
	runtime.KeepAlive(name)
	if err := checkResult(res); err != nil {
		return err
	}
	mem.h.disownLocked()
	return nil
}

// AddGlobal exports glob under name and transfers ownership of glob into m on
// success. If a VM that keeps its modules to itself registered m, AddGlobal
// returns [ErrWrongVMWorkflow] for a global of a reference type.
func (m *Module) AddGlobal(name string, glob *Global) error {
	if glob == nil {
		return fmt.Errorf("%w: nil Global", ErrInvalidArgument)
	}
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return err
	}
	mPtr, err := m.h.acquireRLock()
	if err != nil {
		return err
	}
	defer m.h.releaseRLock()
	if !m.isHost() {
		return errNotHostModule()
	}

	if err := glob.h.lockTransfer(); err != nil {
		return err
	}
	defer glob.h.unlockTransfer()
	if glob.h.closed || glob.h.ptr == nil {
		return ErrClosed
	}
	if !glob.h.owned {
		return fmt.Errorf("%w: cannot add borrowed Global to Module", ErrInvalidArgument)
	}

	if glob.slots.hasReferences() {
		return fmt.Errorf("%w: container still retains a function reference", ErrResourceInUse)
	}

	hostAddMu.Lock()
	defer hostAddMu.Unlock()
	gt := C.WasmEdge_GlobalInstanceGetGlobalType(glob.h.ptr)
	if m.mustStayReferenceFree() && gt != nil && valTypeFromC(C.WasmEdge_GlobalTypeGetValType(gt)).IsRef() {
		return errIsolated("adding a reference global to a host module that such a VM registered")
	}
	res := C.wasmedgego_ModuleInstanceAddGlobal(mPtr, cname, cnameLen, glob.h.ptr)
	runtime.KeepAlive(name)
	if err := checkResult(res); err != nil {
		return err
	}
	glob.h.disownLocked()
	return nil
}

func (m *Module) pinTarget() nativeViewOwner {
	return m.h.pinTarget(m)
}

func (m *Module) registrationOwner() (nativeViewOwner, error) {
	pin := m.pinTarget()
	if pin.life == nil || pin.life.temporary {
		return nativeViewOwner{}, fmt.Errorf("%w: only persistent modules can be registered", ErrWrongVMWorkflow)
	}
	switch pin.owner.(type) {
	case *Module, *VM:
		return pin, nil
	default:
		return nativeViewOwner{}, fmt.Errorf("%w: module has no persistent registration owner", ErrWrongVMWorkflow)
	}
}

// FindFunction finds an exported [*Function] by name or returns [ErrNotFound].
func (m *Module) FindFunction(name string) (*Function, error) {
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return nil, err
	}
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()

	fnPtr := C.wasmedgego_ModuleInstanceFindFunction(ptr, cname, cnameLen)
	runtime.KeepAlive(name)
	if fnPtr == nil {
		return nil, ErrNotFound
	}
	return newBorrowedFunction(fnPtr, m.pinTarget()), nil
}

// FindTable finds an exported [*Table] by name or returns [ErrNotFound].
func (m *Module) FindTable(name string) (*Table, error) {
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return nil, err
	}
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()

	tPtr := C.wasmedgego_ModuleInstanceFindTable(ptr, cname, cnameLen)
	runtime.KeepAlive(name)
	if tPtr == nil {
		return nil, ErrNotFound
	}
	t := &Table{}
	t.h.initBorrowed(tPtr, m.pinTarget())
	return t, nil
}

// FindMemory finds an exported [*Memory] by name or returns [ErrNotFound].
func (m *Module) FindMemory(name string) (*Memory, error) {
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return nil, err
	}
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()

	memPtr := C.wasmedgego_ModuleInstanceFindMemory(ptr, cname, cnameLen)
	runtime.KeepAlive(name)
	if memPtr == nil {
		return nil, ErrNotFound
	}
	mem := &Memory{}
	mem.h.initBorrowed(memPtr, m.pinTarget())
	return mem, nil
}

// FindGlobal finds an exported [*Global] by name or returns [ErrNotFound].
func (m *Module) FindGlobal(name string) (*Global, error) {
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return nil, err
	}
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()

	gPtr := C.wasmedgego_ModuleInstanceFindGlobal(ptr, cname, cnameLen)
	runtime.KeepAlive(name)
	if gPtr == nil {
		return nil, ErrNotFound
	}
	g := &Global{}
	g.h.initBorrowed(gPtr, m.pinTarget())
	return g, nil
}

// FindTag finds an exported [*Tag] by name or returns [ErrNotFound].
func (m *Module) FindTag(name string) (*Tag, error) {
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return nil, err
	}
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()

	tagPtr := C.wasmedgego_ModuleInstanceFindTag(ptr, cname, cnameLen)
	runtime.KeepAlive(name)
	if tagPtr == nil {
		return nil, ErrNotFound
	}
	tag := &Tag{}
	tag.h.initBorrowed(tagPtr, m.pinTarget())
	return tag, nil
}

func collectStrings(n C.uint32_t, fill func(*C.WasmEdge_String, C.uint32_t) C.uint32_t) []string {
	if n == 0 {
		return nil
	}
	cstrs := make([]C.WasmEdge_String, int(n))
	actual := fill(unsafe.SliceData(cstrs), n)
	cstrs = cstrs[:int(min(n, actual))]
	out := make([]string, len(cstrs))
	for i, cs := range cstrs {
		out[i] = fromWasmEdgeString(cs)
	}
	return out
}

func (m *Module) FunctionNames() ([]string, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()
	n := C.WasmEdge_ModuleInstanceListFunctionLength(ptr)
	return collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
		return C.WasmEdge_ModuleInstanceListFunction(ptr, buf, l)
	}), nil
}

func (m *Module) TableNames() ([]string, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()
	n := C.WasmEdge_ModuleInstanceListTableLength(ptr)
	return collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
		return C.WasmEdge_ModuleInstanceListTable(ptr, buf, l)
	}), nil
}

func (m *Module) MemoryNames() ([]string, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()
	n := C.WasmEdge_ModuleInstanceListMemoryLength(ptr)
	return collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
		return C.WasmEdge_ModuleInstanceListMemory(ptr, buf, l)
	}), nil
}

func (m *Module) GlobalNames() ([]string, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()
	n := C.WasmEdge_ModuleInstanceListGlobalLength(ptr)
	return collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
		return C.WasmEdge_ModuleInstanceListGlobal(ptr, buf, l)
	}), nil
}

func (m *Module) TagNames() ([]string, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()
	n := C.WasmEdge_ModuleInstanceListTagLength(ptr)
	return collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
		return C.WasmEdge_ModuleInstanceListTag(ptr, buf, l)
	}), nil
}

// Function wraps WasmEdge_FunctionInstanceContext.
type Function struct {
	h      cHandle[*C.WasmEdge_FunctionInstanceContext]
	hostID uintptr
	// fromValue marks the target of a function reference value. The C API
	// cannot tell which module it belongs to, so its view only keeps the
	// module that the value came from alive.
	fromValue bool
}

type funcCleanupPayload struct {
	ptr    *C.WasmEdge_FunctionInstanceContext
	hostID uintptr
}

func cleanupFunctionPayload(p funcCleanupPayload) {
	if p.ptr != nil {
		C.WasmEdge_FunctionInstanceDelete(p.ptr)
	}
	if p.hostID != 0 {
		unregisterHostFunc(p.hostID)
	}
}

// NewFunction creates an owned host [*Function] with signature ft, Go callback
// fn, and statistics cost.
func NewFunction(ft *FunctionType, fn HostFunc, cost uint64) (*Function, error) {
	if ft == nil {
		return nil, fmt.Errorf("%w: nil FunctionType", ErrInvalidArgument)
	}
	if fn == nil {
		return nil, fmt.Errorf("%w: nil HostFunc", ErrInvalidArgument)
	}
	ftPtr, err := ft.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer ft.h.releaseRLock()
	results, err := ft.Results()
	if err != nil {
		return nil, err
	}

	id := registerHostFunc(fn, results)
	ptr := C.wasmedgego_FunctionInstanceCreateBinding(ftPtr, C.uintptr_t(id), C.uint64_t(cost))
	if ptr == nil {
		unregisterHostFunc(id)
		return nil, ErrAllocationFailed
	}
	f := &Function{hostID: id}
	f.h.ptr = ptr
	f.h.owned = true
	f.h.view = &nativeLifetime{}
	f.h.cleanup = runtime.AddCleanup(f, cleanupFunctionPayload, funcCleanupPayload{ptr: ptr, hostID: id})
	return f, nil
}

// Type returns the borrowed [*FunctionType] signature of f.
func (f *Function) Type() (*FunctionType, error) {
	ptr, err := f.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer f.h.releaseRLock()
	ftPtr := C.WasmEdge_FunctionInstanceGetFunctionType(ptr)
	if ftPtr == nil {
		return nil, ErrAllocationFailed
	}
	return newBorrowedFunctionType(ftPtr, f.h.pinTarget(f)), nil
}

func (f *Function) pinTarget() nativeViewOwner {
	return f.h.pinTarget(f)
}

func newBorrowedFunction(ptr *C.WasmEdge_FunctionInstanceContext, pin nativeViewOwner) *Function {
	f := &Function{}
	f.h.initBorrowed(ptr, pin)
	return f
}

// newValueFunction views the target of a function reference value that came
// from the module or callback that pin keeps alive.
func newValueFunction(ptr *C.WasmEdge_FunctionInstanceContext, pin nativeViewOwner) *Function {
	f := newBorrowedFunction(ptr, pin)
	f.fromValue = true
	return f
}

// Close releases the native WasmEdge_FunctionInstanceContext and the host
// callback slot if f still owns them.
func (f *Function) Close() error {
	if f == nil {
		return nil
	}
	return f.h.closeWith(func(ptr *C.WasmEdge_FunctionInstanceContext) {
		cleanupFunctionPayload(funcCleanupPayload{ptr: ptr, hostID: f.hostID})
		f.hostID = 0
	})
}

// Table wraps WasmEdge_TableInstanceContext.
//
// Native WasmEdge does not synchronize the elements of a table. When a table
// grows, its elements can move. The binding runs the Get, Set, Size, and Grow
// calls of a table one at a time. This includes the calls through all views
// of the table, such as those that [Module.FindTable] returns. It does not
// include guest code.
//
// While guest code that uses a table runs, the table must not change through
// [Table.Set] or [Table.Grow]. It also must not change through guest code of
// another call, such as table.set or table.grow.
//
// WasmEdge 0.18.1 ends the process when it cannot allocate the elements of a
// table. [NewTable], [NewTableWithInit], and [Table.Grow] therefore give a
// table at most 10,000,000 elements, as the WebAssembly JavaScript API does.
// Guest code that defines or grows a table has no such limit.
type Table struct {
	h     cHandle[*C.WasmEdge_TableInstanceContext]
	slots *functionSlots
}

// maxTableSize is the most elements that the binding gives a table.
const maxTableSize = 10_000_000

func errTableSize() error {
	return fmt.Errorf("%w: a table has at most %d elements", ErrInvalidArgument, maxTableSize)
}

func deleteTable(ptr *C.WasmEdge_TableInstanceContext) {
	C.WasmEdge_TableInstanceDelete(ptr)
}

// NewTable creates an owned [*Table] initialized with null references. For a
// non-nullable reference element type, it returns [ErrNonNullRequired]. Use
// [NewTableWithInit] for such a type.
func NewTable(tt *TableType) (*Table, error) {
	if tt == nil {
		return nil, fmt.Errorf("%w: nil TableType", ErrInvalidArgument)
	}
	ttPtr, err := tt.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer tt.h.releaseRLock()
	want := valTypeFromC(C.WasmEdge_TableTypeGetRefType(ttPtr))
	if !want.IsRefNull() {
		return nil, fmt.Errorf("%w: %s table needs an initial value", ErrNonNullRequired, want)
	}
	if limitsFromC(C.WasmEdge_TableTypeGetLimit(ttPtr)).Min > maxTableSize {
		return nil, errTableSize()
	}

	// Native code fills a table with nulls of its own type, and grows the
	// table with the same nulls. The type tests of guest code mishandle these
	// nulls.
	ptr := C.WasmEdge_TableInstanceCreateWithInit(ttPtr, bottomNull(want).toC())
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	return newOwnedTable(ptr, &functionSlots{}), nil
}

func newOwnedTable(ptr *C.WasmEdge_TableInstanceContext, slots *functionSlots) *Table {
	t := &Table{slots: slots}
	t.h.initOwned(t, ptr, func(ptr *C.WasmEdge_TableInstanceContext) {
		deleteTable(ptr)
		slots.clear()
	}, slots.clear)
	return t
}

// NewTableWithInit creates an owned [*Table] initialized with initVal for all
// elements. [Table.Grow] also fills the new elements with initVal. A non-null
// funcref initializer stays alive until the table closes. It also prevents
// ownership transfer.
//
// A non-null value for a table of a concrete type index must have exactly
// that type. The binding cannot check a Go function reference against a type
// index.
func NewTableWithInit(tt *TableType, initVal Value) (*Table, error) {
	if err := initVal.validate(); err != nil {
		return nil, err
	}
	if tt == nil {
		return nil, fmt.Errorf("%w: nil TableType", ErrInvalidArgument)
	}
	ttPtr, err := tt.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer tt.h.releaseRLock()

	if err := checkSlotValue(valTypeFromC(C.WasmEdge_TableTypeGetRefType(ttPtr)), initVal); err != nil {
		return nil, err
	}
	if limitsFromC(C.WasmEdge_TableTypeGetLimit(ttPtr)).Min > maxTableSize {
		return nil, errTableSize()
	}
	slots := &functionSlots{}
	ref, err := initVal.holdStoredFunction(slots)
	if err != nil {
		return nil, err
	}
	ptr := C.WasmEdge_TableInstanceCreateWithInit(ttPtr, initVal.toC())
	if ptr == nil {
		ref.drop()
		return nil, ErrAllocationFailed
	}
	slots.initializer = ref
	slots.size = uint64(C.WasmEdge_TableInstanceGetSize(ptr))
	return newOwnedTable(ptr, slots), nil
}

func (t *Table) Close() error {
	if t == nil {
		return nil
	}
	return t.h.closeWith(deleteTable)
}

func (t *Table) Type() (*TableType, error) {
	ptr, err := t.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer t.h.releaseRLock()
	ttPtr := C.WasmEdge_TableInstanceGetTableType(ptr)
	if ttPtr == nil {
		return nil, ErrAllocationFailed
	}
	pin := t.h.pinTarget(t)
	return newBorrowedTableType(ttPtr, pin), nil
}

func (t *Table) Get(offset uint64) (Value, error) {
	ptr, err := t.h.acquireRLock()
	if err != nil {
		return Value{}, err
	}
	defer t.h.releaseRLock()
	defer lockNative(unsafe.Pointer(ptr))()
	defer t.slots.lock()()
	var cval C.WasmEdge_Value
	res := C.WasmEdge_TableInstanceGetData(ptr, &cval, C.uint64_t(offset))
	if err := checkResult(res); err != nil {
		return Value{}, err
	}
	pin := t.h.pinTarget(t)
	return storedValue(cval, t.slots.owner(offset), pin), nil
}

func (t *Table) Set(offset uint64, val Value) error {
	if err := val.validate(); err != nil {
		return err
	}
	ptr, err := t.h.acquireRLock()
	if err != nil {
		return err
	}
	defer t.h.releaseRLock()
	tt := C.WasmEdge_TableInstanceGetTableType(ptr)
	if err := checkSlotValue(valTypeFromC(C.WasmEdge_TableTypeGetRefType(tt)), val); err != nil {
		return err
	}
	defer lockNative(unsafe.Pointer(ptr))()
	defer t.slots.lock()()
	ref, err := val.holdStoredFunction(t.slots)
	if err != nil {
		return err
	}
	if err := checkResult(C.WasmEdge_TableInstanceSetData(ptr, val.toC(), C.uint64_t(offset))); err != nil {
		ref.drop()
		return err
	}
	t.slots.set(offset, ref)
	return nil
}

func (t *Table) Size() (uint64, error) {
	ptr, err := t.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer t.h.releaseRLock()
	defer lockNative(unsafe.Pointer(ptr))()
	return uint64(C.WasmEdge_TableInstanceGetSize(ptr)), nil
}

func (t *Table) Grow(delta uint64) error {
	ptr, err := t.h.acquireRLock()
	if err != nil {
		return err
	}
	defer t.h.releaseRLock()
	defer lockNative(unsafe.Pointer(ptr))()
	defer t.slots.lock()()
	if size := uint64(C.WasmEdge_TableInstanceGetSize(ptr)); delta != 0 && (delta > maxTableSize || size > maxTableSize-delta) {
		return errTableSize()
	}
	if err := checkResult(C.WasmEdge_TableInstanceGrow(ptr, C.uint64_t(delta))); err != nil {
		return err
	}
	if t.slots != nil && t.slots.initializer.fn != nil {
		t.slots.size = uint64(C.WasmEdge_TableInstanceGetSize(ptr))
	}
	return nil
}

// Memory wraps WasmEdge_MemoryInstanceContext and implements [io.ReaderAt]
// and [io.WriterAt].
//
// Native WasmEdge does not synchronize the growth of a memory. The binding
// runs the Grow calls of a memory one at a time. This includes the calls
// through all views of the memory, such as those that [Module.FindMemory]
// returns. It does not include guest code. Grow must not run while guest code
// of the memory can run memory.grow.
type Memory struct {
	h cHandle[*C.WasmEdge_MemoryInstanceContext]
}

func deleteMemory(ptr *C.WasmEdge_MemoryInstanceContext) {
	C.WasmEdge_MemoryInstanceDelete(ptr)
}

// maxPages32 and maxPages64 are the page limits of 32-bit and 64-bit
// memories. WasmEdge 0.18.1 reserves 8 GiB of address space for a memory. If
// the memory grows beyond that, WasmEdge maps the new pages over whatever
// lies there, such as another memory.
const (
	maxPages32 = 65536
	maxPages64 = 131072
)

// NewMemory creates an owned [*Memory] instance. A 64-bit memory needs a
// maximum of at most 131072 pages (8 GiB). A 32-bit memory needs a minimum of
// at most 65536 pages (4 GiB). For other limits, NewMemory returns
// [ErrInvalidArgument], because WasmEdge 0.18.1 cannot grow a memory beyond
// 8 GiB safely.
func NewMemory(mt *MemoryType) (*Memory, error) {
	if mt == nil {
		return nil, fmt.Errorf("%w: nil MemoryType", ErrInvalidArgument)
	}
	mtPtr, err := mt.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer mt.h.releaseRLock()

	limits := limitsFromC(C.WasmEdge_MemoryTypeGetLimit(mtPtr))
	switch {
	case limits.Memory64 && (!limits.HasMax || limits.Max > maxPages64):
		return nil, fmt.Errorf("%w: a 64-bit memory needs a maximum of at most %d pages", ErrInvalidArgument, maxPages64)
	case !limits.Memory64 && limits.Min > maxPages32:
		return nil, fmt.Errorf("%w: a 32-bit memory has at most %d pages", ErrInvalidArgument, maxPages32)
	}
	ptr := C.WasmEdge_MemoryInstanceCreate(mtPtr)
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	// Native code leaves a memory empty if it cannot allocate it.
	if uint64(C.WasmEdge_MemoryInstanceGetPageSize(ptr)) != limits.Min {
		deleteMemory(ptr)
		return nil, ErrAllocationFailed
	}
	m := &Memory{}
	m.h.initOwned(m, ptr, deleteMemory, nil)
	return m, nil
}

func (m *Memory) Close() error {
	if m == nil {
		return nil
	}
	return m.h.closeWith(deleteMemory)
}

func (m *Memory) Type() (*MemoryType, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()
	mtPtr := C.WasmEdge_MemoryInstanceGetMemoryType(ptr)
	if mtPtr == nil {
		return nil, ErrAllocationFailed
	}
	pin := m.h.pinTarget(m)
	return newBorrowedMemoryType(mtPtr, pin), nil
}

// Pages returns the current memory size in 64 KiB WebAssembly pages.
func (m *Memory) Pages() (uint64, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer m.h.releaseRLock()
	return uint64(C.WasmEdge_MemoryInstanceGetPageSize(ptr)), nil
}

// ByteSize returns the current memory size in bytes.
func (m *Memory) ByteSize() (uint64, error) {
	pages, err := m.Pages()
	if err != nil {
		return 0, err
	}
	return pages * PageSize, nil
}

// Grow expands linear memory by delta pages (64 KiB per page).
func (m *Memory) Grow(deltaPages uint64) error {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return err
	}
	defer m.h.releaseRLock()
	defer lockNative(unsafe.Pointer(ptr))()
	return checkResult(C.WasmEdge_MemoryInstanceGrowPage(ptr, C.uint64_t(deltaPages)))
}

// nativeLocks serialize the calls of a table or memory across the views of
// it. Native code does not synchronize these calls. A native object takes the
// lock that its address selects. For this reason, unrelated objects can share
// a lock, but no lock needs the same lifetime as its object.
var nativeLocks [64]sync.Mutex

// lockNative locks the native object at ptr until the caller calls the
// returned function. The caller holds no other native lock.
func lockNative(ptr unsafe.Pointer) func() {
	addr := uintptr(ptr)
	l := &nativeLocks[(addr>>4^addr>>10)%uintptr(len(nativeLocks))]
	l.Lock()
	return l.Unlock
}

// Get copies length bytes from offset into a new Go byte slice.
func (m *Memory) Get(offset, length uint64) ([]byte, error) {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()

	size := uint64(C.WasmEdge_MemoryInstanceGetPageSize(ptr)) * PageSize
	if offset > size || length > size-offset {
		return nil, memoryBoundsError()
	}
	if length > uint64(math.MaxInt) {
		return nil, fmt.Errorf("%w: requested slice length overflows int", ErrInvalidArgument)
	}
	if length == 0 {
		return []byte{}, nil
	}
	buf := make([]byte, int(length))
	cptr := (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(buf)))
	res := C.WasmEdge_MemoryInstanceGetData(ptr, cptr, C.uint64_t(offset), C.uint64_t(length))
	runtime.KeepAlive(buf)
	if err := checkResult(res); err != nil {
		return nil, err
	}
	return buf, nil
}

// Set copies data into linear memory at offset.
func (m *Memory) Set(offset uint64, data []byte) error {
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return err
	}
	defer m.h.releaseRLock()

	if len(data) == 0 {
		if offset > uint64(C.WasmEdge_MemoryInstanceGetPageSize(ptr))*PageSize {
			return memoryBoundsError()
		}
		return nil
	}
	cptr := (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(data)))
	res := C.WasmEdge_MemoryInstanceSetData(ptr, cptr, C.uint64_t(offset), C.uint64_t(len(data)))
	runtime.KeepAlive(data)
	return checkResult(res)
}

func memoryBoundsError() error {
	return codeError(ErrMemoryOutOfBounds)
}

// ReadAt implements [io.ReaderAt] over WebAssembly linear memory.
func (m *Memory) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrInvalidArgument, off)
	}
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer m.h.releaseRLock()

	memBytes := uint64(C.WasmEdge_MemoryInstanceGetPageSize(ptr)) * PageSize
	uoff := uint64(off)
	if uoff >= memBytes {
		if len(p) == 0 && uoff == memBytes {
			return 0, nil
		}
		return 0, io.EOF
	}
	avail := memBytes - uoff
	toRead := uint64(len(p))
	eof := false
	if toRead > avail {
		toRead = avail
		eof = true
	}
	if toRead > 0 {
		cptr := (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(p)))
		res := C.WasmEdge_MemoryInstanceGetData(ptr, cptr, C.uint64_t(uoff), C.uint64_t(toRead))
		runtime.KeepAlive(p)
		if err := checkResult(res); err != nil {
			return 0, err
		}
	}
	if eof {
		return int(toRead), io.EOF
	}
	return int(toRead), nil
}

// WriteAt implements [io.WriterAt] over WebAssembly linear memory.
func (m *Memory) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", ErrInvalidArgument, off)
	}
	if err := m.Set(uint64(off), p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// UnsafeSlice returns a zero-copy byte slice that points directly into the
// native linear memory at [offset, offset+length).
//
// WARNING: The slice does not keep m alive. Keep m reachable while the slice
// is in use. For example, call [runtime.KeepAlive] with m after the last use
// of the slice. When m and the module or VM that it pins are unreachable, the
// garbage collector can free the memory.
//
// A later growth of the memory, through [Memory.Grow] or WebAssembly
// `memory.grow`, can also reallocate or free the memory of the slice. This is
// also true when the module or VM that owns the memory closes. After such an
// event, the returned slice is not valid.
//
// Prefer [Memory.Get], [Memory.Set], [Memory.ReadVal], or [Memory.WriteVal],
// unless you need zero-copy access in a bounded synchronous scope.
func (m *Memory) UnsafeSlice(offset, length uint64) ([]byte, error) {
	if length > uint64(math.MaxInt) {
		return nil, fmt.Errorf("%w: length overflows int", ErrInvalidArgument)
	}
	ptr, err := m.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer m.h.releaseRLock()

	raw := C.WasmEdge_MemoryInstanceGetPointer(ptr, C.uint64_t(offset), C.uint64_t(length))
	if raw == nil {
		return nil, memoryBoundsError()
	}
	if length == 0 {
		return []byte{}, nil
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(raw)), int(length)), nil
}

// Global wraps WasmEdge_GlobalInstanceContext.
//
// Native WasmEdge does not synchronize the value of a global. While guest
// code that uses a mutable global runs, the global must not change through
// [Global.Set]. It also must not change through global.set in guest code of
// another call.
type Global struct {
	h     cHandle[*C.WasmEdge_GlobalInstanceContext]
	slots *functionSlots
}

func deleteGlobal(ptr *C.WasmEdge_GlobalInstanceContext) {
	C.WasmEdge_GlobalInstanceDelete(ptr)
}

// NewGlobal creates an owned [*Global] initialized with val.
func NewGlobal(gt *GlobalType, val Value) (*Global, error) {
	if err := val.validate(); err != nil {
		return nil, err
	}
	if gt == nil {
		return nil, fmt.Errorf("%w: nil GlobalType", ErrInvalidArgument)
	}
	gtPtr, err := gt.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer gt.h.releaseRLock()
	if err := checkSlotValue(valTypeFromC(C.WasmEdge_GlobalTypeGetValType(gtPtr)), val); err != nil {
		return nil, err
	}

	slots := &functionSlots{}
	ref, err := val.holdStoredFunction(slots)
	if err != nil {
		return nil, err
	}
	ptr := C.WasmEdge_GlobalInstanceCreate(gtPtr, val.toC())
	if ptr == nil {
		ref.drop()
		return nil, ErrAllocationFailed
	}
	g := &Global{slots: slots}
	slots.set(0, ref)
	g.h.initOwned(g, ptr, func(ptr *C.WasmEdge_GlobalInstanceContext) {
		deleteGlobal(ptr)
		slots.clear()
	}, slots.clear)
	return g, nil
}

func (g *Global) Close() error {
	if g == nil {
		return nil
	}
	return g.h.closeWith(deleteGlobal)
}

func (g *Global) Type() (*GlobalType, error) {
	ptr, err := g.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer g.h.releaseRLock()
	gtPtr := C.WasmEdge_GlobalInstanceGetGlobalType(ptr)
	if gtPtr == nil {
		return nil, ErrAllocationFailed
	}
	pin := g.h.pinTarget(g)
	return newBorrowedGlobalType(gtPtr, pin), nil
}

func (g *Global) Get() (Value, error) {
	ptr, err := g.h.acquireRLock()
	if err != nil {
		return Value{}, err
	}
	defer g.h.releaseRLock()
	defer g.slots.lock()()
	pin := g.h.pinTarget(g)
	return storedValue(C.WasmEdge_GlobalInstanceGetValue(ptr), g.slots.owner(0), pin), nil
}

func (g *Global) Set(val Value) error {
	if err := val.validate(); err != nil {
		return err
	}
	ptr, err := g.h.acquireRLock()
	if err != nil {
		return err
	}
	defer g.h.releaseRLock()
	gt := C.WasmEdge_GlobalInstanceGetGlobalType(ptr)
	if err := checkSlotValue(valTypeFromC(C.WasmEdge_GlobalTypeGetValType(gt)), val); err != nil {
		return err
	}
	defer g.slots.lock()()
	ref, err := val.holdStoredFunction(g.slots)
	if err != nil {
		return err
	}
	if err := checkResult(C.WasmEdge_GlobalInstanceSetValue(ptr, val.toC())); err != nil {
		ref.drop()
		return err
	}
	g.slots.set(0, ref)
	return nil
}

// Tag wraps a borrowed WasmEdge_TagInstanceContext.
type Tag struct {
	h cHandle[*C.WasmEdge_TagInstanceContext]
}

func (t *Tag) Type() (*TagType, error) {
	ptr, err := t.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer t.h.releaseRLock()
	ttPtr := C.WasmEdge_TagInstanceGetTagType(ptr)
	if ttPtr == nil {
		return nil, ErrAllocationFailed
	}
	pin := t.h.pinTarget(t)
	return newBorrowedTagType(ttPtr, pin), nil
}
