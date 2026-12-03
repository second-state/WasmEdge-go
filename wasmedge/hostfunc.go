package wasmedge

// #include "shims.h"
import "C"
import (
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"sync"
	"unsafe"
)

// HostFunc is the Go callback signature for host functions that WebAssembly
// code can call.
//
// Return [ErrTerminate] to terminate execution cleanly, without a trap. Any
// other non-nil error aborts WebAssembly execution. The binding keeps the
// error, so the Go caller of [VM.Execute] or [Executor.Invoke] can inspect it
// with [errors.Is] and [errors.As].
//
// A HostFunc must return. If it calls [runtime.Goexit], directly or through
// [testing.T.FailNow] or t.Fatal, the process ends.
//
// On success, it must return one value for each result of its function type.
// If not, the call fails with [ErrFuncSigMismatch]. A non-null funcref result
// must be a reference that the HostFunc received in args. This is also true
// for a result that refers to another guest object, such as a GC struct or
// array.
type HostFunc func(frame *CallFrame, args []Value) ([]Value, error)

// HostPanicError wraps an unhandled panic that the binding recovers inside a
// [HostFunc], so Go panics never unwind across C/C++ stack frames.
type HostPanicError struct {
	Value any
	Stack []byte
}

func (e *HostPanicError) Error() string {
	return fmt.Sprintf("wasmedge: panic in host function: %v", e.Value)
}

// CallFrame provides access to the active [Executor], the [Module] of the
// caller, and its linear [Memory] instances during a [HostFunc] call.
//
// A CallFrame is valid ONLY during the [HostFunc] call. This is also true for
// any borrowed handle that the callback gets through the CallFrame. When the
// callback returns, the binding invalidates the CallFrame and these handles
// automatically.
type CallFrame struct {
	h cHandle[*C.WasmEdge_CallingFrameContext]
	// statsCode reports whether the callback can run for code that a VM
	// compiled to update statistics. In that case, the frame can lead to the
	// functions of that code.
	statsCode bool
}

func newActiveCallFrame(ptr *C.WasmEdge_CallingFrameContext) *CallFrame {
	cf := &CallFrame{}
	cf.h.initBorrowed(ptr, nativeViewOwner{})
	cf.h.view = &nativeLifetime{}
	return cf
}

func (cf *CallFrame) invalidate() {
	cf.h.view.invalidate()
}

// Executor returns the borrowed [*Executor] that drives the current execution.
// Through the executor of a VM in [RunModeLazyJIT], operations that run guest
// code return [ErrWrongVMWorkflow]. See [RunMode].
func (cf *CallFrame) Executor() (*Executor, error) {
	ptr, err := cf.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer cf.h.releaseRLock()
	execPtr := C.WasmEdge_CallingFrameGetExecutor(ptr)
	if execPtr == nil {
		return nil, ErrNotFound
	}
	ex := &Executor{}
	ex.h.initBorrowed(execPtr, cf.h.pinTarget(cf))
	return ex, nil
}

// Module returns the borrowed [*Module] on top of the call stack, or
// [ErrNotFound] if the current call runs outside a module context.
func (cf *CallFrame) Module() (*Module, error) {
	ptr, err := cf.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer cf.h.releaseRLock()
	modPtr := C.WasmEdge_CallingFrameGetModuleInstance(ptr)
	if modPtr == nil {
		return nil, ErrNotFound
	}
	return newBorrowedModule(modPtr, cf.h.pinTarget(cf)), nil
}

// Memory returns the borrowed [*Memory] at index idx in the module of the
// caller, or [ErrNotFound] if no memory exists at that index.
func (cf *CallFrame) Memory(idx uint32) (*Memory, error) {
	ptr, err := cf.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer cf.h.releaseRLock()
	memPtr := C.WasmEdge_CallingFrameGetMemoryInstance(ptr, C.uint32_t(idx))
	if memPtr == nil {
		return nil, ErrNotFound
	}
	mem := &Memory{}
	mem.h.initBorrowed(memPtr, cf.h.pinTarget(cf))
	return mem, nil
}

// These variables hold the registry of the Go HostFuncs that a
// WasmEdge_FunctionInstanceContext refers to.
var (
	hostFuncMu   sync.RWMutex
	hostFuncNext uintptr = 1
	hostFuncMap          = make(map[uintptr]hostFunc)
)

// hostFunc keeps the declared result types. Native code stores each result
// payload as its declared type. It ignores the type of the Go value.
type hostFunc struct {
	fn      HostFunc
	results []ValType
}

func registerHostFunc(fn HostFunc, results []ValType) uintptr {
	hostFuncMu.Lock()
	id := hostFuncNext
	hostFuncNext++
	hostFuncMap[id] = hostFunc{fn: fn, results: results}
	hostFuncMu.Unlock()
	return id
}

func unregisterHostFunc(id uintptr) {
	if id == 0 {
		return
	}
	hostFuncMu.Lock()
	delete(hostFuncMap, id)
	hostFuncMu.Unlock()
}

func lookupHostFunc(id uintptr) (hostFunc, bool) {
	hostFuncMu.RLock()
	fn, ok := hostFuncMap[id]
	hostFuncMu.RUnlock()
	return fn, ok
}

//export goHostFuncInvoke
func goHostFuncInvoke(id C.uintptr_t, framePtr *C.WasmEdge_CallingFrameContext, params *C.WasmEdge_Value, paramLen C.uint32_t, returns *C.WasmEdge_Value, returnLen C.uint32_t) C.uint32_t {
	host, ok := lookupHostFunc(uintptr(id))
	if !ok || host.fn == nil || len(host.results) != int(returnLen) {
		res := C.WasmEdge_ResultGen(C.WasmEdge_ErrCategory_WASM, C.uint32_t(ErrHostFuncError))
		return res.Code
	}

	cf := newActiveCallFrame(framePtr)
	defer cf.invalidate()
	if statsCompilingVMs.Load() != 0 {
		cf.statsCode = runsStatisticsCode()
	}
	var goArgs []Value
	if paramLen > 0 && params != nil {
		goArgs = invocationValues(unsafe.Slice(params, int(paramLen)), nil, cf.h.pinTarget(cf))
	}
	// Keep the original list for validation even if the callback edits args.
	var incomingRefs []Value
	var incomingObjects []Value
	for _, arg := range goArgs {
		if arg.functionPointer() != nil {
			incomingRefs = append(incomingRefs, arg)
		}
		if arg.guestObject() {
			incomingObjects = append(incomingObjects, arg)
		}
	}

	var (
		goRets   []Value
		callErr  error
		returned bool
	)
	defer failOnGoexit("a host function", &returned)
	func() {
		defer func() {
			if r := recover(); r != nil {
				callErr = &HostPanicError{
					Value: r,
					Stack: debug.Stack(),
				}
			}
		}()
		goRets, callErr = host.fn(cf, goArgs)
	}()

	executor := C.WasmEdge_CallingFrameGetExecutor(framePtr)
	if callErr != nil {
		// The conversion of the error runs the error's own Is, As, and
		// Unwrap methods. The guard also covers these methods.
		code := hostErrorToResult(callErr, executor).Code
		returned = true
		return code
	}
	returned = true

	if len(goRets) != int(returnLen) {
		err := fmt.Errorf("%w: host function returned %d values, want %d", ErrFuncSigMismatch, len(goRets), int(returnLen))
		return hostErrorToResult(err, executor).Code
	}
	if returnLen > 0 && returns != nil {
		cRets := make([]C.WasmEdge_Value, len(goRets))
		for i, gv := range goRets {
			if err := gv.validate(); err != nil {
				return hostErrorToResult(fmt.Errorf("host result %d: %w", i, err), executor).Code
			}
			if err := checkSlotValue(host.results[i], gv); err != nil {
				return hostErrorToResult(fmt.Errorf("host result %d: %w", i, err), executor).Code
			}
			cRets[i] = gv.raw
			if ptr := gv.functionPointer(); ptr != nil {
				j := slices.IndexFunc(incomingRefs, func(arg Value) bool { return arg.functionPointer() == ptr })
				if j < 0 {
					err := fmt.Errorf("%w: host result %d must reuse an incoming function reference", ErrInvalidArgument, i)
					return hostErrorToResult(err, executor).Code
				}
				// Return the payload that the guest passed, which has the
				// type of the function. Do not use the abstract type that
				// FuncRefVal gives a reference that it makes again.
				cRets[i].Value = incomingRefs[j].raw.Value
			}
			if !gv.guestObject() {
				continue
			}
			// If the call did not receive the object, its owner can be gone.
			j := slices.IndexFunc(incomingObjects, gv.sameObject)
			if j < 0 {
				err := fmt.Errorf("%w: host result %d must reuse an incoming guest object reference", ErrInvalidArgument, i)
				return hostErrorToResult(err, executor).Code
			}
			// Return the payload that the guest passed. The guest can cast
			// the object to the type of that payload. Do not use an abstract
			// type that the object got from a call that it passed through.
			cRets[i].Value = incomingObjects[j].raw.Value
		}
		copy(unsafe.Slice(returns, int(returnLen)), cRets)
	}

	return 0
}

// failOnGoexit ends the process if the callback that it guards did not
// return, because the callback called runtime.Goexit. Nothing can stop
// Goexit. If the process continues, Goexit unwinds through the native frames
// of WasmEdge. These frames then keep their locks, and the binding does not
// restore its callback state and its count of guest calls. A panic also
// unwinds these frames, but the binding can recover a panic.
func failOnGoexit(kind string, returned *bool) {
	if !*returned {
		fmt.Fprintf(os.Stderr, "wasmedge: %s called runtime.Goexit, such as through testing.T.FailNow, so it cannot return to WasmEdge\n\n%s", kind, debug.Stack())
		os.Exit(2)
	}
}

// moduleHostState is the host state of a module instance. Its registry ties
// the lifetimes of the HostFuncs and the optional user hostData directly to
// the destruction of the native WasmEdge_ModuleInstanceContext.
type moduleHostState struct {
	mu          sync.Mutex
	hasUserData bool
	userData    any
	hostFuncIDs []uintptr
}

var (
	modStateMu   sync.RWMutex
	modStateNext uintptr = 1
	modStateMap          = make(map[uintptr]*moduleHostState)
)

func allocModuleHostState(userData any, hasUserData bool) uintptr {
	st := &moduleHostState{
		hasUserData: hasUserData,
		userData:    userData,
	}
	modStateMu.Lock()
	id := modStateNext
	modStateNext++
	modStateMap[id] = st
	modStateMu.Unlock()
	return id
}

func getModuleHostState(id uintptr) (*moduleHostState, bool) {
	if id == 0 {
		return nil, false
	}
	modStateMu.RLock()
	st, ok := modStateMap[id]
	modStateMu.RUnlock()
	return st, ok
}

//export goModuleHostDataFinalizer
func goModuleHostDataFinalizer(id C.uintptr_t) {
	uid := uintptr(id)
	if uid == 0 {
		return
	}
	modStateMu.Lock()
	st, ok := modStateMap[uid]
	if ok {
		delete(modStateMap, uid)
	}
	modStateMu.Unlock()

	if !ok || st == nil {
		return
	}
	st.mu.Lock()
	ids := st.hostFuncIDs
	st.hostFuncIDs = nil
	st.userData = nil
	st.hasUserData = false
	st.mu.Unlock()

	for _, fnID := range ids {
		unregisterHostFunc(fnID)
	}
}
