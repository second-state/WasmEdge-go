//go:build !windows

package wasmedge

// #include "shims.h"
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
)

var faultRouting struct {
	mu      sync.Mutex
	enabled bool
}

// EnableFaultRouting lets Go keep the faults of Go code while compiled guest
// code runs in [RunModeJIT], [RunModeLazyJIT], or [RunModeAOT]. A nil
// dereference in Go code then panics as usual. This is also true in a host
// function. A fault of compiled code still becomes a trap. Routing also avoids
// a race in WasmEdge 0.18.1. This race can restore the default action of
// SIGSEGV, SIGBUS, and SIGFPE while compiled code runs. See [RunMode].
//
// You cannot disable routing after you enable it. Routing keeps one compiled
// call parked in a host function for the life of the process. The call runs on
// an OS thread of its own. Thus, WasmEdge installs its handlers only once. A
// router on top of these handlers sends each fault to Go or to WasmEdge. The
// router chooses by the address of the code that caused the fault.
//
// EnableFaultRouting compiles a small module. This takes a few milliseconds.
// Like [NewVM], EnableFaultRouting also creates the modules and components of
// the loaded plugins. For the models that wasi_nn preloads, this can take
// some time. Then EnableFaultRouting deletes these modules. WasmEdge 0.18.1
// cannot delete the components, such as those of wasi_http and wasi_poll, so
// the components stay.
//
// With routing, a fault in native code outside a guest call reaches
// WasmEdge's handler instead of Go's handler. Thus the fault ends the process
// without a Go traceback. Some threads have no alternate signal stack, for
// example a thread that native code started. On such a thread, WasmEdge's
// handler faults again and again until the stack of the thread overflows.
// The process can then end with another signal, for example SIGILL on macOS
// on arm64.
//
// Only the code of the main executable counts as Go code. Thus a fault in the
// Go code of a plugin from -buildmode=plugin also reaches WasmEdge's handler.
// This is also true for the Go code of a library from -linkshared. A nil
// dereference in such code does not panic. Outside a host function, it ends
// the process. In a host function, WasmEdge's handler unwinds the stack
// through the Go frames of the host function.
//
// For a fault of Go code, the router runs the program's handler in the same
// way as the kernel does. This is also true for a handler with SA_NODEFER or
// SA_RESETHAND. But macOS does not report SA_RESETHAND. Thus, on macOS, a
// handler with SA_RESETHAND that returns runs again each time the fault
// occurs again.
//
// A process can send a signal, for example with kill or raise. Such a signal
// goes to the handler of the program, whatever code it interrupts. This is
// not true in the cases where the router cannot tell the signal from a fault:
//   - on macOS on x86-64
//   - on macOS on arm64, for a SIGSEGV or SIGBUS on a thread whose last
//     exception was a fault instead of a system call
//
// In these cases, such a signal reaches WasmEdge's handler if it interrupts
// code other than Go code. If the program ignores such a signal, the signal
// can end the process.
//
// Call EnableFaultRouting at the start of the program, before any goroutine
// runs guest code or compiles. It returns [ErrWrongVMWorkflow] while one of
// these is in progress:
//   - a call that can run guest code
//   - a compilation
//   - a CLI driver
//
// Calls that start while EnableFaultRouting runs wait for it. A fault on
// another goroutine while routing starts still ends the process. If routing
// fails to start, Go keeps its handlers, and a later call can try again.
// After EnableFaultRouting succeeds, later calls return nil.
//
// EnableFaultRouting returns an error that matches [errors.ErrUnsupported]
// where routing is unsupported. Routing needs Linux or macOS on arm64 or
// x86-64. It also needs a WasmEdge built with LLVM, which compiled code
// needs.
func EnableFaultRouting() error {
	faultRouting.mu.Lock()
	defer faultRouting.mu.Unlock()
	if faultRouting.enabled {
		return nil
	}
	if !bool(C.wasmedgego_PrepareFaultRouting()) {
		return fmt.Errorf("%w: fault routing on this platform", errors.ErrUnsupported)
	}
	// WasmEdge without LLVM runs no compiled code. It interprets the module
	// of the parked call and installs no handlers.
	if !hasCompiler() {
		return fmt.Errorf("%w: fault routing without the LLVM compiler of WasmEdge", errors.ErrUnsupported)
	}
	// LLVM installs handlers of the fault signals while it compiles. The
	// router must not treat these handlers as those of WasmEdge. The
	// compilations and the CLI drivers hold the gate. If they follow each
	// other without a break, they can hold the gate all the time. Thus,
	// routing does not wait for them either.
	errBusy := fmt.Errorf("%w: enable fault routing before any guest code runs or anything compiles", ErrWrongVMWorkflow)
	if !compileGate.TryLock() {
		return errBusy
	}
	defer compileGate.Unlock()
	guestCallsMu.Lock()
	busy := guestCalls != 0
	faultRoutingStarts = !busy
	guestCallsMu.Unlock()
	if busy {
		return errBusy
	}
	defer func() {
		guestCallsMu.Lock()
		faultRoutingStarts = false
		guestCallsOpen.Broadcast()
		guestCallsMu.Unlock()
	}()
	parked, unpark := make(chan error, 1), make(chan struct{})
	go parkFaultRouter(parked, unpark)
	if err := <-parked; err != nil {
		return err
	}
	if !ensureFaultRouter() {
		// The call ends, and Go gets its handlers back.
		close(unpark)
		<-parked
		C.wasmedgego_ForgetFaultRouter()
		return fmt.Errorf("%w: another signal handler replaced the fault router", ErrWrongVMWorkflow)
	}
	faultRouting.enabled = true
	faultRoutingOn.Store(true)
	return nil
}

// hasCompiler reports whether WasmEdge has its LLVM compiler, which it needs
// to run compiled code. Tests replace it.
var hasCompiler = func() bool {
	ptr := C.WasmEdge_CompilerCreate(nil)
	if ptr == nil {
		return false
	}
	C.WasmEdge_CompilerDelete(ptr)
	return true
}

// ensureFaultRouter is wasmedgego_EnsureFaultRouter, which tests replace.
var ensureFaultRouter = func() bool { return bool(C.wasmedgego_EnsureFaultRouter()) }

// parkedVM, which tests replace, sees the VM of the parked call before the
// call starts.
var parkedVM = func(*VM) {}

// runsGuestCode reports whether a call that can run guest code is in progress.
func runsGuestCode() bool {
	guestCallsMu.Lock()
	defer guestCallsMu.Unlock()
	return guestCalls != 0
}

// parkFaultRouter parks a compiled call in a host function until
// EnableFaultRouting closes unpark. EnableFaultRouting does this only if
// routing fails to start.
//
// WasmEdge counts the compiled calls that run. It installs its handlers when
// the count rises from zero, and restores the default action when the count
// returns to zero. While this call waits in the host function, the count
// never returns to zero. Thus, the router that the host function installs
// stays on top.
func parkFaultRouter(parked chan<- error, unpark <-chan struct{}) {
	// The guest calls of this thread start while others wait.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	C.wasmedgego_SetParksFaultRouter(true)
	defer C.wasmedgego_SetParksFaultRouter(false)
	err := func() error {
		cfg, err := NewConfig(WithRunMode(RunModeJIT))
		if err != nil {
			return err
		}
		defer cfg.Close()
		vm, err := NewVM(WithConfig(cfg))
		if err != nil {
			return err
		}
		defer vm.Close()
		// Every VM creates the modules of the plugins, such as wasi_nn with
		// the models that it preloads, or mocks of the official ones. This VM
		// never closes, so parkFaultRouter deletes these modules. The C API
		// cannot delete the components of plugins, such as those of wasi_http
		// and wasi_poll.
		names, err := vm.nativeModuleNames()
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := vm.DeleteRegisteredModule(name); err != nil {
				return err
			}
		}
		host, err := NewModule(faultRouterModuleName)
		if err != nil {
			return err
		}
		defer host.Close()
		ft, err := NewFunctionType(nil, nil)
		if err != nil {
			return err
		}
		defer ft.Close()
		fn, err := NewFunction(ft, func(*CallFrame, []Value) ([]Value, error) {
			if !bool(C.wasmedgego_InstallFaultRouter()) {
				return nil, fmt.Errorf("%w: WasmEdge's fault handlers are not installed", ErrWrongVMWorkflow)
			}
			parked <- nil
			<-unpark
			return nil, nil
		}, 0)
		if err != nil {
			return err
		}
		if err := host.AddFunction("park", fn); err != nil {
			fn.Close()
			return err
		}
		if err := vm.RegisterModule(host); err != nil {
			return err
		}
		parkedVM(vm)
		_, err = vm.RunBytes(faultRouterModule(), "run")
		return err
	}()
	if err == nil {
		err = errors.New("wasmedge: the parked fault router call returned")
	}
	parked <- err
}

const faultRouterModuleName = "wasmedgego_fault_router"

// faultRouterModule imports wasmedgego_fault_router.park: () -> () and
// exports "run", which calls it.
func faultRouterModule() []byte {
	name := func(s string) []byte { return append([]byte{byte(len(s))}, s...) }
	section := func(id byte, payload []byte) []byte {
		return append([]byte{id, byte(len(payload))}, payload...)
	}
	imp := append([]byte{1}, name(faultRouterModuleName)...)
	imp = append(imp, name("park")...)
	imp = append(imp, 0x00, 0x00) // function of type 0
	exp := append([]byte{1}, name("run")...)
	exp = append(exp, 0x00, 0x01) // function 1
	wasm := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	wasm = append(wasm, section(1, []byte{1, 0x60, 0, 0})...)              // type 0: () -> ()
	wasm = append(wasm, section(2, imp)...)                                // import park
	wasm = append(wasm, section(3, []byte{1, 0})...)                       // function 1: type 0
	wasm = append(wasm, section(7, exp)...)                                // export run
	wasm = append(wasm, section(10, []byte{1, 4, 0, 0x10, 0x00, 0x0b})...) // call 0
	return wasm
}

// nativeModuleNames lists the names that the store of vm holds modules under.
// These names include those of the modules that native code registers for
// plugins.
func (vm *VM) nativeModuleNames() ([]string, error) {
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer vm.h.releaseRLock()
	return nativeStoreNames(C.WasmEdge_VMGetStoreContext(ptr)), nil
}
