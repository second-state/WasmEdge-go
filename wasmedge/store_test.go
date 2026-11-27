package wasmedge

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
	"weak"
)

func TestModuleNamesPruneStaleRegistrations(t *testing.T) {
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()

	for i := range 32 {
		mod, err := NewModule(fmt.Sprintf("module-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.RegisterImport(store, mod); err != nil {
			mod.Close()
			t.Fatal(err)
		}
		if err := mod.Close(); err != nil {
			t.Fatal(err)
		}
	}
	mod, err := NewModule("module-0")
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	if err := exec.RegisterImport(store, mod); err != nil {
		t.Fatal(err)
	}
	names, err := store.ModuleNames()
	if err != nil || !slices.Equal(names, []string{"module-0"}) {
		t.Fatalf("module names = %v, %v", names, err)
	}
	r := store.registration
	r.mu.Lock()
	count := len(r.modules)
	r.mu.Unlock()
	if count != 1 {
		t.Fatalf("registration count = %d, want 1", count)
	}
}

// noopModule exports "run": () -> (), which does nothing.
func noopModule() []byte {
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

// TestCallbacksDoNotWaitForACleanupThatWaitsForTheirCaller runs host
// callbacks while a Cleanup waits for their caller. A Cleanup waits for the
// leases on the modules of its VM. A host callback whose caller holds such a
// lease cannot wait for the Cleanup. For this reason:
//   - The operations of that VM that the callback calls fail instead.
//   - No operation waits for the Cleanup of another VM on a shared store
//     while it holds a gate that such a callback can need.
func TestCallbacksDoNotWaitForACleanupThatWaitsForTheirCaller(t *testing.T) {
	SetLogOff()
	onA := func(call func(a *VM) error) func(a, b *VM) error {
		return func(a, _ *VM) error { return call(a) }
	}
	functionType := func(vm *VM) error {
		_, err := vm.FunctionType("run")
		return err
	}
	for name, tc := range map[string]struct {
		shared   bool
		other    func(a *VM) error // runs on VM a while b's Cleanup waits
		callback func(a, b *VM) error
		want     error // the callback's error, or nil for any
	}{
		"callback into the VM": {
			callback: func(_, b *VM) error { return functionType(b) },
			want:     ErrWrongVMWorkflow,
		},
		"callback into the VM on a shared store": {
			shared:   true,
			callback: func(_, b *VM) error { return functionType(b) },
			want:     ErrWrongVMWorkflow,
		},
		"DeleteRegisteredModule of another VM": {
			shared:   true,
			other:    func(a *VM) error { return a.DeleteRegisteredModule("x") },
			callback: onA(functionType),
		},
		"Cleanup of another VM": {
			shared:   true,
			other:    (*VM).Cleanup,
			callback: onA(functionType),
		},
		"RegisterBytes of another VM": {
			shared:   true,
			other:    func(a *VM) error { return a.RegisterBytes("z", noopModule()) },
			callback: onA(func(a *VM) error { return a.LoadBytes(noopModule()) }),
		},
		"ExecuteRegisteredContext of another VM": {
			shared: true,
			other: func(a *VM) error {
				_, err := a.ExecuteRegisteredContext(context.Background(), "x", "run")
				return err
			},
			callback: onA(func(a *VM) error {
				_, err := a.ExecuteRegistered("x", "run")
				return err
			}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			var opts []VMOption
			if tc.shared {
				store, err := NewStore()
				if err != nil {
					t.Fatal(err)
				}
				opts = append(opts, WithStore(store))
			}
			a, err := NewVM(opts...)
			if err != nil {
				t.Fatal(err)
			}
			b, err := NewVM(opts...)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.RegisterBytes("x", noopModule()); err != nil {
				t.Fatal(err)
			}
			if err := b.RegisterBytes("lib", noopModule()); err != nil {
				t.Fatal(err)
			}
			lib, err := b.RegisteredModule("lib")
			if err != nil {
				t.Fatal(err)
			}
			run, err := lib.FindFunction("run")
			if err != nil {
				t.Fatal(err)
			}
			ref, err := FuncRefVal(run)
			if err != nil {
				t.Fatal(err)
			}
			exec, err := NewExecutor()
			if err != nil {
				t.Fatal(err)
			}
			ft, err := NewFunctionType([]ValType{ValTypeFuncRef()}, nil)
			if err != nil {
				t.Fatal(err)
			}
			entered, proceed := make(chan struct{}), make(chan struct{})
			var callbackErr error
			host, err := NewFunction(ft, func(*CallFrame, []Value) ([]Value, error) {
				close(entered)
				<-proceed
				callbackErr = tc.callback(a, b)
				return nil, nil
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			// The argument leases the module of run for the call.
			invoked := make(chan error, 1)
			go func() {
				_, err := exec.Invoke(host, ref)
				invoked <- err
			}()
			<-entered
			cleaned := make(chan error, 1)
			go func() { cleaned <- b.Cleanup() }()
			// Cleanup closes the view of run, and then waits for the lease.
			for !run.h.view.isClosed() {
				runtime.Gosched()
			}
			other := make(chan error, 1)
			if tc.other != nil {
				go func() { other <- tc.other(a) }()
				time.Sleep(50 * time.Millisecond)
			} else {
				other <- nil
			}
			close(proceed)
			// A deadlock leaves the VMs in use, so the test does not close
			// them.
			for _, step := range []struct {
				what string
				done chan error
			}{{"the call", invoked}, {"Cleanup", cleaned}, {"the other operation", other}} {
				select {
				case err := <-step.done:
					if err != nil && step.what != "the other operation" {
						t.Fatalf("%s: %v", step.what, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%s did not return", step.what)
				}
			}
			if tc.want != nil && !errors.Is(callbackErr, tc.want) {
				t.Fatalf("the callback's call = %v, want %v", callbackErr, tc.want)
			}
			for _, closer := range []interface{ Close() error }{host, ft, exec, b, a} {
				if err := closer.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestNewVMRecordsBuiltInsUnderNamesThatOthersFree checks that a new VM on a
// shared store records the built-in modules that it registers. This is also
// true for a name that a module frees when it closes at the same time. If
// not, a lookup of an unrecorded module can return a view that outlives the
// module.
func TestNewVMRecordsBuiltInsUnderNamesThatOthersFree(t *testing.T) {
	SetLogOff()
	const name = "wasi_snapshot_preview1"
	cfg, err := NewConfig(WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	for i := range 300 {
		store, err := NewStore()
		if err != nil {
			t.Fatal(err)
		}
		wasi, err := NewWASIModule(WASIConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.RegisterImport(store, wasi); err != nil {
			t.Fatal(err)
		}
		var vm *VM
		var vmErr, closeErr error
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			vm, vmErr = NewVM(WithConfig(cfg), WithStore(store))
		})
		wg.Go(func() {
			<-start
			for end := time.Now().Add(time.Duration(i%40) * time.Microsecond); time.Now().Before(end); {
			}
			closeErr = wasi.Close()
		})
		close(start)
		wg.Wait()
		if vmErr != nil || closeErr != nil {
			t.Fatalf("NewVM: %v, Close: %v", vmErr, closeErr)
		}
		// The first lookup can drop the registration of the closed module.
		var mod *Module
		for range 2 {
			if mod, err = store.FindModule(name); err == nil {
				break
			}
		}
		if err := vm.Close(); err != nil {
			t.Fatal(err)
		}
		if mod != nil {
			if _, err := mod.Name(); !errors.Is(err, ErrClosed) {
				t.Fatalf("iteration %d: Name of the WASI module after its VM closed = %v, want ErrClosed", i, err)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStoreAndModuleCloseConcurrently(t *testing.T) {
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()

	for range 32 {
		store, err := NewStore()
		if err != nil {
			t.Fatal(err)
		}
		mod, err := NewModule("module")
		if err != nil {
			store.Close()
			t.Fatal(err)
		}
		if err := exec.RegisterImport(store, mod); err != nil {
			mod.Close()
			store.Close()
			t.Fatal(err)
		}

		ready := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			<-ready
			done <- mod.Close()
		}()
		close(ready)
		if storeErr, modErr := store.Close(), <-done; storeErr != nil || modErr != nil {
			t.Fatalf("close store = %v, close module = %v", storeErr, modErr)
		}
	}
}

// These modules use the table "tab":
//   - tableModule exports the table.
//   - writerModule imports it as "T"."tab" and stores its own function in
//     slot 0.
//   - readerModule also imports it.
var (
	tableModule  = []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x04, 0x04, 0x01, 0x70, 0x00, 0x01, 0x07, 0x07, 0x01, 0x03, 0x74, 0x61, 0x62, 0x01, 0x00}
	writerModule = []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x05, 0x01, 0x60, 0x00, 0x01, 0x7f, 0x02, 0x0b, 0x01, 0x01, 0x54, 0x03, 0x74, 0x61, 0x62, 0x01, 0x70, 0x00, 0x01, 0x03, 0x02, 0x01, 0x00, 0x07, 0x09, 0x01, 0x05, 0x73, 0x65, 0x76, 0x65, 0x6e, 0x00, 0x00, 0x09, 0x07, 0x01, 0x00, 0x41, 0x00, 0x0b, 0x01, 0x00, 0x0a, 0x06, 0x01, 0x04, 0x00, 0x41, 0x07, 0x0b}
	readerModule = []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x05, 0x01, 0x60, 0x00, 0x01, 0x7f, 0x02, 0x0b, 0x01, 0x01, 0x54, 0x03, 0x74, 0x61, 0x62, 0x01, 0x70, 0x00, 0x01, 0x03, 0x02, 0x01, 0x00, 0x07, 0x09, 0x01, 0x05, 0x63, 0x61, 0x6c, 0x6c, 0x30, 0x00, 0x00, 0x0a, 0x09, 0x01, 0x07, 0x00, 0x41, 0x00, 0x11, 0x00, 0x00, 0x0b}
)

func newLinkTest(t *testing.T) (*Executor, func([]byte) *ASTModule) {
	t.Helper()
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exec.Close() })
	loader, err := NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { loader.Close() })
	validator, err := NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { validator.Close() })
	return exec, func(wasm []byte) *ASTModule {
		t.Helper()
		ast, err := loader.ParseBytes(wasm)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ast.Close() })
		if err := validator.Validate(ast); err != nil {
			t.Fatal(err)
		}
		return ast
	}
}

func (m *Module) deletedNatively() bool {
	linkGraph.mu.Lock()
	defer linkGraph.mu.Unlock()
	return m.node.deleted
}

var (
	// startCloseWriterModule imports T.tab and env.close. It stores its own
	// "seven" in slot 0 with an active element segment. Its start function
	// calls env.close.
	startCloseWriterModule = []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x08, 0x02, 0x60, 0x00, 0x01, 0x7f, 0x60, 0x00, 0x00,
		0x02, 0x17, 0x02, 0x01, 0x54, 0x03, 0x74, 0x61, 0x62, 0x01, 0x70, 0x00, 0x01,
		0x03, 0x65, 0x6e, 0x76, 0x05, 0x63, 0x6c, 0x6f, 0x73, 0x65, 0x00, 0x01,
		0x03, 0x03, 0x02, 0x00, 0x01,
		0x07, 0x09, 0x01, 0x05, 0x73, 0x65, 0x76, 0x65, 0x6e, 0x00, 0x01,
		0x08, 0x01, 0x02,
		0x09, 0x07, 0x01, 0x00, 0x41, 0x00, 0x0b, 0x01, 0x01,
		0x0a, 0x0b, 0x02, 0x04, 0x00, 0x41, 0x07, 0x0b, 0x04, 0x00, 0x10, 0x00, 0x0b,
	}
	// qModule exports table T and callT0, which calls T[0].
	qModule = []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x05, 0x01, 0x60,
		0x00, 0x01, 0x7f, 0x03, 0x02, 0x01, 0x00, 0x04, 0x04, 0x01, 0x70, 0x00,
		0x01, 0x07, 0x0e, 0x02, 0x01, 0x54, 0x01, 0x00, 0x06, 0x63, 0x61, 0x6c,
		0x6c, 0x54, 0x30, 0x00, 0x00, 0x0a, 0x09, 0x01, 0x07, 0x00, 0x41, 0x00,
		0x11, 0x00, 0x00, 0x0b,
	}
	// pModule imports Q.T and exports its own table TP. It stores its
	// callTP0, which calls TP[0], in Q.T[0].
	pModule = []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x05, 0x01, 0x60,
		0x00, 0x01, 0x7f, 0x02, 0x09, 0x01, 0x01, 0x51, 0x01, 0x54, 0x01, 0x70,
		0x00, 0x01, 0x03, 0x02, 0x01, 0x00, 0x04, 0x04, 0x01, 0x70, 0x00, 0x01,
		0x07, 0x10, 0x02, 0x02, 0x54, 0x50, 0x01, 0x01, 0x07, 0x63, 0x61, 0x6c,
		0x6c, 0x54, 0x50, 0x30, 0x00, 0x00, 0x09, 0x07, 0x01, 0x00, 0x41, 0x00,
		0x0b, 0x01, 0x00, 0x0a, 0x09, 0x01, 0x07, 0x00, 0x41, 0x00, 0x11, 0x00,
		0x01, 0x0b,
	}
	// nModule imports P.TP and stores seven, which returns 7, in TP[0].
	nModule = []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x05, 0x01, 0x60,
		0x00, 0x01, 0x7f, 0x02, 0x0a, 0x01, 0x01, 0x50, 0x02, 0x54, 0x50, 0x01,
		0x70, 0x00, 0x01, 0x03, 0x02, 0x01, 0x00, 0x07, 0x09, 0x01, 0x05, 0x73,
		0x65, 0x76, 0x65, 0x6e, 0x00, 0x00, 0x09, 0x07, 0x01, 0x00, 0x41, 0x00,
		0x0b, 0x01, 0x00, 0x0a, 0x06, 0x01, 0x04, 0x00, 0x41, 0x07, 0x0b,
	}
	// wModule imports P.TP and exports callTP0, which calls TP[0].
	wModule = []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x05, 0x01, 0x60,
		0x00, 0x01, 0x7f, 0x02, 0x0a, 0x01, 0x01, 0x50, 0x02, 0x54, 0x50, 0x01,
		0x70, 0x00, 0x01, 0x03, 0x02, 0x01, 0x00, 0x07, 0x0b, 0x01, 0x07, 0x63,
		0x61, 0x6c, 0x6c, 0x54, 0x50, 0x30, 0x00, 0x00, 0x0a, 0x09, 0x01, 0x07,
		0x00, 0x41, 0x00, 0x11, 0x00, 0x00, 0x0b,
	}
	// startWriterModule imports P.T and env.h, and stores seven in P.T[0].
	// Its start function calls env.h.
	startWriterModule = []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x02, 0x60,
		0x00, 0x01, 0x7f, 0x60, 0x00, 0x00, 0x02, 0x11, 0x02, 0x01, 0x50, 0x01,
		0x54, 0x01, 0x70, 0x00, 0x01, 0x03, 0x65, 0x6e, 0x76, 0x01, 0x68, 0x00,
		0x01, 0x03, 0x03, 0x02, 0x00, 0x01, 0x07, 0x09, 0x01, 0x05, 0x73, 0x65,
		0x76, 0x65, 0x6e, 0x00, 0x01, 0x08, 0x01, 0x02, 0x09, 0x07, 0x01, 0x00,
		0x41, 0x00, 0x0b, 0x01, 0x01, 0x0a, 0x0b, 0x02, 0x04, 0x00, 0x41, 0x07,
		0x0b, 0x04, 0x00, 0x10, 0x00, 0x0b,
	}
)

// TestModulesThatKeepReferencesToThemselvesAreDeletedOnClose checks a module
// that imports a table, but can put references only into itself. The binding
// deletes such a module natively when it closes, while its provider stays
// open. The registered name of the module then becomes free.
func TestModulesThatKeepReferencesToThemselvesAreDeletedOnClose(t *testing.T) {
	exec, parse := newLinkTest(t)
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	provider, err := exec.Register(store, parse(tableModule), "T")
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	for i := range 3 {
		reader, err := exec.Register(store, parse(readerModule), "reader")
		if err != nil {
			t.Fatalf("registering the reader, round %d: %v", i, err)
		}
		if err := reader.Close(); err != nil || !reader.deletedNatively() {
			t.Fatalf("closing the reader: %v, deleted %v", err, reader.deletedNatively())
		}
	}
	writer, err := exec.Instantiate(store, parse(writerModule))
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil || writer.deletedNatively() {
		t.Fatalf("closing the writer while its provider is open: %v, deleted %v", err, writer.deletedNatively())
	}
}

var (
	// refStoreModule exports store(funcref), which keeps its argument in
	// slot 0 of its own table, and call0() -> i32, which calls slot 0.
	refStoreModule = wmodule(
		wsec(1, wvec(wfunc([]byte{0x70}, nil), wfunc(nil, []byte{0x7f}))...),
		wsec(3, 2, 0, 1),
		wsec(4, wvec([]byte{0x70, 0x00, 0x01})...),
		wsec(7, wvec(append(wname("store"), 0x00, 0), append(wname("call0"), 0x00, 1))...),
		wsec(10, wvec(
			wbody(0x41, 0x00, 0x20, 0x00, 0x26, 0x00), // i32.const 0, local.get 0, table.set 0
			wbody(0x41, 0x00, 0x11, 0x01, 0x00),       // i32.const 0, call_indirect (type 1) 0
		)...),
	)
	// refPasserModule imports env.store(funcref), and its run() passes its
	// own function, which returns 42, to it.
	refPasserModule = wmodule(
		wsec(1, wvec(wfunc([]byte{0x70}, nil), wfunc(nil, []byte{0x7f}), wfunc(nil, nil))...),
		wsec(2, wvec(append(append(wname("env"), wname("store")...), 0x00, 0))...),
		wsec(3, 2, 1, 2),
		wsec(7, wvec(append(wname("run"), 0x00, 2))...),
		wsec(9, wvec([]byte{0x03, 0x00, 0x01, 0x01})...), // declare function 1
		wsec(10, wvec(wbody(0x41, 0x2a), wbody(0xd2, 0x01, 0x10, 0x00))...),
	)
)

// TestModulesThatPassReferencesToTheirProvidersOutliveThem checks a module
// that passes a reference to one of its functions to a function of a guest
// module. The guest module can keep the reference. For this reason, the
// module that passes the reference outlives the guest module, as a writer
// does. A Go host function keeps no such reference.
func TestModulesThatPassReferencesToTheirProvidersOutliveThem(t *testing.T) {
	exec, parse := newLinkTest(t)
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	provider, err := exec.Register(store, parse(refStoreModule), "env")
	if err != nil {
		t.Fatal(err)
	}
	passer, err := exec.Instantiate(store, parse(refPasserModule))
	if err != nil {
		t.Fatal(err)
	}
	run, err := passer.FindFunction("run")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.Invoke(run); err != nil {
		t.Fatal(err)
	}
	if err := passer.Close(); err != nil || passer.deletedNatively() {
		t.Fatalf("closing the module whose function the provider keeps: %v, deleted %v", err, passer.deletedNatively())
	}
	if got := callI32(t, exec, provider, "call0"); got != 42 {
		t.Fatalf("call0 = %d, want 42", got)
	}
	if err := provider.Close(); err != nil || !passer.deletedNatively() {
		t.Fatalf("closing the provider: %v, the other module deleted %v", err, passer.deletedNatively())
	}

	hostStore, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer hostStore.Close()
	ft, err := NewFunctionType([]ValType{ValTypeFuncRef()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	var kept Value
	keep, err := NewFunction(ft, func(_ *CallFrame, args []Value) ([]Value, error) {
		kept = args[0]
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	if err := env.AddFunction("store", keep); err != nil {
		t.Fatal(err)
	}
	if err := exec.RegisterImport(hostStore, env); err != nil {
		t.Fatal(err)
	}
	passer, err = exec.Instantiate(hostStore, parse(refPasserModule))
	if err != nil {
		t.Fatal(err)
	}
	if run, err = passer.FindFunction("run"); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.Invoke(run); err != nil {
		t.Fatal(err)
	}
	if err := passer.Close(); err != nil || !passer.deletedNatively() {
		t.Fatalf("closing the module whose function only Go code kept: %v, deleted %v", err, passer.deletedNatively())
	}
	if _, err := kept.FuncRef(); !errors.Is(err, ErrClosed) {
		t.Fatalf("the function that Go code kept after its call = %v, want ErrClosed", err)
	}
}

func callI32(t *testing.T, exec *Executor, mod *Module, name string) int32 {
	t.Helper()
	fn, err := mod.FindFunction(name)
	if err != nil {
		t.Fatal(err)
	}
	got, err := exec.Invoke(fn)
	if err != nil {
		t.Fatal(err)
	}
	return got[0].MustGet[int32]()
}

func newCallbackModule(t *testing.T, name string, fn func()) *Module {
	t.Helper()
	ft, err := NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	host, err := NewFunction(ft, func(*CallFrame, []Value) ([]Value, error) {
		fn()
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { env.Close() })
	if err := env.AddFunction(name, host); err != nil {
		t.Fatal(err)
	}
	return env
}

// TestWriterLinksToAProviderClosedDuringItsInstantiation checks a writer
// whose start function closes the module that it imported a table from. The
// writer then still joins the group of that module.
func TestWriterLinksToAProviderClosedDuringItsInstantiation(t *testing.T) {
	exec, parse := newLinkTest(t)
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	provider, err := exec.Register(store, parse(tableModule), "T")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := exec.Instantiate(store, parse(readerModule))
	if err != nil {
		t.Fatal(err)
	}
	var closeErr error
	if err := exec.RegisterImport(store, newCallbackModule(t, "close", func() { closeErr = provider.Close() })); err != nil {
		t.Fatal(err)
	}
	writer, err := exec.Instantiate(store, parse(startCloseWriterModule))
	if err != nil || closeErr != nil {
		t.Fatalf("Instantiate = %v, provider Close from the start function = %v", err, closeErr)
	}
	if err := writer.Close(); err != nil || writer.deletedNatively() {
		t.Fatalf("closing the writer while the reader is open: %v, deleted %v", err, writer.deletedNatively())
	}
	if got := callI32(t, exec, reader, "call0"); got != 7 {
		t.Fatalf("call0 = %d", got)
	}
	if err := reader.Close(); err != nil || !writer.deletedNatively() {
		t.Fatalf("closing the reader: %v, writer deleted %v", err, writer.deletedNatively())
	}
}

// TestWriterWaitsForTheModulesThatReachItTransitively checks that N outlives
// Q, although P and N closed first. The table of Q holds a function of P,
// which calls through the table of P. N stored its function in that table.
func TestWriterWaitsForTheModulesThatReachItTransitively(t *testing.T) {
	exec, parse := newLinkTest(t)
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q, err := exec.Register(store, parse(qModule), "Q")
	if err != nil {
		t.Fatal(err)
	}
	p, err := exec.Register(store, parse(pModule), "P")
	if err != nil {
		t.Fatal(err)
	}
	n, err := exec.Instantiate(store, parse(nModule))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if p.deletedNatively() || n.deletedNatively() {
		t.Fatalf("deleted while Q is open: P %v, N %v", p.deletedNatively(), n.deletedNatively())
	}
	if got := callI32(t, exec, q, "callT0"); got != 7 {
		t.Fatalf("callT0 = %d", got)
	}
	if err := q.Close(); err != nil || !p.deletedNatively() || !n.deletedNatively() {
		t.Fatalf("closing Q: %v, deleted: P %v, N %v", err, p.deletedNatively(), n.deletedNatively())
	}
}

// TestWriterLinksToAClosedProviderThatIsStillRegistered checks that N joins
// the modules that can reach the table of P. P is closed but alive natively,
// so N can still import its table.
func TestWriterLinksToAClosedProviderThatIsStillRegistered(t *testing.T) {
	exec, parse := newLinkTest(t)
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q, err := exec.Register(store, parse(qModule), "Q")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	p, err := exec.Register(store, parse(pModule), "P")
	if err != nil {
		t.Fatal(err)
	}
	w, err := exec.Instantiate(store, parse(wModule))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	n, err := exec.Instantiate(store, parse(nModule))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil || n.deletedNatively() {
		t.Fatalf("closing N while W is open: %v, deleted %v", err, n.deletedNatively())
	}
	if got := callI32(t, exec, w, "callTP0"); got != 7 {
		t.Fatalf("callTP0 = %d", got)
	}
}

// TestWriterLinksAlthoughItsASTClosesDuringInstantiation checks a new module
// whose AST closes while its start function runs. The links of a new module
// come from its AST.
func TestWriterLinksAlthoughItsASTClosesDuringInstantiation(t *testing.T) {
	exec, parse := newLinkTest(t)
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	p, err := exec.Register(store, parse(qModule), "P")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ast := parse(startWriterModule)
	closed := make(chan error, 1)
	env := newCallbackModule(t, "h", func() {
		go func() { closed <- ast.Close() }()
		// Wait until the AST starts to close.
		for {
			if _, err := ast.Imports(); err != nil {
				return
			}
		}
	})
	if err := exec.RegisterImport(store, env); err != nil {
		t.Fatal(err)
	}
	writer, err := exec.Instantiate(store, ast)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil || writer.deletedNatively() {
		t.Fatalf("closing the writer while P is open: %v, deleted %v", err, writer.deletedNatively())
	}
	if got := callI32(t, exec, p, "callT0"); got != 7 {
		t.Fatalf("callT0 = %d", got)
	}
}

func TestClosedWriterIsDeletedOnceItsGroupCloses(t *testing.T) {
	exec, parse := newLinkTest(t)
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	provider, err := exec.Register(store, parse(tableModule), "T")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := exec.Instantiate(store, parse(writerModule))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := exec.Instantiate(store, parse(readerModule))
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil || writer.deletedNatively() {
		t.Fatalf("closing the writer while T and the reader are open: %v, deleted %v", err, writer.deletedNatively())
	}
	if err := provider.Close(); err != nil || writer.deletedNatively() {
		t.Fatalf("closing T while the reader is open: %v, writer deleted %v", err, writer.deletedNatively())
	}
	if err := reader.Close(); err != nil || !writer.deletedNatively() {
		t.Fatalf("closing the reader: %v, writer deleted %v", err, writer.deletedNatively())
	}
}

func TestCollectedProviderClosesItsGroup(t *testing.T) {
	exec, parse := newLinkTest(t)
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.Register(store, parse(tableModule), "T"); err != nil {
		store.Close()
		t.Fatal(err)
	}
	writer, err := exec.Instantiate(store, parse(writerModule))
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil || writer.deletedNatively() {
		t.Fatalf("closing the writer while T is open: %v, deleted %v", err, writer.deletedNatively())
	}
	// store.Close drops the registration of T, the last reference to T.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		runtime.GC()
		if writer.deletedNatively() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the writer was not deleted after T was collected")
}

// TestCollectedVMClosesItsGroups checks a VM that the GC collects without
// Close. Such a VM closes the views of its registered modules. For this
// reason, the binding deletes a closed module that imported from one of them.
func TestCollectedVMClosesItsGroups(t *testing.T) {
	exec, parse := newLinkTest(t)
	writer := func() *Module {
		vm, err := NewVM()
		if err != nil {
			t.Fatal(err)
		}
		if err := vm.RegisterBytes("T", tableModule); err != nil {
			t.Fatal(err)
		}
		store, err := vm.Store()
		if err != nil {
			t.Fatal(err)
		}
		writer, err := exec.Instantiate(store, parse(writerModule))
		if err != nil {
			t.Fatal(err)
		}
		return writer
	}()
	if err := writer.Close(); err != nil || writer.deletedNatively() {
		t.Fatalf("closing the writer while T is open: %v, deleted %v", err, writer.deletedNatively())
	}
	for range 50 {
		runtime.GC()
		if writer.deletedNatively() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the writer was not deleted after its VM was collected")
}

// TestRegisterImportKeepsVMModuleAlive checks that a module of a VM keeps the
// VM alive after its registration into another store. A store keeps every
// module that it holds alive while the module stays registered.
func TestRegisterImportKeepsVMModuleAlive(t *testing.T) {
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	for _, register := range []struct {
		name string
		fn   func(*Store, *Module) error
	}{
		{"RegisterImport", func(s *Store, m *Module) error { return exec.RegisterImport(s, m) }},
		{"RegisterImportWithAlias", func(s *Store, m *Module) error { return exec.RegisterImportWithAlias(s, m, "lib") }},
	} {
		t.Run(register.name, func(t *testing.T) {
			store, err := NewStore()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			func() {
				vm, err := NewVM()
				if err != nil {
					t.Fatal(err)
				}
				if err := vm.RegisterBytes("lib", tableModule); err != nil {
					t.Fatal(err)
				}
				mod, err := vm.RegisteredModule("lib")
				if err != nil {
					t.Fatal(err)
				}
				if err := register.fn(store, mod); err != nil {
					t.Fatal(err)
				}
			}()
			for range 20 {
				runtime.GC()
				time.Sleep(5 * time.Millisecond)
			}
			names, err := store.ModuleNames()
			if err != nil || !slices.Equal(names, []string{"lib"}) {
				t.Fatalf("ModuleNames after the VM became unreachable = %v, %v; want [lib]", names, err)
			}
		})
	}
}

// TestRegisterImportInOwnStoreDoesNotPinVM checks that a registration in a
// VM's own store does not keep the VM alive. The VM retains that store. For
// this reason, if the registration keeps the VM alive, the GC never collects
// the VM.
func TestRegisterImportInOwnStoreDoesNotPinVM(t *testing.T) {
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	collected := func() weak.Pointer[VM] {
		vm, err := NewVM()
		if err != nil {
			t.Fatal(err)
		}
		if err := vm.RegisterBytes("lib", tableModule); err != nil {
			t.Fatal(err)
		}
		mod, err := vm.RegisteredModule("lib")
		if err != nil {
			t.Fatal(err)
		}
		store, err := vm.Store()
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.RegisterImportWithAlias(store, mod, "alias"); err != nil {
			t.Fatal(err)
		}
		return weak.Make(vm)
	}()
	for range 50 {
		runtime.GC()
		if collected.Value() == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the VM was not collected")
}

// refProvider gives its function refStore to other modules. refStore keeps
// the function reference that it receives in the table of refProvider, where
// call0 calls it.
var (
	refSinkType = wfunc([]byte{0x70}, nil)
	refI32Type  = wfunc(nil, []byte{0x7f})
	refGetType  = wfunc(nil, []byte{0x70})
	refVoidType = wfunc(nil, nil)
	// refProvider exports these items:
	//   - call0
	//   - get, which returns refStore
	//   - the immutable global g, which holds refStore
	refProvider = wmodule(
		wsec(1, wvec(refSinkType, refI32Type, refGetType)...),
		wsec(3, wvec([]byte{0}, []byte{1}, []byte{2})...),
		wsec(4, wvec([]byte{0x70, 0x00, 0x01})...),
		wsec(6, wvec([]byte{0x70, 0x00, 0xd2, 0x00, 0x0b})...),
		wsec(7, wvec(append(wname("call0"), 0x00, 0x01), append(wname("get"), 0x00, 0x02), append(wname("g"), 0x03, 0x00))...),
		wsec(10, wvec(
			wbody(0x41, 0x00, 0x20, 0x00, 0x26, 0x00), // table.set 0 (i32.const 0) (local.get 0)
			wbody(0x41, 0x00, 0x11, 0x01, 0x00),       // call_indirect (type 1) (i32.const 0)
			wbody(0xd2, 0x00),                         // ref.func 0
		)...),
	)
	// refTable exports a table, which it does not use.
	refTable = wmodule(
		wsec(4, wvec([]byte{0x70, 0x00, 0x01})...),
		wsec(7, wvec(append(wname("tab"), 0x01, 0x00))...),
	)
)

// refCaller imports a function reference of P through imp. Its function run
// gets the reference with load and puts it into the table with index table.
// Then run calls it with its own function seven as the argument.
func refCaller(imp []byte, load []byte, table byte, seven byte) []byte {
	run := append(append([]byte{0x41, 0x00}, load...), 0x26, table, 0xd2, seven, 0x41, 0x00, 0x11, 0x00, table)
	return wmodule(
		wsec(1, wvec(refSinkType, refI32Type, refVoidType, refGetType)...),
		wsec(2, imp...),
		wsec(3, wvec([]byte{1}, []byte{2})...),
		wsec(4, wvec([]byte{0x70, 0x00, 0x01})...),
		wsec(7, wvec(append(wname("run"), 0x00, seven+1))...),
		wsec(9, wvec([]byte{0x03, 0x00, 0x01, seven})...),
		wsec(10, wvec(wbody(0x41, 0x07), wbody(run...))...),
	)
}

// TestWriterGetsFunctionsOfTheProviderAsValues checks a module that gets
// function references from a provider as values. It gets them from an
// immutable global, or as results of a function. Through them, the module
// can pass its references to code of the provider. It is then a writer of
// the provider.
func TestWriterGetsFunctionsOfTheProviderAsValues(t *testing.T) {
	globalImport := append(append(wname("P"), wname("g")...), 0x03, 0x70, 0x00)
	getImport := append(append(wname("P"), wname("get")...), 0x00, 0x03)
	tableImport := append(append(wname("X"), wname("tab")...), 0x01, 0x70, 0x00, 0x01)
	for name, wasm := range map[string][]byte{
		"from a global":           refCaller(wvec(globalImport), []byte{0x23, 0x00}, 0, 0),
		"as a result":             refCaller(wvec(getImport), []byte{0x10, 0x00}, 0, 1),
		"beside another provider": refCaller(wvec(tableImport, globalImport), []byte{0x23, 0x00}, 1, 0),
	} {
		t.Run(name, func(t *testing.T) {
			exec, parse := newLinkTest(t)
			store, err := NewStore()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			x, err := exec.Register(store, parse(refTable), "X")
			if err != nil {
				t.Fatal(err)
			}
			defer x.Close()
			p, err := exec.Register(store, parse(refProvider), "P")
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			m, err := exec.Instantiate(store, parse(wasm))
			if err != nil {
				t.Fatal(err)
			}
			run, err := m.FindFunction("run")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := exec.Invoke(run); err != nil {
				t.Fatal(err)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}
			if err := x.Close(); err != nil {
				t.Fatal(err)
			}
			if m.deletedNatively() {
				t.Fatal("deleted while P keeps a reference to its function")
			}
			if got := callI32(t, exec, p, "call0"); got != 7 {
				t.Fatalf("call0 = %d", got)
			}
			if err := p.Close(); err != nil || !m.deletedNatively() {
				t.Fatalf("closing P: %v, deleted: %v", err, m.deletedNatively())
			}
		})
	}
}

var (
	// qStoreModule exports qstore, which keeps its argument in slot 0 of the
	// table of the module, and call0, which calls that slot.
	qStoreModule = wmodule(
		wsec(1, wvec(refSinkType, refI32Type)...),
		wsec(3, wvec([]byte{0}, []byte{1})...),
		wsec(4, wvec([]byte{0x70, 0x00, 0x01})...),
		wsec(7, wvec(append(wname("qstore"), 0x00, 0x00), append(wname("call0"), 0x00, 0x01))...),
		wsec(10, wvec(wbody(0x41, 0x00, 0x20, 0x00, 0x26, 0x00), wbody(0x41, 0x00, 0x11, 0x01, 0x00))...),
	)
	// handOnModule imports Q.qstore and places it in slot 0 of the table
	// that it exports, with an element segment.
	handOnModule = wmodule(
		wsec(1, wvec(refSinkType)...),
		wsec(2, wvec(append(append(wname("Q"), wname("qstore")...), 0x00, 0x00))...),
		wsec(4, wvec([]byte{0x70, 0x00, 0x01})...),
		wsec(7, wvec(append(wname("tab"), 0x01, 0x00))...),
		wsec(9, wvec([]byte{0x00, 0x41, 0x00, 0x0b, 0x01, 0x00})...),
	)
	// passOnModule imports P.tab and calls slot 0 with its own seven.
	passOnModule = wmodule(
		wsec(1, wvec(refSinkType, refI32Type, refVoidType)...),
		wsec(2, wvec(append(append(wname("P"), wname("tab")...), 0x01, 0x70, 0x00, 0x01))...),
		wsec(3, wvec([]byte{1}, []byte{2})...),
		wsec(7, wvec(append(wname("run"), 0x00, 0x01))...),
		wsec(9, wvec([]byte{0x03, 0x00, 0x01, 0x00})...),
		wsec(10, wvec(wbody(0x41, 0x07), wbody(0xd2, 0x00, 0x41, 0x00, 0x11, 0x00, 0x00))...),
	)
)

// TestWriterHandsOnAFunctionThatItImports checks a module that passes a
// function that it imports to other modules, here in a table that it exports.
// Such a module is a writer of the module of the function. The reason is that
// other modules can pass their references to the function through it.
func TestWriterHandsOnAFunctionThatItImports(t *testing.T) {
	exec, parse := newLinkTest(t)
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q, err := exec.Register(store, parse(qStoreModule), "Q")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	p, err := exec.Register(store, parse(handOnModule), "P")
	if err != nil {
		t.Fatal(err)
	}
	m, err := exec.Instantiate(store, parse(passOnModule))
	if err != nil {
		t.Fatal(err)
	}
	run, err := m.FindFunction("run")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.Invoke(run); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if m.deletedNatively() || p.deletedNatively() {
		t.Fatalf("deleted while Q keeps a reference: M %v, P %v", m.deletedNatively(), p.deletedNatively())
	}
	if got := callI32(t, exec, q, "call0"); got != 7 {
		t.Fatalf("call0 = %d", got)
	}
	if err := q.Close(); err != nil || !m.deletedNatively() || !p.deletedNatively() {
		t.Fatalf("closing Q: %v, deleted: M %v, P %v", err, m.deletedNatively(), p.deletedNatively())
	}
}

// TestInstantiationLinksToAModuleRegisteredMeanwhile checks an instantiation
// that imports from a module that another goroutine registers meanwhile. The
// instantiation must link to that module. For this reason, the binding
// records each registration in the instantiation slot of the store. The
// instantiation holds that slot while it reads its providers.
//
// The writer stores its own function in the table of T. For this reason,
// Close must not delete the writer natively while T is open.
func TestInstantiationLinksToAModuleRegisteredMeanwhile(t *testing.T) {
	writer := wmodule(
		wsec(1, wvec(refI32Type)...),
		wsec(2, wvec(append(append(wname("T"), wname("tab")...), 0x01, 0x70, 0x00, 0x01))...),
		wsec(3, wvec([]byte{0})...),
		wsec(9, wvec([]byte{0x00, 0x41, 0x00, 0x0b, 0x01, 0x00})...),
		wsec(10, wvec(wbody(0x41, 0x07))...),
	)
	newHostT := func(t *testing.T) *Module {
		t.Helper()
		mod, err := NewModule("T")
		if err != nil {
			t.Fatal(err)
		}
		tt, err := NewTableType(ValTypeFuncRef(), NewLimits(1))
		if err != nil {
			t.Fatal(err)
		}
		defer tt.Close()
		tab, err := NewTable(tt)
		if err != nil {
			t.Fatal(err)
		}
		if err := mod.AddTable("tab", tab); err != nil {
			t.Fatal(err)
		}
		return mod
	}
	for _, kind := range []string{"Executor.Register", "Executor.RegisterImport", "VM.RegisterModule"} {
		t.Run(kind, func(t *testing.T) {
			exec, parse := newLinkTest(t)
			ast, provider := parse(writer), parse(refTable)
			deadline := time.Now().Add(300 * time.Millisecond)
			for round := 0; time.Now().Before(deadline); round++ {
				vm, err := NewVM()
				if err != nil {
					t.Fatal(err)
				}
				store, err := vm.Store()
				if err != nil {
					t.Fatal(err)
				}
				var registered *Module
				if kind != "Executor.Register" {
					registered = newHostT(t)
				}
				done := make(chan error, 1)
				go func() {
					var err error
					switch kind {
					case "Executor.Register":
						registered, err = exec.Register(store, provider, "T")
					case "Executor.RegisterImport":
						err = exec.RegisterImport(store, registered)
					default:
						err = vm.RegisterModule(registered)
					}
					done <- err
				}()
				var w *Module
				for w == nil {
					w, _ = exec.Instantiate(store, ast)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if w.deletedNatively() {
					t.Fatalf("round %d: the writer was deleted while T is open", round)
				}
				vm.Close()
				registered.Close()
			}
		})
	}
}

// TestDeletingTheWASIModuleOfAVMForgetsIt checks DeleteRegisteredModule for a
// VM's own WASI module, which it deletes under its name. The binding first
// forgets that the module is a WASI module, as Cleanup does. The reason is
// that a new module can take its address.
func TestDeletingTheWASIModuleOfAVMForgetsIt(t *testing.T) {
	cfg, err := NewConfig(WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := NewVM(WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		t.Fatal(err)
	}
	wasi := vmWASIModule(ptr)
	vm.h.releaseRLock()
	if wasi == nil || !isWASIModule(wasi) {
		t.Fatal("the VM has no WASI module that the binding knows")
	}
	if err := vm.DeleteRegisteredModule("wasi_snapshot_preview1"); err != nil {
		t.Fatal(err)
	}
	if isWASIModule(wasi) {
		t.Fatal("the binding still counts the deleted WASI module as one")
	}
}

// TestDeletingAnUnregisteredWASIModuleOfAVMForgetsIt checks the WASI module
// of a VM that the store does not hold. Native code deletes the WASI module of
// a VM under its name, unless the VM registered a module of its own under the
// name. This is also true when the store does not hold the WASI module. That
// occurs if another VM registered its own WASI module first, or unregistered
// the WASI module of the VM. The binding forgets the module too.
func TestDeletingAnUnregisteredWASIModuleOfAVMForgetsIt(t *testing.T) {
	SetLogOff()
	const name = "wasi_snapshot_preview1"
	cfg, err := NewConfig(WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	newVM := func(opts ...VMOption) *VM {
		vm, err := NewVM(append(opts, WithConfig(cfg))...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { vm.Close() })
		return vm
	}
	first := newVM()
	store, err := first.Store()
	if err != nil {
		t.Fatal(err)
	}
	second := newVM(WithStore(store))
	ptr, err := first.h.acquireRLock()
	if err != nil {
		t.Fatal(err)
	}
	firstWASI := vmWASIModule(ptr)
	first.h.releaseRLock()
	if ptr, err = second.h.acquireRLock(); err != nil {
		t.Fatal(err)
	}
	secondWASI := vmWASIModule(ptr)
	second.h.releaseRLock()
	// The store holds the WASI module of first. The deletion deletes the
	// WASI module of second, and unregisters that of first.
	if err := second.DeleteRegisteredModule(name); err != nil {
		t.Fatal(err)
	}
	if hasWASIModule(t, second, secondWASI) {
		t.Fatal("second still has its WASI module")
	}
	if isWASIModule(secondWASI) {
		t.Error("the binding still counts the deleted WASI module of second as one")
	}
	// The registration deletes the unregistered WASI module of first.
	if err := first.RegisterBytes(name, noopModule()); err != nil {
		t.Fatal(err)
	}
	if hasWASIModule(t, first, firstWASI) {
		t.Fatal("first still has its WASI module")
	}
	if isWASIModule(firstWASI) {
		t.Error("the binding still counts the deleted WASI module of first as one")
	}

	// A module that the VM registered under the name is the one that native
	// code deletes, with or without the WASI module in the store.
	shared, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shared.Close() })
	third := newVM(WithStore(shared))
	fourth := newVM(WithStore(shared))
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
	if ptr, err = fourth.h.acquireRLock(); err != nil {
		t.Fatal(err)
	}
	fourthWASI := vmWASIModule(ptr)
	fourth.h.releaseRLock()
	if err := fourth.RegisterBytes(name, noopModule()); err != nil {
		t.Fatal(err)
	}
	if err := fourth.DeleteRegisteredModule(name); err != nil {
		t.Fatal(err)
	}
	if !hasWASIModule(t, fourth, fourthWASI) || !isWASIModule(fourthWASI) {
		t.Error("deleting the module that the VM registered under the name forgot its WASI module")
	}
}

// hasWASIModule reports whether wasi is the WASI module of vm.
func hasWASIModule[P comparable](t *testing.T, vm *VM, wasi P) bool {
	t.Helper()
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.h.releaseRLock()
	return any(vmWASIModule(ptr)) == any(wasi)
}

// TestViewsOfAnImportModuleCloseWithIt checks the views of a VM's own import
// module that its store did not hold under its name. These views close
// whenever native code deletes the module. This is also true after the VM
// registered the module under its name. That registration gives later views
// another lifetime.
func TestViewsOfAnImportModuleCloseWithIt(t *testing.T) {
	SetLogOff()
	const name = "wasi_snapshot_preview1"
	cfg, err := NewConfig(WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	for how, deleteIt := range map[string]func(vm *VM, store *Store) error{
		"DeleteRegisteredModule": func(vm *VM, _ *Store) error { return vm.DeleteRegisteredModule(name) },
		"a registration under the name of an unregistered module": func(vm *VM, store *Store) error {
			other, err := NewVM(WithStore(store))
			if err != nil {
				return err
			}
			defer other.Close()
			if err := other.Cleanup(); err != nil {
				return err
			}
			return vm.RegisterBytes(name, noopModule())
		},
	} {
		t.Run(how, func(t *testing.T) {
			store, err := NewStore()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			first, err := NewVM(WithConfig(cfg), WithStore(store))
			if err != nil {
				t.Fatal(err)
			}
			vm, err := NewVM(WithConfig(cfg), WithStore(store))
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			unregistered, err := vm.WASIModule()
			if err != nil {
				t.Fatal(err)
			}
			if err := vm.RegisterModule(unregistered); err != nil {
				t.Fatal(err)
			}
			registered, err := vm.WASIModule()
			if err != nil {
				t.Fatal(err)
			}
			if err := deleteIt(vm, store); err != nil {
				t.Fatal(err)
			}
			for view, mod := range map[string]*Module{"before": unregistered, "after": registered} {
				if !mod.h.view.isClosed() {
					t.Errorf("the view of the WASI module from %s its registration stays open after native code deleted it", view)
				}
			}
		})
	}
	// A VM that registers its own import module again, after another VM
	// unregistered it, keeps the module. If not, native code deletes the
	// module by the name.
	t.Run("RegisterModule of the module again", func(t *testing.T) {
		store, err := NewStore()
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		first, err := NewVM(WithConfig(cfg), WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		// If a registration waits for itself, a deferred Close also waits.
		vm, err := NewVM(WithConfig(cfg), WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		wasi, err := vm.WASIModule()
		if err != nil {
			t.Fatal(err)
		}
		if err := vm.RegisterModule(wasi); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.WASIModule(); err != nil {
			t.Fatal(err)
		}
		other, err := NewVM(WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		if err := other.Cleanup(); err != nil {
			t.Fatal(err)
		}
		registered := make(chan error, 1)
		go func() { registered <- vm.RegisterModule(wasi) }()
		select {
		case err := <-registered:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("registering the module again waits for itself")
		}
		if got, err := wasi.Name(); err != nil || got != name {
			t.Errorf("Name of the registered WASI module = %q, %v", got, err)
		}
		if err := vm.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// TestInstantiationsDoNotLinkToProvidersThatCloseMeanwhile checks a provider
// that closes, or that its VM unregisters. Such a provider frees the writers
// that only it reached. An instantiation that links to the provider
// meanwhile, before the binding sees its hold, must not reach them. For this
// reason, the binding deletes the provider natively, which unregisters it,
// before it frees them.
func TestInstantiationsDoNotLinkToProvidersThatCloseMeanwhile(t *testing.T) {
	SetLogOff()
	setLinkClosed := func(f func()) {
		linkGraph.mu.Lock()
		defer linkGraph.mu.Unlock()
		linkClosed = f
	}
	defer setLinkClosed(func() {})
	for name, setup := range map[string]func(t *testing.T, exec *Executor, parse func([]byte) *ASTModule) (*Store, func() error){
		"Module.Close": func(t *testing.T, exec *Executor, parse func([]byte) *ASTModule) (*Store, func() error) {
			store, err := NewStore()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			provider, err := exec.Register(store, parse(tableModule), "T")
			if err != nil {
				t.Fatal(err)
			}
			return store, provider.Close
		},
		"VM.DeleteRegisteredModule": func(t *testing.T, exec *Executor, parse func([]byte) *ASTModule) (*Store, func() error) {
			vm, err := NewVM()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { vm.Close() })
			if err := vm.RegisterBytes("T", tableModule); err != nil {
				t.Fatal(err)
			}
			store, err := vm.Store()
			if err != nil {
				t.Fatal(err)
			}
			return store, func() error { return vm.DeleteRegisteredModule("T") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			exec, parse := newLinkTest(t)
			store, closeProvider := setup(t, exec, parse)
			writer, err := exec.Instantiate(store, parse(writerModule))
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil || writer.deletedNatively() {
				t.Fatalf("closing the writer while the provider is open: %v, deleted %v", err, writer.deletedNatively())
			}
			readerAST := parse(readerModule)
			var reader *Module
			var linkErr error
			setLinkClosed(sync.OnceFunc(func() { reader, linkErr = exec.Instantiate(store, readerAST) }))
			if err := closeProvider(); err != nil {
				t.Fatal(err)
			}
			setLinkClosed(func() {})
			if linkErr != nil {
				return // the provider was gone already
			}
			defer reader.Close()
			if writer.deletedNatively() {
				t.Fatal("the writer was freed while a reader that reaches it is open")
			}
			if got := callI32(t, exec, reader, "call0"); got != 7 {
				t.Fatalf("call0 = %d", got)
			}
		})
	}
}
