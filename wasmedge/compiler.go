package wasmedge

// #include "shims.h"
import "C"
import (
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Compiler wraps WasmEdge_CompilerContext for ahead-of-time (AOT) compilation.
// It is safe for concurrent use. Its compilations run one at a time.
//
// A SIGSEGV or SIGBUS anywhere in the process during a compilation makes the
// linker lose its output. Then the linker ends the process. For example, a
// trap of compiled guest code on another goroutine can cause such a signal. A
// nil dereference that Go recovers can also cause it.
//
// During the first compilation of the process, LLVM replaces the handlers of
// most signals while it links. This is also true if the first compilation
// runs through [RunCompilerCLI] or [RunUnifiedCLI]. Then the binding restores
// the handlers that the signals had when the compilation started.
//
// Install signal handlers before the first compilation starts or after it
// ends. This also applies to the handlers of [os/signal.Notify]. A handler
// that you install while the compilation runs is lost.
type Compiler struct {
	h cHandle[*C.WasmEdge_CompilerContext]
	// The native compiler validates with its own per-call state.
	mu sync.Mutex
}

// compileGate blocks compilations while EnableFaultRouting starts. It also
// blocks the compilations of the CLI drivers. The reason is that LLVM
// installs handlers of the fault signals while it compiles and links.
var compileGate sync.RWMutex

// faultRoutingOn reports whether the fault router handles the fault signals.
// WasmEdge then never removes its handlers, which the router sends faults to.
var faultRoutingOn atomic.Bool

// faultRoutingStarts makes new guest calls wait while EnableFaultRouting
// starts. The call that EnableFaultRouting parks does not wait. The reason is
// that a guest call that ends meanwhile can remove WasmEdge's handlers and
// the router. guestCallsMu guards faultRoutingStarts.
var faultRoutingStarts bool

func deleteCompiler(ptr *C.WasmEdge_CompilerContext) {
	C.WasmEdge_CompilerDelete(ptr)
}

// NewCompiler creates an owned [*Compiler]. Pass nil for the default
// configuration.
//
// Code that the Compiler compiles with instruction counting or cost measuring
// updates the statistics of the executor that runs it. That executor then
// needs the same setting in its configuration. On an executor without this
// setting, every call of the code fails. In WasmEdge 0.18.1, such a call fails
// with an out-of-bounds memory access.
func NewCompiler(cfg *Config) (*Compiler, error) {
	if cfg == nil {
		var err error
		cfg, err = NewConfig()
		if err != nil {
			return nil, err
		}
		defer cfg.Close()
	}
	cfgPtr, err := cfg.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer cfg.h.releaseRLock()
	cfg.mu.RLock()
	ptr := C.WasmEdge_CompilerCreate(cfgPtr)
	cfg.mu.RUnlock()
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	c := &Compiler{}
	c.h.initOwned(c, ptr, deleteCompiler, nil)
	return c, nil
}

// Close releases the native WasmEdge_CompilerContext.
func (c *Compiler) Close() error {
	if c == nil {
		return nil
	}
	return c.h.closeWith(deleteCompiler)
}

// CompileFile compiles a WebAssembly file at inPath and writes the AOT
// artifact to outPath.
func (c *Compiler) CompileFile(inPath, outPath string) error {
	cin, err := newCheckedCString(inPath, "inPath")
	if err != nil {
		return err
	}
	defer C.free(unsafe.Pointer(cin))

	cout, err := newCheckedCString(outPath, "outPath")
	if err != nil {
		return err
	}
	defer C.free(unsafe.Pointer(cout))

	compileGate.RLock()
	defer compileGate.RUnlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return err
	}
	defer c.h.releaseRLock()

	defer beginCompile()()
	return checkResult(C.WasmEdge_CompilerCompile(ptr, cin, cout))
}

// CompileBytes compiles WebAssembly binary bytes and writes the AOT artifact
// to outPath.
func (c *Compiler) CompileBytes(wasm []byte, outPath string) error {
	cbuf, clen, err := goBytesPtrAndLen(wasm)
	if err != nil {
		return err
	}
	cout, err := newCheckedCString(outPath, "outPath")
	if err != nil {
		return err
	}
	defer C.free(unsafe.Pointer(cout))

	compileGate.RLock()
	defer compileGate.RUnlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return err
	}
	defer c.h.releaseRLock()

	defer beginCompile()()
	res := C.wasmedgego_CompilerCompileFromBytes(ptr, cbuf, clen, cout)
	runtime.KeepAlive(wasm)
	return checkResult(res)
}

// compilations counts the native calls that compile. LLVM installs handlers
// of most signals while it compiles, and leaves them installed. Once no call
// compiles, the binding restores the handlers that these calls replaced.
var compilations int // guarded by guestCallsMu, together with guestCalls

// faultRestorePending reports that the last compilation ended while guest
// code ran and left LLVM's handlers of the fault signals installed. Once no
// guest code runs, endGuestCall replaces these handlers. guestCallsMu guards
// faultRestorePending.
var faultRestorePending bool

// beginCompile marks a native call that can compile, until the caller calls
// the returned function.
func beginCompile() func() {
	guestCallsMu.Lock()
	defer guestCallsMu.Unlock()
	if compilations++; compilations == 1 {
		// Guest code that runs can leave SIG_DFL installed. The default
		// action belongs to the program only when no guest call runs and
		// nothing compiles. Once routing is on, the router sends the faults
		// of Go code to the base handlers. A handler that the program
		// installs once routing is on passes faults to the router, so it
		// must not become a base handler.
		if guestCalls == 0 {
			C.wasmedgego_AdoptFaultHandlers(false)
		} else if !faultRoutingOn.Load() {
			C.wasmedgego_AdoptFaultHandlers(true)
		}
		C.wasmedgego_SaveCompileHandlers()
	}
	return endCompile
}

func endCompile() {
	guestCallsMu.Lock()
	defer guestCallsMu.Unlock()
	if compilations--; compilations != 0 {
		return
	}
	// Unless the router handles the fault signals, WasmEdge's handlers of
	// these signals belong to the guest code that runs. WasmEdge removes
	// these handlers itself.
	faults := guestCalls == 0 || faultRoutingOn.Load()
	C.wasmedgego_RestoreCompileHandlers(C.bool(faults))
	// A signal during the compilation runs the one-shot handler of LLVM,
	// which restores what it saved. This can be the default action that a
	// compiled call left as it ended. When no guest code runs, that default
	// action has no owner.
	if guestCalls == 0 {
		C.wasmedgego_RestoreFaultHandlers()
	}
	faultRestorePending = !faults
}
