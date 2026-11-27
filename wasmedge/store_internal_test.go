package wasmedge

import (
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"
	"weak"
)

func registrationCount(r *storeRegistrations) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.modules)
}

// TestRegistrationsOfClosedModulesAreDropped checks that the registrations of
// modules that are gone, such as closed ones, do not accumulate in a store.
func TestRegistrationsOfClosedModulesAreDropped(t *testing.T) {
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	register := func(name string) *Module {
		t.Helper()
		mod, err := NewModule(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.RegisterImport(store, mod); err != nil {
			t.Fatal(err)
		}
		return mod
	}
	// A lookup drops the registration of a closed module.
	if err := register("closed").Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FindModule("closed"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FindModule of a closed module = %v", err)
	}
	if n := registrationCount(store.registration); n != 0 {
		t.Fatalf("the store keeps %d registrations after a lookup of the closed module", n)
	}
	// Later registrations also drop the registrations of closed modules,
	// without lookups.
	open := register("open")
	defer open.Close()
	for i := range 1000 {
		if err := register(fmt.Sprintf("m%d", i)).Close(); err != nil {
			t.Fatal(err)
		}
	}
	if n := registrationCount(store.registration); n > 2*registrationSweep {
		t.Fatalf("the store keeps %d registrations of 1 open and 1000 closed modules", n)
	}
	if _, err := store.FindModule("open"); err != nil {
		t.Fatalf("FindModule of the open module = %v", err)
	}
}

// TestRecordsOfDeletedStoresAreDropped checks that a VM drops its records of
// the stores that are gone. The VM records each other store that registers one
// of its modules.
func TestRecordsOfDeletedStoresAreDropped(t *testing.T) {
	vm, err := NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterBytes("lib", noopModule()); err != nil {
		t.Fatal(err)
	}
	mod, err := vm.RegisteredModule("lib")
	if err != nil {
		t.Fatal(err)
	}
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	register := func() *Store {
		t.Helper()
		store, err := NewStore()
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.RegisterImport(store, mod); err != nil {
			t.Fatal(err)
		}
		return store
	}
	open := register()
	defer open.Close()
	for i := range 1000 {
		if err := register().Close(); err != nil {
			t.Fatal(err)
		}
		// A store leaves the memory only after a GC.
		if i%100 == 99 {
			runtime.GC()
		}
	}
	vm.reg.mu.Lock()
	defer vm.reg.mu.Unlock()
	if n := len(vm.keptBy); n > 4*registrationSweep {
		t.Fatalf("the VM keeps %d records of 1 open and 1000 deleted stores", n)
	}
	if _, ok := vm.keptBy[weak.Make(open.registration)]; !ok {
		t.Fatal("the VM dropped its record of the open store")
	}
}

// TestRegistrationsWaitForAResetThatStartsMeanwhile checks the registration
// of a module that already exists. After the registration starts, a VM of the
// same store can start to add its modules or to clear the store. The
// registration then waits for that VM. It does not fail.
func TestRegistrationsWaitForAResetThatStartsMeanwhile(t *testing.T) {
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	resets := map[string]func(*storeRegistrations) (func(), error){
		"NewVM":   (*storeRegistrations).beginAddingBuiltIns,
		"Cleanup": (*storeRegistrations).beginClearing,
	}
	for name, register := range map[string]func(*VM, *Store, *Module) error{
		"Executor.RegisterImport": func(_ *VM, store *Store, mod *Module) error {
			return exec.RegisterImport(store, mod)
		},
		"Executor.RegisterImportWithAlias": func(_ *VM, store *Store, mod *Module) error {
			return exec.RegisterImportWithAlias(store, mod, "alias")
		},
		"VM.RegisterModule": func(vm *VM, _ *Store, mod *Module) error {
			return vm.RegisterModule(mod)
		},
		"VM.RegisterModuleWithAlias": func(vm *VM, _ *Store, mod *Module) error {
			return vm.RegisterModuleWithAlias("alias", mod)
		},
	} {
		for reset, begin := range resets {
			t.Run(name+" beside "+reset, func(t *testing.T) {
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
				mod, err := NewModule("m")
				if err != nil {
					t.Fatal(err)
				}
				defer mod.Close()
				// The registration finds no reset. Then it stops at its
				// lease on mod until the reset starts.
				mod.h.mu.Lock()
				registered := make(chan error, 1)
				go func() { registered <- register(vm, store, mod) }()
				time.Sleep(20 * time.Millisecond)
				end, err := begin(store.registration)
				mod.h.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-registered:
					end()
					t.Fatalf("the registration returned %v before the reset ended", err)
				case <-time.After(20 * time.Millisecond):
				}
				end()
				if err := <-registered; err != nil {
					t.Fatalf("the registration after the reset = %v", err)
				}
			})
		}
	}
}

// TestCollectedOwnerOfAHeldContextDeletesItAfterTheHold checks a native
// context that a VM still holds, such as the store of WithStore. The GC
// cleanup of the owner of the context leaves the deletion to the end of the
// last hold. The reason is that the cleanups of the owner and the VM can run
// in either order once both are unreachable.
func TestCollectedOwnerOfAHeldContextDeletesItAfterTheHold(t *testing.T) {
	native := 1
	deletions := 0
	collect := func(life *nativeLifetime) {
		releaseCollected(collectedHandle[*int]{ptr: &native, view: life, deleteFn: func(*int) { deletions++ }})
	}
	h := cHandle[*int]{ptr: &native, owned: true, view: &nativeLifetime{}}
	release, err := h.retainNative()
	if err != nil {
		t.Fatal(err)
	}
	other, err := h.retainNative()
	if err != nil {
		t.Fatal(err)
	}
	collect(h.view)
	release()
	if deletions != 0 {
		t.Fatal("the context was deleted while a hold remained")
	}
	other()
	if deletions != 1 {
		t.Fatalf("the context was deleted %d times after the last hold, want once", deletions)
	}
	// Without holds, the cleanup deletes it at once.
	collect(&nativeLifetime{})
	if deletions != 2 {
		t.Fatal("the cleanup of an owner whose context has no holds left it")
	}
}
