//go:build !windows

package wasmedge_test

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

// writeStartModule writes a module whose _start does nothing.
func writeStartModule(t *testing.T) string {
	t.Helper()
	wasm := assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("_start"), 0x00, 0)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil)})),
	)
	path := filepath.Join(t.TempDir(), "start.wasm")
	if err := os.WriteFile(path, wasm, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestCLIDriversGiveGoItsFaultHandlersBack checks that Go gets its fault
// handlers back after a CLI driver. A CLI driver that runs compiled code
// leaves the fault signals at their default action. After the driver, Go
// must still turn a nil dereference into a panic. The child process checks,
// because a failure ends the process.
func TestCLIDriversGiveGoItsFaultHandlersBack(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_CLI_CHILD") == "1" {
		wasmedge.SetLogOff()
		path := writeStartModule(t)
		if code, err := wasmedge.RunToolCLI([]string{"wasmedge", "--run-mode", "jit", path}); code != 0 || err != nil {
			t.Fatalf("RunToolCLI = %d, %v", code, err)
		}
		if code, err := wasmedge.RunUnifiedCLI([]string{"wasmedge", "run", "--run-mode", "jit", path}); code != 0 || err != nil {
			t.Fatalf("RunUnifiedCLI = %d, %v", code, err)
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
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestCLIDriversGiveGoItsFaultHandlersBack$", "-test.count=1")
	cmd.Env = append(os.Environ(), "WASMEDGE_GO_CLI_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child process: %v\n%s", err, out)
	}
}

// TestCLIDriversKeepTheLogLevel checks that the log level that the program
// set applies again after a CLI driver. A CLI driver sets the log level from
// its arguments.
func TestCLIDriversKeepTheLogLevel(t *testing.T) {
	var records atomic.Int32
	wasmedge.SetLogCallback(func(wasmedge.LogRecord) { records.Add(1) })
	defer wasmedge.SetLogCallback(nil)
	wasmedge.SetLogOff()
	if code, err := wasmedge.RunToolCLI([]string{"wasmedge", writeStartModule(t)}); code != 0 || err != nil {
		t.Fatalf("RunToolCLI = %d, %v", code, err)
	}
	time.Sleep(50 * time.Millisecond)
	records.Store(0)
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	// LoadBytes logs an error for invalid bytes.
	if err := vm.LoadBytes([]byte("not wasm")); err == nil {
		t.Fatal("loading invalid bytes succeeded")
	}
	time.Sleep(100 * time.Millisecond)
	if n := records.Load(); n != 0 {
		t.Fatalf("%d records logged after SetLogOff", n)
	}
}

// TestCompilationsGiveGoItsSignalHandlersBack checks that SIGUSR1 reaches Go
// again after a compilation. LLVM installs handlers of most signals while it
// compiles.
func TestCompilationsGiveGoItsSignalHandlersBack(t *testing.T) {
	wasmedge.SetLogOff()
	compiler, err := wasmedge.NewCompiler(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer compiler.Close()
	if err := compiler.CompileBytes(wasmMathModule(), filepath.Join(t.TempDir(), "math.so")); err != nil {
		t.Fatal(err)
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	defer signal.Stop(signals)
	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-signals:
	case <-time.After(5 * time.Second):
		t.Fatal("SIGUSR1 did not reach Go after a compilation")
	}
}
