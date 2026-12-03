package wasmedge_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

var routingSink int

// recoversNilDeref reports whether a nil dereference on this goroutine
// panics and recovers.
func recoversNilDeref() (recovered bool) {
	defer func() { recovered = recover() != nil }()
	var p *int
	routingSink = *p
	return false
}

// routingVM returns a VM that runs wasmTrapModule in mode, whose env.h calls h.
func routingVM(t *testing.T, mode wasmedge.RunMode, aotPath string, h wasmedge.HostFunc) *wasmedge.VM {
	t.Helper()
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(mode))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm := newHostLoopVM(t, cfg, h)
	if mode == wasmedge.RunModeAOT {
		err = vm.LoadFile(aotPath)
	} else {
		err = vm.LoadBytes(wasmTrapModule())
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	return vm
}

func compileTrapModule(t *testing.T) string {
	t.Helper()
	c, err := wasmedge.NewCompiler(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	path := filepath.Join(t.TempDir(), "trap.so")
	if err := c.CompileBytes(wasmTrapModule(), path); err != nil {
		t.Fatal(err)
	}
	return path
}

// faultingHost returns a host function that dereferences nil while fault is
// set.
func faultingHost(fault *atomic.Bool) wasmedge.HostFunc {
	return func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		if fault.Load() {
			var p *int
			routingSink = *p
		}
		return nil, nil
	}
}

// TestFaultRouting runs every scenario in a child process, because fault
// routing applies to the whole process and stays on once it starts.
func TestFaultRouting(t *testing.T) {
	if runtime.GOOS == "windows" {
		if err := wasmedge.EnableFaultRouting(); !errors.Is(err, errors.ErrUnsupported) {
			t.Fatalf("EnableFaultRouting on Windows = %v, want ErrUnsupported", err)
		}
		return
	}
	if scenario := os.Getenv("WASMEDGE_GO_ROUTING_CHILD"); scenario != "" {
		wasmedge.SetLogOff()
		faultRoutingScenarios[scenario](t)
		if !t.Failed() {
			fmt.Println("ROUTING OK", scenario)
		}
		return
	}
	probe := exec.Command(os.Args[0], "-test.run=^TestFaultRouting$", "-test.count=1")
	probe.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_CHILD=supported")
	out, err := probe.CombinedOutput()
	if strings.Contains(string(out), "ROUTING UNSUPPORTED") {
		t.Skip("fault routing is unsupported here")
	}
	if err != nil {
		t.Fatalf("child process: %v\n%s", err, out)
	}
	for _, scenario := range []string{"host", "traps", "bystander", "concurrent", "busy", "driver", "native"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFaultRouting$", "-test.count=1")
			cmd.Env = append(os.Environ(), "WASMEDGE_GO_ROUTING_CHILD="+scenario)
			out, err := cmd.CombinedOutput()
			if scenario == "native" {
				// The child ends with the default action of the fault.
				status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
				if ctx.Err() != nil || !ok || !status.Signaled() || status.Signal() != syscall.SIGSEGV ||
					!strings.Contains(string(out), "ROUTING FAULTING") {
					t.Fatalf("child process: %v, want the end by SIGSEGV\n%s", err, out)
				}
				return
			}
			if err != nil || !strings.Contains(string(out), "ROUTING OK "+scenario) {
				t.Fatalf("child process: %v\n%s", err, out)
			}
		})
	}
}

// wasmSleepModule exports a WASI _start that sleeps for d with poll_oneoff.
func wasmSleepModule(d time.Duration) []byte {
	imp := append(encodeName("wasi_snapshot_preview1"), encodeName("poll_oneoff")...)
	imp = append(imp, 0x00, 0x00)
	// The subscription to the monotonic clock is at address 0. Its event is at
	// address 64, and the count is at address 128.
	sub := make([]byte, 48)
	sub[16] = 1
	binary.LittleEndian.PutUint64(sub[24:], uint64(d.Nanoseconds()))
	data := append([]byte{0x00, 0x41, 0x00, 0x0b, byte(len(sub))}, sub...)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			encodeFuncType([]byte{wtI32, wtI32, wtI32, wtI32}, []byte{wtI32}),
			encodeFuncType(nil, nil),
		})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{1, 1}),
		encodeSection(5, []byte{1, 0x00, 0x01}),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("_start"), 0x00, 1),
			append(encodeName("memory"), 0x02, 0),
		})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil,
			0x41, 0x00, 0x41, 0xc0, 0x00, 0x41, 0x01, 0x41, 0x80, 0x01, // in, out, 1, count
			0x10, 0x00, 0x1a, // call poll_oneoff, drop
		)})),
		encodeSection(11, encodeVec([][]byte{data})),
	)
}

// jumpToZero calls code at address zero, outside the Go image. Native code
// that calls a null function pointer does the same.
func jumpToZero() {
	var code uintptr
	fn := *(*func())(unsafe.Pointer(&struct{ code *uintptr }{&code}))
	fn()
}

var faultRoutingScenarios = map[string]func(*testing.T){
	// The platform and WasmEdge support routing.
	"supported": func(t *testing.T) {
		if err := wasmedge.EnableFaultRouting(); errors.Is(err, errors.ErrUnsupported) {
			fmt.Println("ROUTING UNSUPPORTED")
			t.Skip(err)
		} else if err != nil {
			t.Fatal(err)
		}
	},
	// A nil dereference in a host function panics in every compiled mode.
	"host": func(t *testing.T) {
		for range 2 {
			if err := wasmedge.EnableFaultRouting(); err != nil {
				t.Fatal(err)
			}
		}
		aotPath := compileTrapModule(t)
		var fault atomic.Bool
		fault.Store(true)
		for _, mode := range []wasmedge.RunMode{wasmedge.RunModeJIT, wasmedge.RunModeLazyJIT, wasmedge.RunModeAOT} {
			vm := routingVM(t, mode, aotPath, faultingHost(&fault))
			_, err := vm.Execute("call_h")
			var hostPanic *wasmedge.HostPanicError
			if !errors.As(err, &hostPanic) {
				t.Fatalf("%v: host nil dereference = %v, want HostPanicError", mode, err)
			}
		}
		if !recoversNilDeref() {
			t.Fatal("a nil dereference after compiled calls did not panic")
		}
	},
	// Faults of compiled code stay traps when host faults occur between them.
	"traps": func(t *testing.T) {
		if err := wasmedge.EnableFaultRouting(); err != nil {
			t.Fatal(err)
		}
		aotPath := compileTrapModule(t)
		for _, mode := range []wasmedge.RunMode{wasmedge.RunModeJIT, wasmedge.RunModeAOT} {
			var fault atomic.Bool
			vm := routingVM(t, mode, aotPath, faultingHost(&fault))
			for i := range 300 {
				for _, fn := range []string{"load", "h_then_load"} {
					if _, err := vm.Execute(fn, wasmedge.I32(70000)); !errors.Is(err, wasmedge.ErrMemoryOutOfBounds) {
						t.Fatalf("%v round %d: %s out of bounds = %v", mode, i, fn, err)
					}
				}
				if i%25 == 0 {
					fault.Store(true)
					_, err := vm.Execute("call_h")
					fault.Store(false)
					var hostPanic *wasmedge.HostPanicError
					if !errors.As(err, &hostPanic) {
						t.Fatalf("%v round %d: host nil dereference = %v", mode, i, err)
					}
				}
			}
			if got, err := vm.Execute("load", wasmedge.I32(0)); err != nil || got[0].MustGet[int32]() != 0 {
				t.Fatalf("%v: load in bounds = %v, %v", mode, got, err)
			}
		}
		if !recoversNilDeref() {
			t.Fatal("a nil dereference after the traps did not panic")
		}
	},
	// A nil dereference on another goroutine panics while compiled code runs.
	"bystander": func(t *testing.T) {
		if err := wasmedge.EnableFaultRouting(); err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		// The VM closes only once the call returns. This is also true after
		// t.Fatal.
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		vm := routingVM(t, wasmedge.RunModeJIT, "", func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			close(entered)
			<-release
			return nil, nil
		})
		done := make(chan error, 1)
		go func() {
			_, err := vm.Execute("call_h")
			done <- err
		}()
		<-entered
		for i := range 100 {
			if !recoversNilDeref() {
				t.Fatalf("nil dereference %d during a compiled call did not panic", i)
			}
		}
		unblock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	},
	// Concurrent traps no longer race with the installation of WasmEdge's
	// handlers.
	"concurrent": func(t *testing.T) {
		if err := wasmedge.EnableFaultRouting(); err != nil {
			t.Fatal(err)
		}
		var traps atomic.Int64
		var wg sync.WaitGroup
		deadline := time.Now().Add(2 * time.Second)
		for range 4 {
			vm := routingVM(t, wasmedge.RunModeJIT, "", func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				return nil, nil
			})
			wg.Go(func() {
				for time.Now().Before(deadline) {
					if _, err := vm.Execute("load", wasmedge.I32(70000)); !errors.Is(err, wasmedge.ErrMemoryOutOfBounds) {
						t.Errorf("out of bounds = %v", err)
						return
					}
					traps.Add(1)
				}
			})
		}
		wg.Wait()
		t.Logf("%d traps on 4 goroutines", traps.Load())
	},
	// A fault outside the Go image and outside guest calls takes the default
	// action. WasmEdge's handler gets this fault and faults again, because it
	// has no guest call to unwind. WasmEdge's handler must not get that second
	// fault too.
	"native": func(t *testing.T) {
		if err := wasmedge.EnableFaultRouting(); err != nil {
			t.Fatal(err)
		}
		fmt.Println("ROUTING FAULTING")
		jumpToZero()
		t.Fatal("the native fault returned")
	},
	// A CLI driver that runs guest code makes routing fail. Routing does not
	// wait for the program to end, and does not block compilations meanwhile.
	"driver": func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "sleep.wasm")
		if err := os.WriteFile(path, wasmSleepModule(2*time.Second), 0o600); err != nil {
			t.Fatal(err)
		}
		ran := make(chan error, 1)
		go func() {
			code, err := wasmedge.RunToolCLI([]string{"wasmedge", path})
			if err == nil && code != 0 {
				err = fmt.Errorf("exit code %d", code)
			}
			ran <- err
		}()
		time.Sleep(200 * time.Millisecond)
		start := time.Now()
		if err := wasmedge.EnableFaultRouting(); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			t.Fatalf("EnableFaultRouting while a CLI program runs = %v, want ErrWrongVMWorkflow", err)
		}
		if waited := time.Since(start); waited > time.Second {
			t.Fatalf("EnableFaultRouting waited %v for the CLI program", waited)
		}
		if err := <-ran; err != nil {
			t.Fatal(err)
		}
		if err := wasmedge.EnableFaultRouting(); err != nil {
			t.Fatalf("EnableFaultRouting after the CLI program = %v", err)
		}
	},
	// Routing cannot start while a call that can run guest code is in
	// progress.
	"busy": func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		// The VM closes only once the call returns. This is also true after
		// t.Fatal.
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		vm := routingVM(t, wasmedge.RunModeJIT, "", func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			close(entered)
			<-release
			return nil, nil
		})
		done := make(chan error, 1)
		go func() {
			_, err := vm.Execute("call_h")
			done <- err
		}()
		<-entered
		if err := wasmedge.EnableFaultRouting(); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			t.Fatalf("EnableFaultRouting during a guest call = %v, want ErrWrongVMWorkflow", err)
		}
		unblock()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if err := wasmedge.EnableFaultRouting(); err != nil {
			t.Fatalf("EnableFaultRouting after the call = %v", err)
		}
		var fault atomic.Bool
		fault.Store(true)
		faulty := routingVM(t, wasmedge.RunModeJIT, "", faultingHost(&fault))
		var hostPanic *wasmedge.HostPanicError
		if _, err := faulty.Execute("call_h"); !errors.As(err, &hostPanic) {
			t.Fatalf("host nil dereference after enabling = %v", err)
		}
	},
}
