package wasmedge

import (
	"errors"
	"fmt"
	"testing"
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
