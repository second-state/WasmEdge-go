package wasmedge

// #include "shims.h"
import "C"
import (
	"fmt"
	"os"
	"runtime"
	"sync"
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
	// native reports that the output format is CompilerOutputNative.
	native bool
	// The native compiler validates with its own per-call state.
	mu sync.Mutex
}

func deleteCompiler(ptr *C.WasmEdge_CompilerContext) {
	C.WasmEdge_CompilerDelete(ptr)
}

// NewCompiler creates an owned [*Compiler]. Pass nil for the default
// configuration.
//
// Code that the Compiler compiles with instruction counting or cost measuring
// updates the statistics of the executor that runs it. An executor without
// statistics also runs the code, but records nothing and has no cost limit.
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
	native := CompilerOutputFormat(C.WasmEdge_ConfigureCompilerGetOutputFormat(cfgPtr)) == CompilerOutputNative
	cfg.mu.RUnlock()
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	c := &Compiler{native: native}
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
// artifact to outPath. If it cannot write outPath, it returns
// [ErrIllegalPath].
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

	c.mu.Lock()
	defer c.mu.Unlock()
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return err
	}
	defer c.h.releaseRLock()

	defer beginCompile()()
	return c.compileTo(outPath, func() C.WasmEdge_Result {
		return C.WasmEdge_CompilerCompile(ptr, cin, cout)
	})
}

// CompileBytes compiles WebAssembly binary bytes and writes the AOT artifact
// to outPath. If it cannot write outPath, it returns [ErrIllegalPath].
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

	c.mu.Lock()
	defer c.mu.Unlock()
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return err
	}
	defer c.h.releaseRLock()

	defer beginCompile()()
	return c.compileTo(outPath, func() C.WasmEdge_Result {
		res := C.wasmedgego_CompilerCompileFromBytes(ptr, cbuf, clen, cout)
		runtime.KeepAlive(wasm)
		return res
	})
}

// compileTo calls compile, which writes outPath. For CompilerOutputNative,
// WasmEdge 0.19.0 writes only a log message if the linker fails. On macOS,
// the linker ends the process if outPath is a directory. For this reason,
// compileTo checks outPath before and after the call.
func (c *Compiler) compileTo(outPath string, compile func() C.WasmEdge_Result) error {
	if !c.native {
		return checkResult(compile())
	}
	older, err := os.Stat(outPath)
	if err == nil && older.IsDir() {
		return fmt.Errorf("%w: %s is a directory", ErrIllegalPath, outPath)
	}
	replaces := err == nil && older.Mode().IsRegular()
	if replaces && runtime.GOOS != "windows" {
		// The linker writes a new file in place of the older one. The new file
		// cannot get the inode number of the older one while that file is
		// open. On Windows, an open file prevents its replacement, and a new
		// file has another ID.
		if f, err := os.Open(outPath); err == nil {
			defer f.Close()
		}
	}
	if err := checkResult(compile()); err != nil {
		return err
	}
	written, err := os.Stat(outPath)
	if err != nil {
		return fmt.Errorf("%w: the linker wrote no library: %w", ErrIllegalPath, err)
	}
	if replaces && os.SameFile(older, written) && older.Size() == written.Size() && older.ModTime().Equal(written.ModTime()) {
		return fmt.Errorf("%w: the linker did not replace %s", ErrIllegalPath, outPath)
	}
	return nil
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
		// nothing compiles.
		C.wasmedgego_AdoptFaultHandlers(C.bool(guestCalls != 0))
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
	// WasmEdge's handlers of the fault signals belong to the guest code that
	// runs. WasmEdge removes these handlers itself.
	faults := guestCalls == 0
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
