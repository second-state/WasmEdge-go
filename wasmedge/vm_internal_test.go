package wasmedge

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// TestCallbacksDoNotWaitForCallsThatStartAsTheyCloseModules checks a host
// callback that does one of these operations on a VM:
//   - Close
//   - Cleanup
//   - the deletion of one of its modules
//
// The callback does not wait for the calls that use the modules, because its
// own caller can be one of them. A call that starts to use one of the modules
// while the callback closes them fails instead.
func TestCallbacksDoNotWaitForCallsThatStartAsTheyCloseModules(t *testing.T) {
	SetLogOff()
	const funcref = 0x70
	// "ref" returns a reference to "f".
	module := wmodule(
		wsec(1, wvec(wfunc(nil, nil), wfunc(nil, []byte{funcref}))...),
		wsec(3, wvec([]byte{0}, []byte{1})...),
		wsec(7, wvec(append(wname("f"), 0x00, 0x00), append(wname("ref"), 0x00, 0x01))...),
		wsec(10, wvec(wbody(), wbody(0xd2, 0x00))...), // ref.func 0
	)
	holdType, err := NewFunctionType([]ValType{ValTypeFuncRef()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holdType.Close()
	voidType, err := NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer voidType.Close()
	defer func(original func()) { closingViews = original }(closingViews)
	registered := func(t *testing.T, vm *VM) ([]Value, error) {
		if err := vm.RegisterBytes("m", module); err != nil {
			return nil, err
		}
		return vm.ExecuteRegistered("m", "ref")
	}
	for name, tc := range map[string]struct {
		// ref returns a reference to a function of a module of vm.
		ref func(t *testing.T, vm *VM) ([]Value, error)
		op  func(vm *VM) error
	}{
		"Close": {
			func(_ *testing.T, vm *VM) ([]Value, error) { return vm.RunBytes(module, "ref") },
			(*VM).Close,
		},
		"Cleanup": {
			func(_ *testing.T, vm *VM) ([]Value, error) { return vm.RunBytes(module, "ref") },
			(*VM).Cleanup,
		},
		"DeleteRegisteredModule": {
			registered,
			func(vm *VM) error { return vm.DeleteRegisteredModule("m") },
		},
		// The VM deletes its module that another VM unregistered first.
		"RegisterBytes under the name of an unregistered module": {
			func(t *testing.T, vm *VM) ([]Value, error) {
				ref, err := registered(t, vm)
				if err != nil {
					return nil, err
				}
				store, err := vm.Store()
				if err != nil {
					return nil, err
				}
				other, err := NewVM(WithStore(store))
				if err != nil {
					return nil, err
				}
				t.Cleanup(func() { other.Close() })
				return ref, other.DeleteRegisteredModule("m")
			},
			func(vm *VM) error { return vm.RegisterBytes("m", module) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			vm, err := NewVM()
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			ref, err := tc.ref(t, vm)
			if err != nil {
				t.Fatal(err)
			}
			// hold uses the module of its argument while it runs.
			held, release := make(chan struct{}), make(chan struct{})
			hold, err := NewFunction(holdType, func(*CallFrame, []Value) ([]Value, error) {
				close(held)
				<-release
				return nil, nil
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer hold.Close()
			other, err := NewExecutor()
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			held2 := make(chan error, 1)
			closingViews = func() {
				// The call starts on another goroutine as the callback
				// closes the modules.
				go func() {
					_, err := other.Invoke(hold, ref[0])
					held2 <- err
				}()
				select {
				case <-held:
				case err := <-held2:
					held2 <- err
				}
			}
			defer func() { closingViews = func() {} }()
			var opErr error
			var took time.Duration
			op, err := NewFunction(voidType, func(*CallFrame, []Value) ([]Value, error) {
				start := time.Now()
				opErr = tc.op(vm)
				took = time.Since(start)
				return nil, nil
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer op.Close()
			caller, err := NewExecutor()
			if err != nil {
				t.Fatal(err)
			}
			defer caller.Close()
			timer := time.AfterFunc(2*time.Second, func() { close(release) })
			if _, err := caller.Invoke(op); err != nil {
				t.Fatal(err)
			}
			closingViews = func() {}
			if timer.Stop() {
				close(release)
			}
			if err := <-held2; !errors.Is(err, ErrResourceInUse) && !errors.Is(err, ErrClosed) {
				t.Errorf("a call that starts to use the module as %s closes it = %v, want ErrResourceInUse or ErrClosed", name, err)
			}
			if opErr != nil || took > time.Second {
				t.Errorf("%s in a callback = %v after %v, want nil at once", name, opErr, took)
			}
		})
	}
}

// TestExecuteRegisteredContextStopsWaitingForBuiltIns checks that
// ExecuteRegisteredContext ends its wait for a new VM of its store to add its
// modules when ctx is done. It does not wait while it holds its executor.
func TestExecuteRegisteredContextStopsWaitingForBuiltIns(t *testing.T) {
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	vm, err := NewVM(WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	// A new VM of the store adds its modules meanwhile.
	end, err := vm.storeRegistrations.beginAddingBuiltIns()
	if err != nil {
		t.Fatal(err)
	}
	end = sync.OnceFunc(end)
	defer end()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := vm.ExecuteRegisteredContext(ctx, "nosuch", "f")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ExecuteRegisteredContext = %v, want its deadline", err)
		}
	case <-time.After(3 * time.Second):
		end()
		<-done
		t.Fatal("ExecuteRegisteredContext waited for the modules of a new VM after its deadline")
	}
}

// TestExecuteRegisteredContextOfAClosedVMDoesNotWait checks that
// ExecuteRegisteredContext of a closed VM returns ErrClosed at once. It does
// not wait first for a new VM of its store to add its modules.
func TestExecuteRegisteredContextOfAClosedVMDoesNotWait(t *testing.T) {
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	vm, err := NewVM(WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	end, err := store.registration.beginAddingBuiltIns()
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := vm.ExecuteRegisteredContext(ctx, "nosuch", "f"); !errors.Is(err, ErrClosed) {
		t.Fatalf("ExecuteRegisteredContext of a closed VM = %v, want ErrClosed", err)
	}
}

// TestIsolatedVMsRefusePluginModulesWithReferenceFunctions checks that a VM
// that keeps its modules to itself refuses some plugin modules. Such a module
// has a function that takes or returns a reference. The plugin can keep a
// reference to a function of the VM and call it later through another
// executor. In place of such a plugin, the test uses a host module of Go
// functions. The test marks that module as not a module of Go functions.
func TestIsolatedVMsRefusePluginModulesWithReferenceFunctions(t *testing.T) {
	cfg, err := NewConfig(WithRunMode(RunModeLazyJIT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := NewVM(WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	ft, err := NewFunctionType([]ValType{ValTypeFuncRef()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := NewFunction(ft, func(*CallFrame, []Value) ([]Value, error) { return nil, nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	mod, err := NewModule("keeper")
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	if err := mod.AddFunction("keep", fn); err != nil {
		t.Fatal(err)
	}
	mod.node.goHost = false
	if err := vm.RegisterModule(mod); !errors.Is(err, ErrWrongVMWorkflow) {
		t.Fatalf("RegisterModule of a plugin module that takes a funcref = %v, want ErrWrongVMWorkflow", err)
	}
	mod.node.goHost = true
	if err := vm.RegisterModule(mod); err != nil {
		t.Fatalf("RegisterModule of a module of Go functions = %v", err)
	}
}
