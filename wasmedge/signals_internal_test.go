//go:build !windows

package wasmedge

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/second-state/WasmEdge-go/wasmedge/internal/sigtest"
)

var faultSink int

// emptyModule exports "run": () -> (), which does nothing.
func emptyModule() []byte {
	section := func(id byte, payload ...byte) []byte {
		return append([]byte{id, byte(len(payload))}, payload...)
	}
	wasm := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	wasm = append(wasm, section(1, 1, 0x60, 0, 0)...)             // type 0: () -> ()
	wasm = append(wasm, section(3, 1, 0)...)                      // function 0: type 0
	wasm = append(wasm, section(7, 1, 3, 'r', 'u', 'n', 0, 0)...) // export run
	wasm = append(wasm, section(10, 1, 2, 0, 0x0b)...)            // empty body
	return wasm
}

// hostCallModule imports env.h: () -> () and exports "run", which calls it.
func hostCallModule() []byte {
	section := func(id byte, payload ...byte) []byte {
		return append([]byte{id, byte(len(payload))}, payload...)
	}
	wasm := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	wasm = append(wasm, section(1, 1, 0x60, 0, 0)...)                     // type 0: () -> ()
	wasm = append(wasm, section(2, 1, 3, 'e', 'n', 'v', 1, 'h', 0, 0)...) // import env.h
	wasm = append(wasm, section(3, 1, 0)...)                              // function 1: type 0
	wasm = append(wasm, section(7, 1, 3, 'r', 'u', 'n', 0, 1)...)         // export run
	wasm = append(wasm, section(10, 1, 4, 0, 0x10, 0x00, 0x0b)...)        // call 0
	return wasm
}

// TestCompilationDuringAGuestCallGivesGoItsFaultHandlersBack checks that Go
// gets its fault handlers back after a compilation during a guest call. A
// compilation that ends while guest code runs leaves LLVM's handlers of the
// fault signals. Go must get its handlers back once the guest code ends. A
// compiled call that ended first reset the fault signals to the default
// action. LLVM's handler restores this action before it raises the fault
// again.
//
// The child process checks, because a failure ends the process. Also, the
// child process runs the first compilation of the process. After that
// compilation, LLVM installs no more handlers.
func TestCompilationDuringAGuestCallGivesGoItsFaultHandlersBack(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_COMPILE_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCompilationDuringAGuestCallGivesGoItsFaultHandlersBack$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_COMPILE_CHILD=1")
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
	env, err := NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	ft, err := NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	h, err := NewFunction(ft, func(*CallFrame, []Value) ([]Value, error) {
		close(entered)
		<-release
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.AddFunction("h", h); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	called := make(chan error, 1)
	go func() {
		_, err := vm.RunBytes(hostCallModule(), "run")
		called <- err
	}()
	<-entered
	cfg, err := NewConfig(WithRunMode(RunModeJIT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	jit, err := NewVM(WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer jit.Close()
	// The compiled call resets the fault signals to the default action.
	if _, err := jit.RunBytes(noopModule(), "run"); err != nil {
		t.Fatal(err)
	}
	compiler, err := NewCompiler(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer compiler.Close()
	if err := compiler.CompileBytes(noopModule(), filepath.Join(t.TempDir(), "m.so")); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-called; err != nil {
		t.Fatal(err)
	}
	recovered := func() (r any) {
		defer func() { r = recover() }()
		var p *int
		faultSink = *p
		return nil
	}()
	if recovered == nil {
		t.Fatal("a nil dereference did not panic")
	}
}

// TestCompilationBesideACompiledCallGivesGoItsFaultHandlersBack checks that
// Go gets its fault handlers back after a compilation beside a compiled call.
// The first compilation of the process saves the handlers that LLVM replaces.
// A compiled call that runs meanwhile has WasmEdge's handlers of the fault
// signals installed.
//
// These handlers must not come back once the call ends. If they come back,
// Go can no longer turn a nil dereference into a panic. The child process
// checks, because a failure ends the process.
func TestCompilationBesideACompiledCallGivesGoItsFaultHandlersBack(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_COMPILE_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCompilationBesideACompiledCallGivesGoItsFaultHandlersBack$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_COMPILE_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	SetLogOff()
	cfg, err := NewConfig(WithRunMode(RunModeJIT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := NewVM(WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	env, err := NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	ft, err := NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	h, err := NewFunction(ft, func(*CallFrame, []Value) ([]Value, error) {
		close(entered)
		<-release
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.AddFunction("h", h); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	called := make(chan error, 1)
	go func() {
		_, err := vm.RunBytes(hostCallModule(), "run")
		called <- err
	}()
	select {
	case <-entered:
	case err := <-called:
		t.Fatalf("RunBytes = %v before its host function ran", err)
	}
	compiler, err := NewCompiler(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer compiler.Close()
	compiled := make(chan error, 1)
	go func() { compiled <- compiler.CompileBytes(hostCallModule(), filepath.Join(t.TempDir(), "m.so")) }()
	// The call ends after the compilation saved the handlers.
	for {
		guestCallsMu.Lock()
		n := compilations
		guestCallsMu.Unlock()
		if n != 0 {
			break
		}
		select {
		case err := <-compiled:
			close(release)
			t.Fatalf("the compilation ended, with %v, before the test saw it run", err)
		default:
			runtime.Gosched()
		}
	}
	close(release)
	if err := <-called; err != nil {
		t.Fatal(err)
	}
	if err := <-compiled; err != nil {
		t.Fatal(err)
	}
	recovered := func() (r any) {
		defer func() { r = recover() }()
		var p *int
		faultSink = *p
		return nil
	}()
	if recovered == nil {
		t.Fatal("a nil dereference did not panic")
	}
}

// TestRuntimeDriversDoNotCountAsCompilations checks that a CLI driver that
// cannot link code, such as the runtime tool, does not count as a
// compilation. If the driver counts as a compilation, the signal handlers
// that LLVM installs while a Compiler links stay until the driver returns.
// Meanwhile, SIGUSR1 does not reach Go.
func TestRuntimeDriversDoNotCountAsCompilations(t *testing.T) {
	SetLogOff()
	// _start counts a local to 30,000,000.
	body := []byte{0x01, 0x01, 0x7f, // one i32 local
		0x03, 0x40, 0x20, 0x00, 0x41, 0x01, 0x6a, 0x22, 0x00,
		0x41, 0x80, 0x87, 0xa7, 0x0e, 0x47, 0x0d, 0x00, 0x0b, 0x0b}
	wasm := wmodule(
		wsec(1, wvec(wfunc(nil, nil))...),
		wsec(3, wvec([]byte{0})...),
		wsec(7, wvec(append(wname("_start"), 0x00, 0x00))...),
		wsec(10, wvec(append(uleb(len(body)), body...))...),
	)
	path := filepath.Join(t.TempDir(), "loop.wasm")
	if err := os.WriteFile(path, wasm, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func([]string) (int, error){"RunToolCLI": RunToolCLI, "RunUnifiedCLI": RunUnifiedCLI} {
		done := make(chan struct{})
		var code int
		var err error
		go func() {
			defer close(done)
			code, err = run([]string{"wasmedge", path})
		}()
		counted := false
		for running := true; running; {
			select {
			case <-done:
				running = false
			default:
				guestCallsMu.Lock()
				counted = counted || compilations != 0
				guestCallsMu.Unlock()
				runtime.Gosched()
			}
		}
		if err != nil || code != 0 {
			t.Fatalf("%s = %d, %v", name, code, err)
		}
		if counted {
			t.Errorf("%s counted as a compilation while it ran", name)
		}
	}
}

// TestSignalsReachGoWhileADriverWaitsForPlugins checks that SIGUSR1 reaches Go
// after a compilation, even if a CLI driver that compiles waits for pluginMu.
// Another driver can hold pluginMu as long as its program runs. The driver
// that waits must not count as a compilation yet. If it does, the handlers
// that LLVM installed for the compilation stay until that program ends. The
// child process checks, because LLVM installs its handlers only for the first
// compilation of a process.
func TestSignalsReachGoWhileADriverWaitsForPlugins(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_COMPILE_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSignalsReachGoWhileADriverWaitsForPlugins$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_COMPILE_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	SetLogOff()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	defer signal.Stop(signals)
	pluginMu.Lock() // as a driver does while its program runs
	unlock := sync.OnceFunc(pluginMu.Unlock)
	defer unlock()
	driven := make(chan error, 1)
	go func() {
		_, err := RunCompilerCLI([]string{"wasmedgec", "--version"})
		driven <- err
	}()
	// Give the driver time to reach its wait.
	time.Sleep(50 * time.Millisecond)
	compiler, err := NewCompiler(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer compiler.Close()
	if err := compiler.CompileBytes(noopModule(), filepath.Join(t.TempDir(), "m.so")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-signals:
	case <-time.After(3 * time.Second):
		t.Error("SIGUSR1 did not reach Go")
	}
	unlock()
	if err := <-driven; err != nil {
		t.Fatal(err)
	}
}

// TestFaultHandlersThatTheProgramInstallsLaterStay checks that handlers of
// the fault signals stay if the program installs them after the binding
// started. A crash reporter, for example, installs such handlers.
//
// LLVM replaces these handlers for a compilation, and WasmEdge replaces them
// for a compiled call. After that, the binding restores the handlers of the
// program instead of Go's. This is true whether the compilation or the
// compiled call comes first. The child processes check, because the
// handlers stay.
func TestFaultHandlersThatTheProgramInstallsLaterStay(t *testing.T) {
	first := os.Getenv("WASMEDGE_GO_LATER_HANDLER_CHILD")
	if first == "" {
		for _, first := range []string{"compilation", "compiled call", "compiled call without SIGSEGV"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestFaultHandlersThatTheProgramInstallsLaterStay$", "-test.count=1")
			cmd.Env = append(os.Environ(), "WASMEDGE_GO_LATER_HANDLER_CHILD="+first)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child process with a %s first: %v\n%s", first, err, out)
			}
		}
		return
	}
	SetLogOff()
	faults := []syscall.Signal{syscall.SIGSEGV, syscall.SIGBUS, syscall.SIGFPE}
	if first == "compiled call without SIGSEGV" {
		// A handler of SIGBUS, for example for truncated mapped files, can
		// come without a handler of SIGSEGV.
		faults = faults[1:]
	}
	for _, sig := range faults {
		if err := sigtest.InstallForeign(sig); err != nil {
			t.Fatal(err)
		}
	}
	check := func(after string) {
		t.Helper()
		for _, sig := range faults {
			if !sigtest.IsForeign(sig) {
				t.Errorf("the handler of %v that the program installed is gone after %s", sig, after)
			}
		}
	}
	compile := func() {
		comp, err := NewCompiler(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer comp.Close()
		if err := comp.CompileBytes(emptyModule(), filepath.Join(t.TempDir(), "empty.wasm")); err != nil {
			t.Fatal(err)
		}
		check("a compilation")
	}
	call := func() {
		cfg, err := NewConfig(WithRunMode(RunModeJIT))
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		vm, err := NewVM(WithConfig(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer vm.Close()
		if _, err := vm.RunBytes(emptyModule(), "run"); err != nil {
			t.Fatal(err)
		}
		check("a compiled call")
	}
	if first == "compilation" {
		compile()
		call()
	} else {
		call()
		compile()
	}
}

func TestFaultCallsPreserveAnExplicitDefaultAndChangedMask(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_DISPOSITION_CHILD") == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFaultCallsPreserveAnExplicitDefaultAndChangedMask$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_DISPOSITION_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	if err := sigtest.InstallDisposition(syscall.SIGBUS, false); err != nil {
		t.Fatal(err)
	}
	if err := sigtest.InstallForeign(syscall.SIGFPE); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []RunMode{RunModeInterpreter, RunModeJIT} {
		cfg, err := NewConfig(WithRunMode(mode))
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		vm, err := NewVM(WithConfig(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer vm.Close()
		if mode == RunModeJIT {
			if err := sigtest.UnblockInHandler(syscall.SIGFPE, syscall.SIGUSR1); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := vm.RunBytes(emptyModule(), "run"); err != nil {
			t.Fatal(err)
		}
		if !sigtest.IsDefault(syscall.SIGBUS) {
			t.Errorf("%s replaced the application's SIG_DFL", mode)
		}
		if got := sigtest.BlocksInHandler(syscall.SIGFPE, syscall.SIGUSR1); got != (mode == RunModeInterpreter) {
			t.Errorf("SIGUSR1 in the SIGFPE mask after %s = %t", mode, got)
		}
	}
}

// TestHandlersInstalledDuringACompilationSurviveACompiledCall checks that a
// handler that the program installs while a compilation runs survives a
// compiled call. The guest calls that start meanwhile treat this handler as
// the program's own. The reason is that a compiled call that just ended can
// leave only a default action. A compiled call then restores this handler
// instead of the handler from before. The child process checks, because the
// test changes a handler of the process.
func TestHandlersInstalledDuringACompilationSurviveACompiledCall(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_ADOPT_DURING_COMPILE_CHILD") == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHandlersInstalledDuringACompilationSurviveACompiledCall$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_ADOPT_DURING_COMPILE_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	SetLogOff()
	end := beginCompile() // a compilation that runs, such as a long CompileFile
	if err := sigtest.InstallForeign(syscall.SIGSEGV); err != nil {
		t.Fatal(err)
	}
	cfg, err := NewConfig(WithRunMode(RunModeJIT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := NewVM(WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(emptyModule(), "run"); err != nil {
		t.Fatal(err)
	}
	end()
	if !sigtest.IsForeign(syscall.SIGSEGV) {
		t.Fatalf("the program's SIGSEGV handler was replaced after a compiled call during a compilation (default=%v)", sigtest.IsDefault(syscall.SIGSEGV))
	}
}

// TestCompilationsLeaveNoDefaultFaultAction checks that a compilation leaves
// no default action of a fault signal. A signal during a compilation runs the
// one-shot handler of LLVM. This handler restores what it saved as the
// compilation started. This can be the default action that a compiled call
// left as it ended.
//
// Once no guest code runs, the compilation restores Go's handler in place of
// that default action. If it does not, the next guest call treats the default
// action as the program's. The child process checks, because the test
// changes a handler of the process.
func TestCompilationsLeaveNoDefaultFaultAction(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_COMPILE_DEFAULT_CHILD") == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCompilationsLeaveNoDefaultFaultAction$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_COMPILE_DEFAULT_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	end := beginCompile()
	// This is what LLVM's one-shot handler restores.
	if err := sigtest.InstallDisposition(syscall.SIGSEGV, false); err != nil {
		t.Fatal(err)
	}
	end()
	if sigtest.IsDefault(syscall.SIGSEGV) {
		t.Fatal("the compilation left the default action of SIGSEGV")
	}
	vm, err := NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(emptyModule(), "run"); err != nil {
		t.Fatal(err)
	}
	recovered := func() (r any) {
		defer func() { r = recover() }()
		var p *int
		faultSink = *p
		return nil
	}()
	if recovered == nil {
		t.Fatal("a nil dereference did not panic")
	}
}
