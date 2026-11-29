//go:build !windows

package wasmedge

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/second-state/WasmEdge-go/wasmedge/internal/sigtest"
)

// TestGuestCallsWaitWhileFaultRoutingStarts checks that guest calls wait
// while fault routing starts. A compiled call that ends meanwhile can remove
// WasmEdge's handlers. The test replaces ensureFaultRouter with a function
// that fails, so routing stays off. The child process still checks, because
// the start parks a compiled call for a while.
func TestGuestCallsWaitWhileFaultRoutingStarts(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ROUTING_START_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestGuestCallsWaitWhileFaultRoutingStarts$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_START_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	SetLogOff()
	vm, err := NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	ran := make(chan error, 1)
	var starts, waited bool
	ensure := ensureFaultRouter
	defer func() { ensureFaultRouter = ensure }()
	ensureFaultRouter = func() bool {
		guestCallsMu.Lock()
		starts = faultRoutingStarts
		guestCallsMu.Unlock()
		go func() {
			_, err := vm.RunBytes(emptyModule(), "run")
			ran <- err
		}()
		select {
		case <-ran:
		case <-time.After(100 * time.Millisecond):
			waited = true
		}
		return false
	}
	err = EnableFaultRouting()
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	}
	if err == nil {
		t.Fatal("EnableFaultRouting succeeded without its router")
	}
	if !starts {
		t.Error("EnableFaultRouting did not keep guest calls out while it started")
	}
	if !waited {
		t.Fatal("a guest call ran while fault routing started")
	}
	select {
	case err := <-ran:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the guest call still waits after fault routing started")
	}
}

// TestFailedFaultRoutingEndsItsParkedCall checks that these things happen if
// routing fails to start:
//   - The call that routing parked ends.
//   - Go gets its fault handlers back.
//   - Routing can start later.
//
// The child process checks, because routing stays on once it starts.
func TestFailedFaultRoutingEndsItsParkedCall(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ROUTING_FAILURE_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFailedFaultRoutingEndsItsParkedCall$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_FAILURE_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	SetLogOff()
	ensure := ensureFaultRouter
	ensureFaultRouter = func() bool { return false }
	err := EnableFaultRouting()
	ensureFaultRouter = ensure
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	}
	if err == nil {
		t.Fatal("EnableFaultRouting succeeded without its router")
	}
	if runsGuestCode() {
		t.Fatal("the parked call still runs")
	}
	recovered := func() (r any) {
		defer func() { r = recover() }()
		var p *int
		faultSink = *p
		return nil
	}()
	if recovered == nil {
		t.Fatal("a nil dereference did not panic after routing failed")
	}
	if err := EnableFaultRouting(); err != nil {
		t.Fatalf("EnableFaultRouting after a failure = %v", err)
	}
}

// TestFaultRoutingDoesNotWaitForCompilations checks that routing fails at
// once while a compilation runs, as it does while guest code runs. Like a
// CLI driver, a compilation holds the gate that routing takes as it starts.
// Routing does not wait for this gate, because compilations that follow each
// other without a break can hold it all the time. The child process checks,
// because routing stays on once it starts.
func TestFaultRoutingDoesNotWaitForCompilations(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ROUTING_COMPILE_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFaultRoutingDoesNotWaitForCompilations$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_COMPILE_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	SetLogOff()
	compileGate.RLock() // as a compilation does
	enabled := make(chan error, 1)
	go func() { enabled <- EnableFaultRouting() }()
	var err error
	select {
	case err = <-enabled:
		compileGate.RUnlock()
	case <-time.After(2 * time.Second):
		compileGate.RUnlock()
		t.Fatalf("EnableFaultRouting waited for a compilation, then returned %v", <-enabled)
	}
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	}
	if !errors.Is(err, ErrWrongVMWorkflow) {
		t.Fatalf("EnableFaultRouting while a compilation runs = %v, want ErrWrongVMWorkflow", err)
	}
	if err := EnableFaultRouting(); err != nil {
		t.Fatalf("EnableFaultRouting once no compilation runs = %v", err)
	}
}

// TestFaultRoutingSendsGoFaultsToTheHandlerOfTheProgram checks that the
// router sends a fault of Go code to the handler that the program has for
// it. This handler can be one that the program installed after init, such as
// that of a crash reporter, instead of Go's. The child process checks,
// because routing stays on once it starts.
func TestFaultRoutingSendsGoFaultsToTheHandlerOfTheProgram(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ROUTING_HANDLER_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFaultRoutingSendsGoFaultsToTheHandlerOfTheProgram$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_HANDLER_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	SetLogOff()
	// The handler passes the fault to Go's handler, which panics.
	if err := sigtest.InstallForeign(syscall.SIGSEGV); err != nil {
		t.Fatal(err)
	}
	if err := EnableFaultRouting(); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	// Once routing is on, a compilation must not treat the router as a
	// handler of the program.
	comp, err := NewCompiler(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer comp.Close()
	if err := comp.CompileBytes(emptyModule(), t.TempDir()+"/empty.wasm"); err != nil {
		t.Fatal(err)
	}
	hits := sigtest.Hits()
	recovered := func() (r any) {
		defer func() { r = recover() }()
		var p *int
		faultSink = *p
		return nil
	}()
	if recovered == nil {
		t.Fatal("a nil dereference did not panic")
	}
	if sigtest.Hits() == hits {
		t.Error("the handler that the program installed did not get the fault of Go code")
	}
}

// TestFaultRoutingEndsTheProcessForAFaultOnTheSignalStack checks that a fault
// signal on the signal stack ends the process with the default action. The
// router treats such a signal as a fault of a signal handler. WasmEdge's
// handler cannot recover from such a fault.
//
// A signal from kill or raise does not occur again. Thus, it is not enough
// for the router to install the default action and return. If the router
// does only that, the fault signal stays without the router. In the child
// process, the handler of another signal raises such a signal.
func TestFaultRoutingEndsTheProcessForAFaultOnTheSignalStack(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ROUTING_ALTSTACK_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFaultRoutingEndsTheProcessForAFaultOnTheSignalStack$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_ALTSTACK_CHILD=1")
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGSEGV {
				return
			}
		}
		if err == nil && bytes.Contains(out, []byte("--- SKIP")) {
			t.Skip("fault routing is unsupported")
		}
		t.Fatalf("child process: %v, want it to end with SIGSEGV\n%s", err, out)
	}
	SetLogOff()
	if err := EnableFaultRouting(); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	if err := sigtest.InstallFaultRaiser(syscall.SIGUSR2, syscall.SIGSEGV); err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	sigtest.Raise(syscall.SIGUSR2)
	t.Fatalf("the process survived the fault, and SIGSEGV has the default action: %v", sigtest.IsDefault(syscall.SIGSEGV))
}

// TestFaultRoutingParksItsCallWithoutPluginModules checks that the VM of the
// parked call holds no modules of plugins. Every VM creates the modules of
// the plugins, such as wasi_nn with the models that it preloads, or mocks of
// the official ones. The VM of the parked call never closes, so it must not
// keep them. The child process checks, because routing stays on once it
// starts.
func TestFaultRoutingParksItsCallWithoutPluginModules(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ROUTING_PLUGINS_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFaultRoutingParksItsCallWithoutPluginModules$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_PLUGINS_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	var names []string
	var namesErr error
	parked := parkedVM
	defer func() { parkedVM = parked }()
	parkedVM = func(vm *VM) { names, namesErr = vm.nativeModuleNames() }
	if err := EnableFaultRouting(); err != nil {
		t.Fatal(err)
	}
	if namesErr != nil {
		t.Fatal(namesErr)
	}
	if !slices.Equal(names, []string{faultRouterModuleName}) {
		t.Fatalf("the VM of the parked call holds the modules %q, want only %q", names, faultRouterModuleName)
	}
}

// TestFaultRoutingNeedsTheCompilerOfWasmEdge checks that routing is
// unsupported where WasmEdge has no LLVM compiler. WasmEdge without its LLVM
// compiler runs no compiled code. The child process checks, because routing
// stays on if it starts.
func TestFaultRoutingNeedsTheCompilerOfWasmEdge(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ROUTING_NO_LLVM_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFaultRoutingNeedsTheCompilerOfWasmEdge$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_NO_LLVM_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	SetLogOff()
	has := hasCompiler
	defer func() { hasCompiler = has }()
	hasCompiler = func() bool { return false }
	if err := EnableFaultRouting(); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("EnableFaultRouting without the compiler = %v, want ErrUnsupported", err)
	}
	if runsGuestCode() {
		t.Fatal("routing parked a call without the compiler")
	}
}

// TestFaultRoutingKeepsALaterHandlerAcrossCompilations checks that
// compilations keep a handler of a fault signal that the program installs
// once routing is on. Such a handler passes the faults that it does not
// handle to the router, as crash reporters do.
//
// A compilation must not make this handler the base handler of the router.
// If a compilation does this, the router and the handler pass a fault of Go
// code to each other without end. Also, a compilation must not replace the
// handler with the router. The child process checks, because routing stays
// on once it starts.
func TestFaultRoutingKeepsALaterHandlerAcrossCompilations(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ROUTING_LATER_HANDLER_CHILD") != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFaultRoutingKeepsALaterHandlerAcrossCompilations$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_LATER_HANDLER_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v (timed out: %v)\n%s", err, ctx.Err() != nil, out)
		}
		return
	}
	SetLogOff()
	if err := EnableFaultRouting(); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	if err := sigtest.InstallForeign(syscall.SIGSEGV); err != nil {
		t.Fatal(err)
	}
	comp, err := NewCompiler(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer comp.Close()
	if err := comp.CompileBytes(emptyModule(), filepath.Join(t.TempDir(), "empty.wasm")); err != nil {
		t.Fatal(err)
	}
	if !sigtest.IsForeign(syscall.SIGSEGV) {
		t.Error("the compilation replaced the handler that the program installed")
	}
	hits := sigtest.Hits()
	recovered := func() (r any) {
		defer func() { r = recover() }()
		var p *int
		faultSink = *p
		return nil
	}()
	if recovered == nil {
		t.Fatal("a nil dereference did not panic")
	}
	if sigtest.Hits() == hits {
		t.Error("the handler that the program installed did not get the fault")
	}
}

// TestFaultRoutingRunsOneShotHandlersOnce checks that the router runs the
// handler of the program for a fault of Go code as the kernel does. A handler
// with SA_NODEFER can get its signal again while it runs. A handler with
// SA_RESETHAND runs once. After that, the fault takes the default action, and
// the process ends.
//
// The child process checks. macOS does not report SA_RESETHAND. Thus, on
// macOS, a handler with SA_RESETHAND alone runs again each time the fault
// occurs again.
func TestFaultRoutingRunsOneShotHandlersOnce(t *testing.T) {
	if kind := os.Getenv("WASMEDGE_GO_ROUTING_ONE_SHOT_CHILD"); kind != "" {
		SetLogOff()
		// Routing adopts the handler as it starts.
		if err := sigtest.InstallOneShot(syscall.SIGSEGV, kind == "raises"); err != nil {
			t.Fatal(err)
		}
		if err := EnableFaultRouting(); errors.Is(err, errors.ErrUnsupported) {
			t.Skip(err)
		} else if err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() { recover() }()
			var p *int
			faultSink = *p
		}()
		t.Fatal("the process survived the fault")
	}
	kinds := []string{"raises"}
	if runtime.GOOS != "darwin" {
		kinds = append(kinds, "returns")
	}
	for _, kind := range kinds {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFaultRoutingRunsOneShotHandlersOnce$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_ONE_SHOT_CHILD="+kind)
		out, err := cmd.CombinedOutput()
		timedOut := ctx.Err() != nil
		cancel()
		if err == nil && bytes.Contains(out, []byte("--- SKIP")) {
			t.Skip("fault routing is unsupported")
		}
		var exit *exec.ExitError
		if !timedOut && errors.As(err, &exit) {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGSEGV && bytes.Count(out, []byte("ONE SHOT")) == 1 {
				continue
			}
		}
		t.Errorf("child process with a handler that %s: %v (timed out: %v), want it to end with SIGSEGV after one handler call\n%.2000s", kind, err, timedOut, out)
	}
}

func TestFaultRoutingPreservesIgnoredSignalsAndRestartFlags(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ROUTING_FLAGS_CHILD") == "" {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFaultRoutingPreservesIgnoredSignalsAndRestartFlags$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_FLAGS_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	if !routerTellsSentSignals() {
		t.Skip("the router cannot tell a sent SIGFPE from a fault here")
	}
	if err := sigtest.InstallDisposition(syscall.SIGFPE, true); err != nil {
		t.Fatal(err)
	}
	if err := sigtest.SetRestart(syscall.SIGBUS, true); err != nil {
		t.Fatal(err)
	}
	if err := sigtest.SetRestart(syscall.SIGSEGV, false); err != nil {
		t.Fatal(err)
	}
	if err := EnableFaultRouting(); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	if !sigtest.Restarts(syscall.SIGBUS) || sigtest.Restarts(syscall.SIGSEGV) {
		t.Fatal("router failed to preserve SA_RESTART per signal")
	}
	// The kernel discards an ignored signal, so the signal interrupts no
	// system call. Thus, the router, which ignores SIGFPE instead of the
	// kernel, restarts an interrupted system call.
	if !sigtest.Restarts(syscall.SIGFPE) {
		t.Fatal("the router of an ignored signal interrupts system calls")
	}
	// An ignored asynchronous delivery must return with the router installed.
	sigtest.Raise(syscall.SIGFPE)
	sigtest.Raise(syscall.SIGFPE)
}

// routerTellsSentSignals reports whether the router can tell a fault signal
// that a thread raised from one that the hardware raised. For both, macOS
// reports the code of the last fault of the thread. The exception state shows
// the difference only on arm64.
func routerTellsSentSignals() bool {
	return runtime.GOOS != "darwin" || runtime.GOARCH == "arm64"
}

//go:noinline
func derefForFault(p *int) int { return *p }

// runSentSignalChild runs the test named name in a child process with env set,
// because routing stays on once it starts.
func runSentSignalChild(t *testing.T, name, env string) bool {
	if os.Getenv(env) != "" {
		return false
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+name+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child process: %v\n%s", err, out)
	}
	return true
}

// TestFaultRoutingIgnoresASentSignalAfterAFault checks that the router
// ignores a sent signal after a fault, if the program ignores that signal.
// On macOS, a sent signal has the code of the last fault of the thread. That
// fault can be one that Go turned into a panic. A sent SIGBUS on macOS has
// the code of a fault, even on a thread that took no fault.
func TestFaultRoutingIgnoresASentSignalAfterAFault(t *testing.T) {
	if runSentSignalChild(t, "TestFaultRoutingIgnoresASentSignalAfterAFault", "WASMEDGE_GO_SENT_AFTER_FAULT_CHILD") {
		return
	}
	if !routerTellsSentSignals() {
		t.Skip("the router cannot tell a sent SIGFPE from a fault here")
	}
	for _, sig := range []syscall.Signal{syscall.SIGFPE, syscall.SIGBUS} {
		if err := sigtest.InstallDisposition(sig, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := EnableFaultRouting(); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	sigtest.Raise(syscall.SIGBUS)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("a nil dereference did not panic")
			}
		}()
		derefForFault(nil)
	}()
	sigtest.Raise(syscall.SIGFPE)
	sigtest.Raise(syscall.SIGBUS)
}

// TestFaultRoutingRelaysASentSignalOutsideGoCode checks that a sent signal
// goes to the handler of the program, even where it interrupts code other
// than Go's. An example of such code is raise in the C library.
func TestFaultRoutingRelaysASentSignalOutsideGoCode(t *testing.T) {
	if runSentSignalChild(t, "TestFaultRoutingRelaysASentSignalOutsideGoCode", "WASMEDGE_GO_SENT_RELAY_CHILD") {
		return
	}
	if !routerTellsSentSignals() {
		t.Skip("the router cannot tell a sent SIGFPE from a fault here")
	}
	relayed := make(chan os.Signal, 1)
	signal.Notify(relayed, syscall.SIGFPE)
	defer signal.Stop(relayed)
	if err := EnableFaultRouting(); errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	sigtest.Raise(syscall.SIGFPE)
	select {
	case <-relayed:
	case <-time.After(5 * time.Second):
		t.Fatal("the sent SIGFPE did not reach os/signal")
	}
}
