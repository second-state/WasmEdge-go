package wasmedge_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

func TestStoredFunctionReferencesRetainOwners(t *testing.T) {
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	newRef := func() (wasmedge.Value, weak.Pointer[wasmedge.Function]) {
		fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			return nil, nil
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := wasmedge.FuncRefVal(fn)
		if err != nil {
			t.Fatal(err)
		}
		return ref, weak.Make(fn)
	}
	externType, err := wasmedge.NewTableType(wasmedge.ValTypeExternRef(), wasmedge.NewLimits(1))
	if err != nil {
		t.Fatal(err)
	}
	defer externType.Close()
	if _, err := wasmedge.NewTableWithInit(externType, wasmedge.I32(7)); !errors.Is(err, wasmedge.ErrTypeMismatch) {
		t.Fatalf("numeric value in externref table: %v", err)
	}
	tt, err := wasmedge.NewTableType(wasmedge.ValTypeFuncRef(), wasmedge.NewLimits(2))
	if err != nil {
		t.Fatal(err)
	}
	defer tt.Close()
	initRef, initOwner := newRef()
	table, err := wasmedge.NewTableWithInit(tt, initRef)
	if err != nil {
		t.Fatal(err)
	}
	defer table.Close()
	updatedRef, updatedOwner := newRef()
	if err := table.Set(1, updatedRef); err != nil {
		t.Fatal(err)
	}
	gt, err := wasmedge.NewGlobalType(wasmedge.ValTypeFuncRef(), wasmedge.MutabilityVar)
	if err != nil {
		t.Fatal(err)
	}
	defer gt.Close()
	global, err := wasmedge.NewGlobal(gt, wasmedge.NullFuncRef())
	if err != nil {
		t.Fatal(err)
	}
	defer global.Close()
	globalRef, globalOwner := newRef()
	if err := global.Set(globalRef); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	for _, weakOwner := range []weak.Pointer[wasmedge.Function]{initOwner, updatedOwner, globalOwner} {
		owner := weakOwner.Value()
		if owner == nil {
			t.Fatal("a stored function was collected")
		}
		if err := owner.Close(); !errors.Is(err, wasmedge.ErrResourceInUse) {
			t.Fatalf("closing stored function: %v", err)
		}
	}
	val, err := table.Get(1)
	if err != nil {
		t.Fatal(err)
	}
	if fn, err := val.FuncRef(); fn == nil || err != nil {
		t.Fatalf("stored function: %v, %v", fn, err)
	}
	mod, err := wasmedge.NewModule("refs")
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	if err := mod.AddTable("table", table); !errors.Is(err, wasmedge.ErrResourceInUse) {
		t.Fatalf("transfer with stored functions: %v", err)
	}
	updated := updatedOwner.Value()
	for index := range 2 {
		if err := table.Set(uint64(index), wasmedge.NullFuncRef()); err != nil {
			t.Fatal(err)
		}
	}
	if err := updated.Close(); err != nil {
		t.Fatalf("closing replaced table function: %v", err)
	}
	if err := initOwner.Value().Close(); !errors.Is(err, wasmedge.ErrResourceInUse) {
		t.Fatalf("closing the table initializer after overwriting every slot: %v", err)
	}
	if err := mod.AddTable("table", table); !errors.Is(err, wasmedge.ErrResourceInUse) {
		t.Fatalf("transfer with only the growth initializer retained: %v", err)
	}
	if err := table.Grow(1); err != nil {
		t.Fatal(err)
	}
	grown, err := table.Get(2)
	if err != nil || grown.IsNullRef() {
		t.Fatalf("grown slot = %v, %v", grown, err)
	}
	if fn, err := grown.FuncRef(); fn == nil || err != nil {
		t.Fatalf("grown function = %v, %v", fn, err)
	}
	if err := table.Close(); err != nil {
		t.Fatal(err)
	}
	if err := initOwner.Value().Close(); err != nil {
		t.Fatalf("closing the initializer after closing the table: %v", err)
	}
	owner := globalOwner.Value()
	if err := global.Set(wasmedge.NullFuncRef()); err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatalf("closing replaced global function: %v", err)
	}
	transferable, err := wasmedge.NewTable(tt)
	if err != nil {
		t.Fatal(err)
	}
	defer transferable.Close()
	if err := mod.AddTable("table", transferable); err != nil {
		t.Fatal(err)
	}
	if err := mod.AddGlobal("global", global); err != nil {
		t.Fatal(err)
	}
	view, err := mod.FindTable("table")
	if err != nil {
		t.Fatal(err)
	}
	if err := view.Set(0, initRef); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("storing foreign reference in a module table: %v", err)
	}
}

func TestTablesAcceptTypedReferences(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.LoadBytes(wasmTypedTablesModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	mod, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	tableType := func(name string) *wasmedge.TableType {
		t.Helper()
		tbl, err := mod.FindTable(name)
		if err != nil {
			t.Fatal(err)
		}
		tt, err := tbl.Type()
		if err != nil {
			t.Fatal(err)
		}
		return tt
	}
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn.Close()
	ref, err := wasmedge.FuncRefVal(fn)
	if err != nil {
		t.Fatal(err)
	}

	funcsType := tableType("funcs")
	if _, err := wasmedge.NewTable(funcsType); !errors.Is(err, wasmedge.ErrNonNullRequired) {
		t.Fatalf("NewTable((ref func)): %v", err)
	}
	if _, err := wasmedge.NewTableWithInit(funcsType, wasmedge.NullFuncRef()); !errors.Is(err, wasmedge.ErrNonNullRequired) {
		t.Fatalf("NewTableWithInit((ref func), null): %v", err)
	}
	funcs, err := wasmedge.NewTableWithInit(funcsType, ref)
	if err != nil {
		t.Fatalf("NewTableWithInit((ref func), funcref): %v", err)
	}
	defer funcs.Close()
	if err := funcs.Set(0, wasmedge.NullFuncRef()); !errors.Is(err, wasmedge.ErrNonNullRequired) {
		t.Fatalf("Set(null) on (ref func): %v", err)
	}
	if err := funcs.Set(0, ref); err != nil {
		t.Fatalf("Set(funcref) on (ref func): %v", err)
	}

	typed, err := wasmedge.NewTable(tableType("typed"))
	if err != nil {
		t.Fatal(err)
	}
	defer typed.Close()
	if err := typed.Set(0, wasmedge.NullFuncRef()); err != nil {
		t.Fatalf("Set(null) on (ref null 0): %v", err)
	}
	// The binding cannot check a function against the type index of another
	// module.
	if err := typed.Set(0, ref); !errors.Is(err, wasmedge.ErrTypeMismatch) {
		t.Fatalf("Set(funcref) on (ref null 0): %v", err)
	}
}

// refSlots stores references in slots of the types of the tables that
// wasmRefSlotsModule exports. The name of each table is its type.
type refSlots struct {
	t   *testing.T
	mod *wasmedge.Module
	// nulls holds the null that each table has before "fill" runs.
	nulls map[string]wasmedge.Value
}

var refSlotTypes = []string{"(ref null 0)", "(ref null 1)", "structref", "anyref", "funcref", "externref"}

func newRefSlots(t *testing.T) (*wasmedge.VM, refSlots) {
	t.Helper()
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vm.Close() })
	if _, err := vm.RunBytes(wasmRefSlotsModule(), "null"); err != nil {
		t.Fatal(err)
	}
	mod, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	s := refSlots{t: t, mod: mod, nulls: map[string]wasmedge.Value{}}
	for _, slot := range refSlotTypes {
		s.nulls[slot] = s.element(slot)
	}
	return vm, s
}

func (s refSlots) table(slot string) *wasmedge.Table {
	s.t.Helper()
	tbl, err := s.mod.FindTable(slot)
	if err != nil {
		s.t.Fatal(err)
	}
	return tbl
}

func (s refSlots) element(slot string) wasmedge.Value {
	s.t.Helper()
	v, err := s.table(slot).Get(0)
	if err != nil {
		s.t.Fatal(err)
	}
	if got := v.Type().String(); got != slot {
		s.t.Fatalf("the element in the table of %s has type %s", slot, got)
	}
	return v
}

func (s refSlots) tableType(slot string) *wasmedge.TableType {
	s.t.Helper()
	tt, err := s.table(slot).Type()
	if err != nil {
		s.t.Fatal(err)
	}
	return tt
}

func (s refSlots) refType(slot string) wasmedge.ValType {
	s.t.Helper()
	vt, err := s.tableType(slot).RefType()
	if err != nil {
		s.t.Fatal(err)
	}
	return vt
}

func (s refSlots) newGlobal(slot string, v wasmedge.Value) (*wasmedge.Global, error) {
	s.t.Helper()
	gt, err := wasmedge.NewGlobalType(s.refType(slot), wasmedge.MutabilityVar)
	if err != nil {
		s.t.Fatal(err)
	}
	defer gt.Close()
	return wasmedge.NewGlobal(gt, v)
}

// ways returns the ways to store a value in a table or a global of the type of
// a slot. Table.Set stores it in the table of the module. The others store it
// in a standalone table or global.
func (s refSlots) ways() map[string]func(slot string, v wasmedge.Value) error {
	return map[string]func(slot string, v wasmedge.Value) error{
		"Table.Set": func(slot string, v wasmedge.Value) error { return s.table(slot).Set(0, v) },
		"NewTableWithInit": func(slot string, v wasmedge.Value) error {
			tbl, err := wasmedge.NewTableWithInit(s.tableType(slot), v)
			tbl.Close()
			return err
		},
		"NewGlobal": func(slot string, v wasmedge.Value) error {
			g, err := s.newGlobal(slot, v)
			g.Close()
			return err
		},
		"Global.Set": func(slot string, v wasmedge.Value) error {
			g, err := s.newGlobal(slot, s.nulls[slot])
			if err != nil {
				s.t.Fatal(err)
			}
			defer g.Close()
			return g.Set(v)
		},
	}
}

// TestSlotsAcceptTheNullsThatTheirTypeCanHold checks which nulls a slot
// accepts. A slot is a table element, a global, or a result of a host
// function. A type index can name a function, struct, or array type, and the C
// API cannot tell which. For this reason, a slot of a type index accepts a
// null of each of these types. A null from such a slot also fits a slot of
// each of these types.
func TestSlotsAcceptTheNullsThatTheirTypeCanHold(t *testing.T) {
	vm, s := newRefSlots(t)
	called, err := vm.Execute("null")
	if err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	ways := s.ways()
	ways["the result of a host function"] = func(slot string, v wasmedge.Value) error {
		ft, err := wasmedge.NewFunctionType(nil, []wasmedge.ValType{s.refType(slot)})
		if err != nil {
			t.Fatal(err)
		}
		defer ft.Close()
		fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			return []wasmedge.Value{v}, nil
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer fn.Close()
		_, err = exec.Invoke(fn)
		return err
	}
	for _, tc := range []struct {
		name  string
		null  wasmedge.Value
		slots []string
	}{
		{"NullFuncRef", wasmedge.NullFuncRef(), []string{"(ref null 0)", "(ref null 1)", "funcref"}},
		{"NullExternRef", wasmedge.NullExternRef(), []string{"externref"}},
		{"the null struct reference of a call", called[0], []string{"(ref null 0)", "(ref null 1)", "structref", "anyref"}},
		{"the null of a struct type slot", s.nulls["(ref null 0)"], []string{"(ref null 0)", "(ref null 1)", "structref", "anyref", "funcref"}},
		{"the null of a function type slot", s.nulls["(ref null 1)"], []string{"(ref null 0)", "(ref null 1)", "structref", "anyref", "funcref"}},
	} {
		if !tc.null.IsNullRef() {
			t.Fatalf("%s is not null: %v", tc.name, tc.null)
		}
		for _, slot := range refSlotTypes {
			var want error
			if !slices.Contains(tc.slots, slot) {
				want = wasmedge.ErrTypeMismatch
			}
			for way, store := range ways {
				if err := store(slot, tc.null); !errors.Is(err, want) {
					t.Errorf("%s in a slot of %s through %s = %v, want %v", tc.name, slot, way, err, want)
				}
			}
		}
	}
}

// TestSlotsRefuseReferencesOfGuests checks the error of a table or a global
// for a non-null reference that it cannot store. If the slot can have the type
// of the reference, the error is ErrWrongVMWorkflow. A type index can name a
// function, struct, or array type, and the C API cannot tell which. For this
// reason, a slot of a type index can have each of these types, and a
// reference to a type index can fit a slot of each of these types. For other
// slots, the error is ErrTypeMismatch.
func TestSlotsRefuseReferencesOfGuests(t *testing.T) {
	vm, s := newRefSlots(t)
	call := func(name string) wasmedge.Value {
		t.Helper()
		values, err := vm.Execute(name)
		if err != nil || len(values) != 1 {
			t.Fatalf("%s = %v, %v", name, values, err)
		}
		return values[0]
	}
	if _, err := vm.Execute("fill"); err != nil {
		t.Fatal(err)
	}
	ways := s.ways()
	check := func(name string, ref wasmedge.Value, way, slot string, fits []string) {
		t.Helper()
		want := wasmedge.ErrTypeMismatch
		if slices.Contains(fits, slot) {
			want = wasmedge.ErrWrongVMWorkflow
		}
		if err := ways[way](slot, ref); !errors.Is(err, want) {
			t.Errorf("%s in a slot of %s through %s = %v, want %v", name, slot, way, err, want)
		}
	}
	for _, tc := range []struct {
		name string
		ref  wasmedge.Value
		fits []string
	}{
		{"a struct from a call", call("make"), []string{"(ref null 0)", "(ref null 1)", "structref", "anyref"}},
		{"a struct from a slot of its type", s.element("(ref null 0)"), []string{"(ref null 0)", "(ref null 1)", "structref", "anyref", "funcref"}},
		{"a function from a call", call("func"), []string{"(ref null 0)", "(ref null 1)", "funcref"}},
		{"a function from a slot of its type", s.element("(ref null 1)"), []string{"(ref null 0)", "(ref null 1)", "structref", "anyref", "funcref"}},
	} {
		if tc.ref.IsNullRef() {
			t.Fatalf("%s is null", tc.name)
		}
		for _, slot := range refSlotTypes {
			for way := range ways {
				check(tc.name, tc.ref, way, slot, tc.fits)
			}
		}
	}

	// A table of a module stores no Go functions either.
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) { return nil, nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn.Close()
	ref, err := wasmedge.FuncRefVal(fn)
	if err != nil {
		t.Fatal(err)
	}
	for _, slot := range refSlotTypes {
		check("a Go function", ref, "Table.Set", slot, []string{"(ref null 0)", "(ref null 1)", "funcref"})
	}
}

// TestGuestObjectReferencesReturnOnlyToTheirModule checks the limits of a
// reference to a guest object. A module owns its GC objects, and native code
// cannot report whether a guest keeps a copy of a reference. For this reason,
// such a reference can return only to the module that it came from. This is
// also true for function references of guests. No table or global can store
// a reference to a guest object.
func TestGuestObjectReferencesReturnOnlyToTheirModule(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.LoadBytes(wasmGCModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	mod, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	global, err := mod.FindGlobal("g")
	if err != nil {
		t.Fatal(err)
	}
	// The C API cannot distinguish a struct type index from a function type
	// index.
	indexed, err := global.Get()
	if err != nil {
		t.Fatal(err)
	}
	if indexed.IsNullRef() || indexed.Type().IsFuncRef() || indexed.String() == "funcref" {
		t.Fatalf("struct reference of a concrete type reads as %v", indexed)
	}
	if fn, err := indexed.FuncRef(); fn != nil || !errors.Is(err, wasmedge.ErrTypeMismatch) {
		t.Fatalf("FuncRef of a struct reference = %v, %v", fn, err)
	}
	values, err := vm.Execute("make")
	if err != nil {
		t.Fatal(err)
	}
	abstract := values[0]
	want := func(what string, got []wasmedge.Value, err error, value int32) {
		t.Helper()
		if err != nil || len(got) != 1 || got[0].MustGet[int32]() != value {
			t.Fatalf("%s = %v, %v; want %d", what, got, err, value)
		}
	}
	got, err := vm.Execute("take", abstract)
	want("take(make())", got, err, 0)
	got, err = vm.ExecuteContext(context.Background(), "take", abstract)
	want("take(make()) with a context", got, err, 0)
	got, err = vm.Execute("get", abstract)
	want("get(make())", got, err, 7)
	// The type index of a global can belong to the module that exported it.
	if _, err := vm.Execute("get", indexed); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("get(g): %v", err)
	}

	table, err := mod.FindTable("tab")
	if err != nil {
		t.Fatal(err)
	}
	if err := global.Set(indexed); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("storing %v in a global: %v", indexed, err)
	}
	if err := table.Set(0, abstract); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("storing %v in a table: %v", abstract, err)
	}

	if err := vm.RegisterBytes("gc", wasmGCModule()); err != nil {
		t.Fatal(err)
	}
	other, err := vm.ExecuteRegistered("gc", "make")
	if err != nil {
		t.Fatal(err)
	}
	got, err = vm.ExecuteRegistered("gc", "take", other[0])
	want("take(make()) of a registered module", got, err, 0)
	if _, err := vm.Execute("take", other[0]); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("passing a registered module's object to the active module: %v", err)
	}
	if _, err := vm.ExecuteRegistered("gc", "take", abstract); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("passing the active module's object to a registered module: %v", err)
	}

	ft, err := vm.FunctionType("make")
	if err != nil {
		t.Fatal(err)
	}
	results, err := ft.Results()
	if err != nil {
		t.Fatal(err)
	}
	hostType, err := wasmedge.NewFunctionType(nil, results)
	if err != nil {
		t.Fatal(err)
	}
	defer hostType.Close()
	host, err := wasmedge.NewFunction(hostType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{abstract}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	if _, err := exec.Invoke(host); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("host result that the call did not receive: %v", err)
	}

	// A run replaces the active module and so closes its references.
	if _, err := vm.RunBytes(wasmGCModule(), "make"); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.Execute("take", abstract); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("object of the replaced module: %v", err)
	}
}

// TestResultsFitParametersOfConcreteTypes checks the references that calls
// return. The binding shows only their abstract types, such as struct. Such a
// reference fits a parameter of a concrete struct or function type if the
// object or function itself has that type.
func TestResultsFitParametersOfConcreteTypes(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterBytes("m", wasmTypedReferenceModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.LoadBytes(wasmTypedReferenceModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	active, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	exec, err := vm.Executor()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	invoke := func(run func(*wasmedge.Function, ...wasmedge.Value) ([]wasmedge.Value, error)) func(string, ...wasmedge.Value) ([]wasmedge.Value, error) {
		return func(name string, args ...wasmedge.Value) ([]wasmedge.Value, error) {
			fn, err := active.FindFunction(name)
			if err != nil {
				return nil, err
			}
			return run(fn, args...)
		}
	}
	for how, call := range map[string]func(string, ...wasmedge.Value) ([]wasmedge.Value, error){
		"Execute": vm.Execute,
		"ExecuteContext": func(name string, args ...wasmedge.Value) ([]wasmedge.Value, error) {
			return vm.ExecuteContext(ctx, name, args...)
		},
		"ExecuteRegistered": func(name string, args ...wasmedge.Value) ([]wasmedge.Value, error) {
			return vm.ExecuteRegistered("m", name, args...)
		},
		"ExecuteRegisteredContext": func(name string, args ...wasmedge.Value) ([]wasmedge.Value, error) {
			return vm.ExecuteRegisteredContext(ctx, "m", name, args...)
		},
		"Invoke": invoke(exec.Invoke),
		"InvokeContext": invoke(func(fn *wasmedge.Function, args ...wasmedge.Value) ([]wasmedge.Value, error) {
			return exec.InvokeContext(ctx, fn, args...)
		}),
	} {
		t.Run(how, func(t *testing.T) {
			for _, tc := range []struct {
				source, target string
				want           int32
			}{
				{"make", "get", 42},
				{"func", "call", 7},
			} {
				ref, err := call(tc.source)
				if err != nil {
					t.Fatal(err)
				}
				if got, err := call(tc.target, ref...); err != nil || got[0].MustGet[int32]() != tc.want {
					t.Errorf("%s(%s()) = %v, %v; want %d", tc.target, tc.source, got, err, tc.want)
				}
			}
			// Both objects show the type struct, but only one fits.
			other, err := call("make_other")
			if err != nil {
				t.Fatal(err)
			}
			if got, err := call("get", other...); !errors.Is(err, wasmedge.ErrFuncSigMismatch) {
				t.Errorf("get(make_other()) = %v, %v; want ErrFuncSigMismatch", got, err)
			}
		})
	}
}

// TestGuestReferencesThroughExecutorsAndCallbacks checks that references from
// a module of an Executor return only to that instance. It also checks that a
// host callback can pass the references that it receives to the module that
// calls it.
func TestGuestReferencesThroughExecutorsAndCallbacks(t *testing.T) {
	wasmedge.SetLogOff()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmGCModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	if err := validator.Validate(ast); err != nil {
		t.Fatal(err)
	}
	first, err := exec.Instantiate(store, ast)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := exec.Instantiate(store, ast)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	function := func(mod *wasmedge.Module, name string) *wasmedge.Function {
		t.Helper()
		fn, err := mod.FindFunction(name)
		if err != nil {
			t.Fatal(err)
		}
		return fn
	}
	made, err := exec.Invoke(function(first, "make"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := exec.Invoke(function(first, "take"), made[0]); err != nil || got[0].MustGet[int32]() != 0 {
		t.Fatalf("take(make()) of the same instance = %v, %v; want 0", got, err)
	}
	if got, err := exec.Invoke(function(first, "get"), made[0]); err != nil || got[0].MustGet[int32]() != 7 {
		t.Fatalf("get(make()) of the same instance = %v, %v; want 7", got, err)
	}
	async, err := exec.AsyncInvoke(function(first, "take"), made[0])
	if err != nil {
		t.Fatal(err)
	}
	got, err := async.Result()
	async.Close()
	if err != nil || got[0].MustGet[int32]() != 0 {
		t.Fatalf("asynchronous take(make()) of the same instance = %v, %v; want 0", got, err)
	}
	take := function(second, "take")
	if _, err := exec.Invoke(take, made[0]); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("passing an object of one instance to another: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.Invoke(take, made[0]); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("passing an object of a closed instance: %v", err)
	}

	takeType, err := take.Type()
	if err != nil {
		t.Fatal(err)
	}
	params, err := takeType.Params()
	if err != nil {
		t.Fatal(err)
	}
	hostType, err := wasmedge.NewFunctionType(params, []wasmedge.ValType{wasmedge.ValTypeI32()})
	if err != nil {
		t.Fatal(err)
	}
	defer hostType.Close()
	var kept wasmedge.Value
	h, err := wasmedge.NewFunction(hostType, func(frame *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		kept = args[0]
		mod, err := frame.Module()
		if err != nil {
			return nil, err
		}
		nested, err := frame.Executor()
		if err != nil {
			return nil, err
		}
		// The argument has the abstract type of the host parameter. The
		// object still fits a parameter of its concrete type.
		get, err := mod.FindFunction("get")
		if err != nil {
			return nil, err
		}
		field, err := nested.Invoke(get, args[0])
		if err != nil {
			return nil, err
		}
		take, err := mod.FindFunction("take")
		if err != nil {
			return nil, err
		}
		got, err := nested.Invoke(take, args[0])
		if err != nil {
			return nil, err
		}
		return []wasmedge.Value{wasmedge.I32(40 + field[0].MustGet[int32]() + got[0].MustGet[int32]())}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	host, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	if err := host.AddFunction("h", h); err != nil {
		t.Fatal(err)
	}
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterModule(host); err != nil {
		t.Fatal(err)
	}
	if got, err := vm.RunBytes(wasmGCCallbackModule(), "run"); err != nil || got[0].MustGet[int32]() != 47 {
		t.Fatalf("run, whose callback passes its argument to get and take = %v, %v; want 47", got, err)
	}
	if _, err := vm.Execute("take", kept); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("passing a callback argument after the callback: %v", err)
	}
}

// TestGuestObjectsThroughStandaloneHostFunctions checks guest objects that
// pass through standalone host functions. Native code uses the module of a
// guest object to resolve the type of the object when a standalone host
// function returns it. For this reason, that module must stay open for the
// call.
func TestGuestObjectsThroughStandaloneHostFunctions(t *testing.T) {
	wasmedge.SetLogOff()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmGCCallbackModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	imports, err := ast.Imports()
	if err != nil {
		t.Fatal(err)
	}
	importType, err := imports[0].FunctionType()
	if err != nil {
		t.Fatal(err)
	}
	params, err := importType.Params() // (ref null struct)
	if err != nil {
		t.Fatal(err)
	}
	identityType, err := wasmedge.NewFunctionType(params, params)
	if err != nil {
		t.Fatal(err)
	}
	defer identityType.Close()
	identity, err := wasmedge.NewFunction(identityType, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{args[0]}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer identity.Close()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	hostType, err := wasmedge.NewFunctionType(params, []wasmedge.ValType{wasmedge.ValTypeI32()})
	if err != nil {
		t.Fatal(err)
	}
	defer hostType.Close()
	var kept, returned wasmedge.Value
	var passErr error
	h, err := wasmedge.NewFunction(hostType, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		kept = args[0]
		// The module of the argument is open while the callback runs.
		got, err := exec.Invoke(identity, args[0])
		if passErr = err; err == nil {
			returned = got[0]
		}
		return []wasmedge.Value{wasmedge.I32(1)}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	if err := env.AddFunction("h", h); err != nil {
		t.Fatal(err)
	}
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunBytes(wasmGCCallbackModule(), "run"); err != nil {
		t.Fatal(err)
	}
	if passErr != nil || returned.IsNullRef() {
		t.Fatalf("passing a callback argument to a standalone host function = %v, %v", returned, passErr)
	}
	for _, phase := range []string{"after the callback", "after Cleanup"} {
		if phase == "after Cleanup" {
			// If the call runs, native code reads the deleted module of the
			// object.
			if err := vm.Cleanup(); err != nil {
				t.Fatal(err)
			}
		}
		// A result keeps the origin of the object that it returns.
		for _, obj := range []wasmedge.Value{kept, returned} {
			if got, err := exec.Invoke(identity, obj); !errors.Is(err, wasmedge.ErrClosed) {
				t.Fatalf("Invoke %s = %v, %v; want ErrClosed", phase, got, err)
			}
			if got, err := exec.InvokeContext(context.Background(), identity, obj); !errors.Is(err, wasmedge.ErrClosed) {
				t.Fatalf("InvokeContext %s = %v, %v; want ErrClosed", phase, got, err)
			}
		}
	}
}

// TestI31ReferencesBelongToNoModule checks that an i31 is a value that no
// module owns, unlike a struct or array. An i31 can:
//   - pass to other modules, as an i31 and as an externref
//   - pass from host functions that did not get it
//   - outlive the module that made it
//   - go into standalone globals and tables
func TestI31ReferencesBelongToNoModule(t *testing.T) {
	wasmedge.SetLogOff()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmI31Module())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	if err := validator.Validate(ast); err != nil {
		t.Fatal(err)
	}
	imports, err := ast.Imports()
	if err != nil {
		t.Fatal(err)
	}
	hType, err := imports[0].FunctionType() // () -> (ref null i31)
	if err != nil {
		t.Fatal(err)
	}
	hxType, err := imports[1].FunctionType() // (externref) -> ()
	if err != nil {
		t.Fatal(err)
	}
	var held, ext wasmedge.Value
	h, err := wasmedge.NewFunction(hType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{held}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A callback gets an externref that guest code converted, with its mark.
	// A call result loses this mark.
	hx, err := wasmedge.NewFunction(hxType, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		ext = args[0]
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	if err := env.AddFunction("h", h); err != nil {
		t.Fatal(err)
	}
	if err := env.AddFunction("hx", hx); err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := exec.RegisterImport(store, env); err != nil {
		t.Fatal(err)
	}
	maker, err := exec.Instantiate(store, ast)
	if err != nil {
		t.Fatal(err)
	}
	user, err := exec.Instantiate(store, ast)
	if err != nil {
		t.Fatal(err)
	}
	defer user.Close()
	call := func(m *wasmedge.Module, name string, args ...wasmedge.Value) (int32, error) {
		t.Helper()
		fn, err := m.FindFunction(name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := exec.Invoke(fn, args...)
		if err != nil {
			return 0, err
		}
		if len(got) != 1 {
			return 0, nil
		}
		n, _ := got[0].I32()
		return n, nil
	}
	mk, err := maker.FindFunction("mk")
	if err != nil {
		t.Fatal(err)
	}
	i31, err := exec.Invoke(mk, wasmedge.I32(7))
	if err != nil {
		t.Fatal(err)
	}
	held = i31[0]
	if _, err := call(maker, "call_hx", wasmedge.I32(9)); err != nil {
		t.Fatal(err)
	}
	if err := maker.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := call(user, "get", i31[0]); err != nil || n != 7 {
		t.Errorf("get of an i31 of another module = %d, %v", n, err)
	}
	if n, err := call(user, "get_ext", ext); err != nil || n != 9 {
		t.Errorf("get_ext of an i31 of another module = %d, %v", n, err)
	}
	if n, err := call(user, "call_h"); err != nil || n != 7 {
		t.Errorf("call_h with a host function that returns an i31 = %d, %v", n, err)
	}
	gt, err := wasmedge.NewGlobalType(i31[0].Type(), wasmedge.MutabilityVar)
	if err != nil {
		t.Fatal(err)
	}
	defer gt.Close()
	global, err := wasmedge.NewGlobal(gt, i31[0])
	if err != nil {
		t.Fatalf("NewGlobal with an i31: %v", err)
	}
	defer global.Close()
	if err := global.Set(i31[0]); err != nil {
		t.Errorf("Global.Set of an i31: %v", err)
	}
	extType, err := wasmedge.NewGlobalType(wasmedge.ValTypeExternRef(), wasmedge.MutabilityVar)
	if err != nil {
		t.Fatal(err)
	}
	defer extType.Close()
	if extGlobal, err := wasmedge.NewGlobal(extType, ext); err != nil {
		t.Errorf("NewGlobal with an i31 as an externref: %v", err)
	} else {
		extGlobal.Close()
	}
	tt, err := wasmedge.NewTableType(i31[0].Type(), wasmedge.NewLimits(1))
	if err != nil {
		t.Fatal(err)
	}
	defer tt.Close()
	table, err := wasmedge.NewTableWithInit(tt, i31[0])
	if err != nil {
		t.Fatalf("NewTableWithInit with an i31: %v", err)
	}
	defer table.Close()
	if err := table.Set(0, i31[0]); err != nil {
		t.Errorf("Table.Set of an i31: %v", err)
	}
}

// TestStandaloneHostCallsKeepTheModulesOfTheirObjects checks that a call of a
// standalone host function keeps the module of a guest object that it
// receives open. A run of the VM replaces the module, so the run waits for the
// call.
func TestStandaloneHostCallsKeepTheModulesOfTheirObjects(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	made, err := vm.RunBytes(wasmGCModule(), "make")
	if err != nil {
		t.Fatal(err)
	}
	takeType, err := vm.FunctionType("take")
	if err != nil {
		t.Fatal(err)
	}
	params, err := takeType.Params() // (ref null struct)
	if err != nil {
		t.Fatal(err)
	}
	hostType, err := wasmedge.NewFunctionType(params, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hostType.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	h, err := wasmedge.NewFunction(hostType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		close(entered)
		<-release
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	called := make(chan error, 1)
	go func() {
		_, err := exec.Invoke(h, made[0])
		called <- err
	}()
	select {
	case <-entered:
	case err := <-called:
		t.Fatalf("Invoke = %v before its host function ran", err)
	}
	ran := make(chan error, 1)
	go func() {
		_, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2))
		ran <- err
	}()
	select {
	case err := <-ran:
		close(release)
		t.Fatalf("RunBytes = %v while a host call kept an object of the module that it replaces", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-called; err != nil {
		t.Fatal(err)
	}
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
}

// TestHostFunctionsReturnGuestObjectsThatTheyPassOn checks a host function
// that passes an object to another function and returns the result. Native
// code gives a reference that a call returns an abstract type. For this
// reason, the host function returns the object that it received, and the
// guest can cast the object back to its type.
func TestHostFunctionsReturnGuestObjectsThatTheyPassOn(t *testing.T) {
	wasmedge.SetLogOff()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmGCPassModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	imports, err := ast.Imports()
	if err != nil {
		t.Fatal(err)
	}
	hostType, err := imports[0].FunctionType() // (ref null struct) -> (ref null struct)
	if err != nil {
		t.Fatal(err)
	}
	params, err := hostType.Params()
	if err != nil {
		t.Fatal(err)
	}
	identityType, err := wasmedge.NewFunctionType(params, params)
	if err != nil {
		t.Fatal(err)
	}
	defer identityType.Close()
	hostIdentity, err := wasmedge.NewFunction(identityType, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{args[0]}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hostIdentity.Close()
	for _, through := range []string{"a standalone host function", "an export of the calling module"} {
		t.Run(through, func(t *testing.T) {
			h, err := wasmedge.NewFunction(identityType, func(cf *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
				identity := hostIdentity
				if through != "a standalone host function" {
					mod, err := cf.Module()
					if err != nil {
						return nil, err
					}
					if identity, err = mod.FindFunction("id"); err != nil {
						return nil, err
					}
				}
				exec, err := cf.Executor()
				if err != nil {
					return nil, err
				}
				return exec.Invoke(identity, args[0])
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			env, err := wasmedge.NewModule("env")
			if err != nil {
				t.Fatal(err)
			}
			defer env.Close()
			if err := env.AddFunction("h", h); err != nil {
				t.Fatal(err)
			}
			vm, err := wasmedge.NewVM()
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			if err := vm.RegisterModule(env); err != nil {
				t.Fatal(err)
			}
			if got, err := vm.RunBytes(wasmGCPassModule(), "run"); err != nil || got[0].MustGet[int32]() != 7 {
				t.Fatalf("run = %v, %v; want 7", got, err)
			}
		})
	}
}

// TestGuestObjectValuesKeepTheirOwnersReachable checks that a Value that
// refers to a guest object keeps the VM or Module that the object came from
// reachable. If not, the collection of that VM or Module deletes the object.
func TestGuestObjectValuesKeepTheirOwnersReachable(t *testing.T) {
	wasmedge.SetLogOff()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmGCModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	if err := validator.Validate(ast); err != nil {
		t.Fatal(err)
	}
	// Each function returns a new struct of a module that only the result
	// refers to. It also returns a channel that closes when the garbage
	// collector collects the owner of the module.
	owners := map[string]func(t *testing.T) (wasmedge.Value, chan struct{}){
		"VM": func(t *testing.T) (wasmedge.Value, chan struct{}) {
			vm, err := wasmedge.NewVM()
			if err != nil {
				t.Fatal(err)
			}
			collected := make(chan struct{})
			runtime.AddCleanup(vm, func(ch chan struct{}) { close(ch) }, collected)
			if err := vm.LoadAST(ast); err != nil {
				t.Fatal(err)
			}
			if err := vm.Validate(); err != nil {
				t.Fatal(err)
			}
			if err := vm.Instantiate(); err != nil {
				t.Fatal(err)
			}
			got, err := vm.Execute("make")
			if err != nil {
				t.Fatal(err)
			}
			return got[0], collected
		},
		"Executor.Instantiate": func(t *testing.T) (wasmedge.Value, chan struct{}) {
			mod, err := exec.Instantiate(store, ast)
			if err != nil {
				t.Fatal(err)
			}
			collected := make(chan struct{})
			runtime.AddCleanup(mod, func(ch chan struct{}) { close(ch) }, collected)
			mk, err := mod.FindFunction("make")
			if err != nil {
				t.Fatal(err)
			}
			got, err := exec.Invoke(mk)
			if err != nil {
				t.Fatal(err)
			}
			return got[0], collected
		},
	}
	for name, get := range owners {
		t.Run(name, func(t *testing.T) {
			obj, collected := get(t)
			gt, err := wasmedge.NewFunctionType([]wasmedge.ValType{obj.Type()}, []wasmedge.ValType{obj.Type()})
			if err != nil {
				t.Fatal(err)
			}
			defer gt.Close()
			identity, err := wasmedge.NewFunction(gt, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
				runtime.GC()
				return []wasmedge.Value{args[0]}, nil
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer identity.Close()
			for range 3 {
				runtime.GC()
				time.Sleep(10 * time.Millisecond)
			}
			select {
			case <-collected:
				t.Fatal("the owner of a guest object was collected while a Value referred to the object")
			default:
			}
			if got, err := exec.Invoke(identity, obj); err != nil || got[0].IsNullRef() {
				t.Fatalf("Invoke with the object = %v, %v", got, err)
			}
			obj = wasmedge.Value{}
			for deadline := time.Now().Add(5 * time.Second); ; {
				runtime.GC()
				select {
				case <-collected:
					return
				case <-time.After(10 * time.Millisecond):
				}
				if time.Now().After(deadline) {
					t.Fatal("the owner was not collected once no Value referred to its object")
				}
			}
		})
	}
}

// TestInstantiationsThatFailInOneStoreAtTheSameTime runs instantiations that
// fail in one store at the same time. WasmEdge 0.19.0 recycles the module of
// an instantiation that fails, but it does not take a lock for this. For this
// reason, the binding instantiates one module at a time in a store. This is
// also true for VMs that share the store, and for their asynchronous runs.
func TestInstantiationsThatFailInOneStoreAtTheSameTime(t *testing.T) {
	wasmedge.SetLogOff()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmTrapStartModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	if err := validator.Validate(ast); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for g := range cap(errs) {
		wg.Go(func() {
			exec, err := wasmedge.NewExecutor()
			if err != nil {
				errs <- err
				return
			}
			defer exec.Close()
			vm, err := wasmedge.NewVM(wasmedge.WithStore(store))
			if err != nil {
				errs <- err
				return
			}
			defer vm.Close()
			for i := range 200 {
				var what string
				switch (g + i) % 3 {
				case 0:
					what = "Executor.Instantiate"
					_, err = exec.Instantiate(store, ast)
				case 1:
					what = "VM.RunBytes"
					_, err = vm.RunBytes(wasmTrapStartModule(), "run")
				default:
					what = "VM.AsyncRunBytes"
					var a *wasmedge.Async
					if a, err = vm.AsyncRunBytes(wasmTrapStartModule(), "run"); err == nil {
						_, err = a.Result()
						a.Close()
					}
				}
				if !errors.Is(err, wasmedge.ErrUnreachable) {
					errs <- fmt.Errorf("%s = %v, want ErrUnreachable", what, err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestStoreRegistrationsKeepModulesAlive(t *testing.T) {
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var owners []weak.Pointer[wasmedge.Module]
	func() {
		loader, err := wasmedge.NewLoader(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer loader.Close()
		ast, err := loader.ParseBytes(wasmMathModule())
		if err != nil {
			t.Fatal(err)
		}
		defer ast.Close()
		validator, err := wasmedge.NewValidator(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer validator.Close()
		if err := validator.Validate(ast); err != nil {
			t.Fatal(err)
		}
		lib, err := exec.Register(store, ast, "lib")
		if err != nil {
			t.Fatal(err)
		}
		host, err := wasmedge.NewModule("host")
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.RegisterImport(store, host); err != nil {
			t.Fatal(err)
		}
		alias, err := wasmedge.NewModule("unnamed")
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.RegisterImportWithAlias(store, alias, "alias"); err != nil {
			t.Fatal(err)
		}
		owners = append(owners, weak.Make(lib), weak.Make(host), weak.Make(alias))
		// The caller drops every module it registered.
	}()
	for range 5 {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	names, err := store.ModuleNames()
	if err != nil || !slices.Equal(names, []string{"alias", "host", "lib"}) {
		t.Fatalf("ModuleNames after the registered modules became unreachable = %v, %v", names, err)
	}
	for i, owner := range owners {
		if owner.Value() == nil {
			t.Fatalf("registered module %d was collected", i)
		}
	}
}

// TestDeletedVMModuleReleasesTheVM checks that another store that registers a
// module of a VM keeps the VM alive only while the module is alive. Once the
// VM deletes the module, native code unregisters it.
func TestDeletedVMModuleReleasesTheVM(t *testing.T) {
	wasmedge.SetLogOff()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	host, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	for name, register := range map[string]func(*wasmedge.Module) error{
		"a store":    func(lib *wasmedge.Module) error { return exec.RegisterImport(store, lib) },
		"another VM": func(lib *wasmedge.Module) error { return host.RegisterModule(lib) },
	} {
		var dropped weak.Pointer[wasmedge.VM]
		func() {
			vm, err := wasmedge.NewVM()
			if err != nil {
				t.Fatal(err)
			}
			if err := vm.RegisterBytes("lib", wasmMathModule()); err != nil {
				t.Fatal(err)
			}
			lib, err := vm.RegisteredModule("lib")
			if err != nil {
				t.Fatal(err)
			}
			if err := register(lib); err != nil {
				t.Fatal(err)
			}
			if err := vm.DeleteRegisteredModule("lib"); err != nil {
				t.Fatal(err)
			}
			dropped = weak.Make(vm)
		}()
		for i := 0; i < 100 && dropped.Value() != nil; i++ {
			runtime.GC()
			time.Sleep(time.Millisecond)
		}
		if dropped.Value() != nil {
			t.Fatalf("%s that registered a deleted module of the VM keeps the VM alive", name)
		}
	}
}

// TestReplacedVMModuleReleasesTheVM checks a VM that replaces its module that
// another VM unregistered. The VM deletes the old module. After that, the
// registrations of the old module in other stores do not keep the VM alive.
func TestReplacedVMModuleReleasesTheVM(t *testing.T) {
	wasmedge.SetLogOff()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	elsewhere, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer elsewhere.Close()
	var dropped weak.Pointer[wasmedge.VM]
	func() {
		vm, err := wasmedge.NewVM()
		if err != nil {
			t.Fatal(err)
		}
		store, err := vm.Store()
		if err != nil {
			t.Fatal(err)
		}
		other, err := wasmedge.NewVM(wasmedge.WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		if err := vm.RegisterBytes("lib", wasmMathModule()); err != nil {
			t.Fatal(err)
		}
		lib, err := vm.RegisteredModule("lib")
		if err != nil {
			t.Fatal(err)
		}
		// The registration elsewhere keeps vm alive.
		if err := exec.RegisterImport(elsewhere, lib); err != nil {
			t.Fatal(err)
		}
		if err := other.DeleteRegisteredModule("lib"); err != nil {
			t.Fatal(err)
		}
		if err := other.Close(); err != nil {
			t.Fatal(err)
		}
		if err := vm.RegisterBytes("lib", wasmMathModule()); err != nil {
			t.Fatal(err)
		}
		dropped = weak.Make(vm)
	}()
	for i := 0; i < 100 && dropped.Value() != nil; i++ {
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
	if dropped.Value() != nil {
		t.Fatal("a registration of a module that the VM replaced keeps the VM alive")
	}
}

// TestVMsThatRegisterEachOthersModulesAreCollected checks that the garbage
// collector collects VMs together when their stores register the modules of
// each other. This is also true if one of the VMs uses a store that it got
// with WithStore. That VM keeps the native store alive.
func TestVMsThatRegisterEachOthersModulesAreCollected(t *testing.T) {
	wasmedge.SetLogOff()
	share := func(t *testing.T, dst, src *wasmedge.VM, name string) {
		t.Helper()
		if err := src.RegisterBytes(name, wasmMathModule()); err != nil {
			t.Fatal(err)
		}
		mod, err := src.RegisteredModule(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := dst.RegisterModule(mod); err != nil {
			t.Fatal(err)
		}
	}
	// collected reports whether p is gone.
	collected := func(p weak.Pointer[wasmedge.VM]) func() bool {
		return func() bool { return p.Value() == nil }
	}
	for name, store := range map[string]func(t *testing.T) (*wasmedge.Store, []func() bool){
		"a store of its own": func(t *testing.T) (*wasmedge.Store, []func() bool) {
			store, err := wasmedge.NewStore()
			if err != nil {
				t.Fatal(err)
			}
			p := weak.Make(store)
			return store, []func() bool{func() bool { return p.Value() == nil }}
		},
		"the store of another VM": func(t *testing.T) (*wasmedge.Store, []func() bool) {
			owner, err := wasmedge.NewVM()
			if err != nil {
				t.Fatal(err)
			}
			other, err := wasmedge.NewVM()
			if err != nil {
				t.Fatal(err)
			}
			// The store of owner keeps other alive.
			share(t, owner, other, "other")
			store, err := owner.Store()
			if err != nil {
				t.Fatal(err)
			}
			return store, []func() bool{collected(weak.Make(owner)), collected(weak.Make(other))}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var gone []func() bool
			func() {
				store, storeGone := store(t)
				withStore, err := wasmedge.NewVM(wasmedge.WithStore(store))
				if err != nil {
					t.Fatal(err)
				}
				peer, err := wasmedge.NewVM()
				if err != nil {
					t.Fatal(err)
				}
				// Each store keeps the VM of the other one alive.
				share(t, withStore, peer, "peer")
				share(t, peer, withStore, "shared")
				gone = append(storeGone, collected(weak.Make(withStore)), collected(weak.Make(peer)))
			}()
			for range 100 {
				runtime.GC()
				if !slices.ContainsFunc(gone, func(gone func() bool) bool { return !gone() }) {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("VMs whose stores keep each other alive were not collected")
		})
	}
}

func TestTagTypeRequiresValidatedAST(t *testing.T) {
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmTagModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	tagType := func() *wasmedge.TagType {
		t.Helper()
		exports, err := ast.Exports()
		if err != nil || len(exports) != 1 {
			t.Fatalf("Exports = %v, %v", exports, err)
		}
		tt, err := exports[0].TagType()
		if err != nil {
			t.Fatal(err)
		}
		return tt
	}
	// Only validation guarantees the type of the tag, which native code
	// dereferences.
	if _, err := tagType().FunctionType(); !errors.Is(err, wasmedge.ErrNotValidated) {
		t.Fatalf("FunctionType of an unvalidated tag: %v", err)
	}
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()

	bad, err := loader.ParseBytes(wasmBadTagImportModule())
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	imports, err := bad.Imports()
	if err != nil || len(imports) != 1 {
		t.Fatalf("Imports = %v, %v", imports, err)
	}
	badTag, err := imports[0].TagType()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badTag.FunctionType(); !errors.Is(err, wasmedge.ErrNotValidated) {
		t.Fatalf("FunctionType of a tag with a missing type: %v", err)
	}
	if err := validator.Validate(bad); err == nil {
		t.Fatal("a tag with a missing type validated")
	}
	if _, err := badTag.FunctionType(); !errors.Is(err, wasmedge.ErrNotValidated) {
		t.Fatalf("FunctionType after failed validation: %v", err)
	}
	// Instantiation reads the imports of the module. Native code rejects a
	// module without validation only after that.
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := exec.Register(store, bad, "x"); !errors.Is(err, wasmedge.ErrNotValidated) {
		t.Fatalf("Register of an unvalidated tag import: %v", err)
	}
	if _, err := exec.Instantiate(store, bad); !errors.Is(err, wasmedge.ErrNotValidated) {
		t.Fatalf("Instantiate of an unvalidated tag import: %v", err)
	}

	if err := validator.Validate(ast); err != nil {
		t.Fatal(err)
	}
	ft, err := tagType().FunctionType()
	if err != nil {
		t.Fatal(err)
	}
	if params, err := ft.Params(); err != nil || len(params) != 1 || !params[0].IsI32() {
		t.Fatalf("tag params = %v, %v", params, err)
	}
}

// TestVMDoesNotNeedTheASTModuleThatItLoaded checks that the program can close or
// drop an ASTModule after a VM loaded it. Native code loads a copy of the
// module. The copy also shares the AOT code, which stays loaded.
func TestVMDoesNotNeedTheASTModuleThatItLoaded(t *testing.T) {
	wasmedge.SetLogOff()
	// Before WasmEdge 0.18.2, a tag import of the copy referred to its type in
	// the ASTModule. Instantiation reads that type when the import does not
	// match.
	imp := append(encodeName("m"), encodeName("t")...)
	tagImport := assembleModule( // (import "m" "t" (tag (param f32)))
		encodeSection(1, encodeVec([][]byte{encodeFuncType([]byte{wtF32}, nil)})),
		encodeSection(2, encodeVec([][]byte{append(imp, 0x04, 0x00, 0x00)})),
	)
	compileCfg, err := wasmedge.NewConfig(wasmedge.WithCompilerOutputFormat(wasmedge.CompilerOutputWasm))
	if err != nil {
		t.Fatal(err)
	}
	defer compileCfg.Close()
	compiler, err := wasmedge.NewCompiler(compileCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer compiler.Close()
	path := filepath.Join(t.TempDir(), "math.wasm")
	if err := compiler.CompileBytes(wasmMathModule(), path); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []wasmedge.RunMode{wasmedge.RunModeInterpreter, wasmedge.RunModeAOT, wasmedge.RunModeJIT, wasmedge.RunModeLazyJIT} {
		t.Run(mode.String(), func(t *testing.T) {
			cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(mode))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			loader, err := wasmedge.NewLoader(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer loader.Close()
			vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			parse := func() *wasmedge.ASTModule {
				t.Helper()
				ast, err := loader.ParseFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return ast
			}
			checkAdd := func(got []wasmedge.Value, err error) {
				t.Helper()
				if err != nil || got[0].MustGet[int32]() != 3 {
					t.Fatalf("add(1, 2) = %v, %v; want 3", got, err)
				}
			}
			runLoaded := func() {
				t.Helper()
				if err := vm.Validate(); err != nil {
					t.Fatal(err)
				}
				if err := vm.Instantiate(); err != nil {
					t.Fatal(err)
				}
				checkAdd(vm.Execute("add", wasmedge.I32(1), wasmedge.I32(2)))
			}

			ast := parse()
			if err := vm.LoadAST(ast); err != nil {
				t.Fatal(err)
			}
			if err := ast.Close(); err != nil {
				t.Fatalf("Close after LoadAST = %v", err)
			}
			runLoaded()

			ast = parse()
			checkAdd(vm.RunAST(ast, "add", wasmedge.I32(1), wasmedge.I32(2)))
			if err := ast.Close(); err != nil {
				t.Fatalf("Close after RunAST = %v", err)
			}
			checkAdd(vm.Execute("add", wasmedge.I32(1), wasmedge.I32(2)))

			dropped := func() weak.Pointer[wasmedge.ASTModule] {
				ast := parse()
				if err := vm.LoadAST(ast); err != nil {
					t.Fatal(err)
				}
				return weak.Make(ast)
			}()
			for range 50 {
				if runtime.GC(); dropped.Value() == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if dropped.Value() != nil {
				t.Fatal("the VM keeps the ASTModule that it loaded alive")
			}
			runLoaded()

			if err := vm.RegisterBytes("m", wasmTagModule()); err != nil {
				t.Fatal(err)
			}
			ast, err = loader.ParseBytes(tagImport)
			if err != nil {
				t.Fatal(err)
			}
			if err := vm.LoadAST(ast); err != nil {
				t.Fatal(err)
			}
			if err := ast.Close(); err != nil {
				t.Fatalf("Close after LoadAST of a tag import = %v", err)
			}
			if err := vm.Validate(); err != nil {
				t.Fatal(err)
			}
			if err := vm.Instantiate(); !errors.Is(err, wasmedge.ErrIncompatibleImportType) {
				t.Fatalf("Instantiate with a tag import that does not match = %v, want ErrIncompatibleImportType", err)
			}
		})
	}
}

func TestValidatorIsSafeForConcurrentUse(t *testing.T) {
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	var asts []*wasmedge.ASTModule
	for _, wasm := range [][]byte{wasmMathModule(), wasmHostBridgeModule(), wasmMathModule(), wasmHostBridgeModule()} {
		ast, err := loader.ParseBytes(wasm)
		if err != nil {
			t.Fatal(err)
		}
		defer ast.Close()
		asts = append(asts, ast)
	}
	validateAll := func(t *testing.T, v *wasmedge.Validator, extra func()) {
		t.Helper()
		var failures atomic.Int64
		var wg sync.WaitGroup
		for _, ast := range asts {
			wg.Go(func() {
				for range 2000 {
					if err := v.Validate(ast); err != nil {
						failures.Add(1)
					}
				}
			})
		}
		if extra != nil {
			wg.Go(extra)
		}
		wg.Wait()
		if n := failures.Load(); n != 0 {
			t.Fatalf("%d validations of valid modules failed", n)
		}
	}

	t.Run("owned", func(t *testing.T) {
		v, err := wasmedge.NewValidator(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer v.Close()
		validateAll(t, v, nil)
	})
	t.Run("borrowed from a VM", func(t *testing.T) {
		vm, err := wasmedge.NewVM()
		if err != nil {
			t.Fatal(err)
		}
		defer vm.Close()
		v, err := vm.Validator()
		if err != nil {
			t.Fatal(err)
		}
		// The VM validates with the same native validator.
		validateAll(t, v, func() {
			for i := range 200 {
				if err := vm.RegisterBytes(fmt.Sprintf("m%d", i), wasmMathModule()); err != nil {
					t.Error(err)
					return
				}
			}
		})
	})
}

func TestModuleOutlivesTablesItWritesInto(t *testing.T) {
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	parse := func(wasm []byte) *wasmedge.ASTModule {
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
	provider, err := exec.Register(store, parse(wasmTableModule()), "T")
	if err != nil {
		t.Fatal(err)
	}
	defer provider.Close()
	writerAST := parse(wasmTableWriterModule())
	reader, err := exec.Instantiate(store, parse(wasmTableReaderModule()))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	call0, err := reader.FindFunction("call0")
	if err != nil {
		t.Fatal(err)
	}
	// The reader calls the function that T's table holds in slot 0.
	callSlot := func() {
		t.Helper()
		values, err := exec.Invoke(call0)
		if err != nil || values[0].MustGet[int32]() != 7 {
			t.Fatalf("calling the stored function = %v, %v", values, err)
		}
	}

	writer, err := exec.Instantiate(store, writerAST)
	if err != nil {
		t.Fatal(err)
	}
	// T's table now refers to the function of the writer. Thus the writer
	// stays alive in native code after it closes.
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	callSlot()

	// This is also true for a writer that the caller drops.
	func() {
		if _, err := exec.Instantiate(store, writerAST); err != nil {
			t.Fatal(err)
		}
	}()
	for range 5 {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	callSlot()

	// WasmEdge keeps T alive for the reader after T closes.
	if err := provider.Close(); err != nil {
		t.Fatal(err)
	}
	callSlot()
}

func TestZeroLengthTableRetainsGrowthInitializer(t *testing.T) {
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	source, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ref, err := wasmedge.FuncRefVal(source)
	if err != nil {
		t.Fatal(err)
	}
	tt, err := wasmedge.NewTableType(wasmedge.ValTypeFuncRef(), wasmedge.NewLimits(0))
	if err != nil {
		t.Fatal(err)
	}
	defer tt.Close()
	table, err := wasmedge.NewTableWithInit(tt, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer table.Close()
	if err := source.Close(); !errors.Is(err, wasmedge.ErrResourceInUse) {
		t.Fatalf("closing the initializer of an empty table: %v", err)
	}
	if err := table.Grow(2); err != nil {
		t.Fatal(err)
	}
	for i := range uint64(2) {
		value, err := table.Get(i)
		if err != nil {
			t.Fatal(err)
		}
		if fn, err := value.FuncRef(); fn == nil || err != nil {
			t.Fatalf("grown slot %d: %v, %v", i, fn, err)
		}
	}
}

func TestLoaderValidatorASTAndSerialize(t *testing.T) {
	wasmedge.SetLogOff()

	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()

	if _, err := loader.ParseBytes([]byte{0x00, 0x01}); !errors.Is(err, wasmedge.ErrUnexpectedEnd) {
		t.Fatalf("ParseBytes truncated = %v, want ErrUnexpectedEnd", err)
	}
	if _, err := loader.ParseBytes([]byte("not-wasm")); !errors.Is(err, wasmedge.ErrMalformedMagic) {
		t.Fatalf("ParseBytes invalid magic = %v, want ErrMalformedMagic", err)
	}

	ast, err := loader.ParseBytes(wasmHostBridgeModule())
	if err != nil {
		t.Fatal(err)
	}

	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	if err := validator.Validate(ast); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Check the imports and exports of the AST.
	imps, err := ast.Imports()
	if err != nil || len(imps) != 1 {
		t.Fatalf("Imports() = %d, %v; want 1", len(imps), err)
	}
	modName, _ := imps[0].ModuleName()
	extName, _ := imps[0].ExternalName()
	extKind, _ := imps[0].ExternalType()
	if modName != "env" || extName != "host_op" || extKind != wasmedge.ExternalFunction {
		t.Fatalf("import[0] = (%q, %q, %v)", modName, extName, extKind)
	}
	if _, err := imps[0].MemoryType(); !errors.Is(err, wasmedge.ErrWrongExternalType) {
		t.Fatalf("MemoryType on func import = %v, want ErrWrongExternalType", err)
	}
	impFT, err := imps[0].FunctionType()
	if err != nil {
		t.Fatal(err)
	}
	params, err := impFT.Params()
	if err != nil || len(params) != 2 || !params[0].IsI32() {
		t.Fatalf("impFT.Params() = %v, %v", params, err)
	}

	exps, err := ast.Exports()
	if err != nil || len(exps) != 6 {
		t.Fatalf("Exports() len = %d, %v; want 6", len(exps), err)
	}

	// Serialize the AST to bytes. Then parse the bytes again.
	serialized, err := loader.Serialize(ast)
	if err != nil {
		t.Fatalf("Serialize: %v", err)
	}
	ast2, err := loader.ParseBytes(serialized)
	if err != nil {
		t.Fatalf("ParseBytes(serialized): %v", err)
	}
	defer ast2.Close()

	// A Close of ast safely invalidates its ImportType and ExportType views.
	if err := ast.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := imps[0].ModuleName(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("ImportType after AST Close = %v, want ErrClosed", err)
	}
}

func TestMemoryGenericReadWriteAndReaderWriterAt(t *testing.T) {
	lim, err := wasmedge.NewLimitsWithMax(1, 3)
	if err != nil {
		t.Fatal(err)
	}
	mt, err := wasmedge.NewMemoryType(lim)
	if err != nil {
		t.Fatal(err)
	}
	defer mt.Close()

	mem, err := wasmedge.NewMemory(mt)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()

	if data, err := mem.Get(wasmedge.PageSize, 0); err != nil || len(data) != 0 {
		t.Fatalf("empty read at the memory boundary = %v, %v", data, err)
	}
	if n, err := mem.WriteAt(nil, wasmedge.PageSize); err != nil || n != 0 {
		t.Fatalf("empty write at the memory boundary = %d, %v", n, err)
	}
	if _, err := mem.Get(0, ^uint64(0)); !errors.Is(err, wasmedge.ErrMemoryOutOfBounds) {
		t.Fatalf("out-of-bounds read = %v", err)
	}
	if err := mem.Set(wasmedge.PageSize+1, nil); !errors.Is(err, wasmedge.ErrMemoryOutOfBounds) {
		t.Fatalf("out-of-bounds empty write = %v", err)
	}

	// Test the Go 1.27 generic methods ReadVal and WriteVal of Memory.
	if err := mem.WriteVal[uint32](16, 0xdeadbeef); err != nil {
		t.Fatal(err)
	}
	gotU32, err := mem.ReadVal[uint32](16)
	if err != nil || gotU32 != 0xdeadbeef {
		t.Fatalf("ReadVal[uint32] = %#x, %v", gotU32, err)
	}

	if err := mem.WriteVal[float64](32, -42.5); err != nil {
		t.Fatal(err)
	}
	gotF64, err := mem.ReadVal[float64](32)
	if err != nil || gotF64 != -42.5 {
		t.Fatalf("ReadVal[float64] = %v, %v", gotF64, err)
	}

	vec := wasmedge.NewV128(0xaabbccddeeff0011, 0x2233445566778899)
	if err := mem.WriteVal(64, vec); err != nil {
		t.Fatal(err)
	}
	gotVec, err := mem.ReadVal[wasmedge.V128](64)
	if err != nil || gotVec != vec {
		t.Fatalf("ReadVal[V128] = %v, %v", gotVec, err)
	}

	// Test io.WriterAt and io.ReaderAt. Also test the EOF boundary.
	payload := []byte("hello wasmedge 0.19.0")
	n, err := mem.WriteAt(payload, wasmedge.PageSize-10)
	if !errors.Is(err, wasmedge.ErrMemoryOutOfBounds) || n != 0 {
		t.Fatalf("WriteAt past page end = %d, %v; want ErrMemoryOutOfBounds", n, err)
	}

	if err := mem.Grow(1); err != nil {
		t.Fatal(err)
	}
	if pages, _ := mem.Pages(); pages != 2 {
		t.Fatalf("Pages after Grow(1) = %d, want 2", pages)
	}

	if _, err := mem.WriteAt(payload, wasmedge.PageSize-10); err != nil {
		t.Fatalf("WriteAt after Grow = %v", err)
	}
	readBuf := make([]byte, len(payload))
	if _, err := mem.ReadAt(readBuf, wasmedge.PageSize-10); err != nil || string(readBuf) != string(payload) {
		t.Fatalf("ReadAt = %q, %v", string(readBuf), err)
	}

	// A ReadAt that goes past the end returns the bytes up to the end, and
	// io.EOF.
	tail := make([]byte, 16)
	n, err = mem.ReadAt(tail, 2*wasmedge.PageSize-4)
	if n != 4 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt at tail = %d, %v; want 4, io.EOF", n, err)
	}
}

// TestMemoriesStayWithinTheAddressSpaceOfWasmEdge checks the size limits of
// memories. WasmEdge 0.19.0 reserves 8 GiB of address space for a memory, so
// a memory has at most 131072 pages. A 32-bit memory has at most 65536 pages.
// The maximum of a memory and the page limit of a Config can be larger.
func TestMemoriesStayWithinTheAddressSpaceOfWasmEdge(t *testing.T) {
	wasmedge.SetLogOff()
	withMax := func(min, max uint64) wasmedge.Limits {
		l, err := wasmedge.NewLimits64WithMax(min, max, false)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	for name, tc := range map[string]struct {
		limits wasmedge.Limits
		grow   uint64 // pages that do not fit
		err    error  // the error of NewMemory
	}{
		"64-bit without a maximum":         {limits: wasmedge.NewLimits64(1), grow: 131072},
		"64-bit with a maximum past 8 GiB": {limits: withMax(1, 1<<20), grow: 131072},
		"64-bit starting past 8 GiB":       {limits: wasmedge.NewLimits64(131073), err: wasmedge.ErrAllocationFailed},
		"32-bit without a maximum":         {limits: wasmedge.NewLimits(1), grow: 65536},
		"32-bit starting past 4 GiB":       {limits: wasmedge.NewLimits(65537), err: wasmedge.ErrInvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			mt, err := wasmedge.NewMemoryType(tc.limits)
			if err != nil {
				t.Fatal(err)
			}
			defer mt.Close()
			mem, err := wasmedge.NewMemory(mt)
			if !errors.Is(err, tc.err) {
				t.Fatalf("NewMemory = %v, want %v", err, tc.err)
			}
			if err != nil {
				return
			}
			defer mem.Close()
			if err := mem.Grow(tc.grow); !errors.Is(err, wasmedge.ErrMemoryOutOfBounds) {
				t.Fatalf("Grow(%d) = %v, want ErrMemoryOutOfBounds", tc.grow, err)
			}
			if pages, err := mem.Pages(); err != nil || pages != 1 {
				t.Fatalf("Pages after the failed Grow = %d, %v; want 1", pages, err)
			}
			if err := mem.Grow(1); err != nil {
				t.Fatalf("Grow(1): %v", err)
			}
		})
	}
}

// TestGuestMemoriesPastTheAddressSpaceOfWasmEdge checks a page limit of more
// than 8 GiB. In the guest, memory.grow fails when the memory does not fit in
// the 8 GiB of address space that WasmEdge reserves for it.
func TestGuestMemoriesPastTheAddressSpaceOfWasmEdge(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithProposals(wasmedge.ProposalMemory64), wasmedge.WithMaxMemoryPages(1<<20))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if pages := cfg.MaxMemoryPages(); pages != 1<<20 {
		t.Fatalf("MaxMemoryPages = %d, want %d", pages, 1<<20)
	}
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterBytes("m", assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType([]byte{wtI64}, []byte{wtI64})})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(5, encodeVec([][]byte{{0x04, 1}})), // memory i64 1
		encodeSection(7, encodeVec([][]byte{append(encodeName("grow"), 0x00, 0)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x20, 0x00, 0x40, 0x00)})), // memory.grow
	)); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ delta, want int64 }{{131072, -1}, {1, 1}, {0, 2}} {
		got, err := vm.ExecuteRegistered("m", "grow", wasmedge.I64(step.delta))
		if err != nil {
			t.Fatal(err)
		}
		if n := got[0].MustGet[int64](); n != step.want {
			t.Fatalf("memory.grow by %d pages = %d, want %d", step.delta, n, step.want)
		}
	}
}

// TestTablesStayWithinTheirSizeLimit checks that a table from NewTable or
// NewTableWithInit has at most 10,000,000 elements. This is also true when
// guest code grows the table. The binding refuses a larger minimum, because
// native code then creates a smaller table without an error.
func TestTablesStayWithinTheirSizeLimit(t *testing.T) {
	wasmedge.SetLogOff()
	withMax := func(min, max uint64) wasmedge.Limits {
		l, err := wasmedge.NewLimitsWithMax(min, max)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	for name, limits := range map[string]wasmedge.Limits{
		"32-bit minimum past 2^32-1": wasmedge.NewLimits(1 << 33),
		"32-bit maximum past 2^32-1": withMax(1, 1<<33),
	} {
		if tt, err := wasmedge.NewTableType(wasmedge.ValTypeFuncRef(), limits); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			tt.Close()
			t.Fatalf("NewTableType with a %s = %v, want ErrInvalidArgument", name, err)
		}
	}
	for name, create := range map[string]func(*wasmedge.TableType) (*wasmedge.Table, error){
		"NewTable": wasmedge.NewTable,
		"NewTableWithInit": func(tt *wasmedge.TableType) (*wasmedge.Table, error) {
			return wasmedge.NewTableWithInit(tt, wasmedge.NullFuncRef())
		},
	} {
		t.Run(name, func(t *testing.T) {
			tableOf := func(limits wasmedge.Limits) (*wasmedge.Table, error) {
				tt, err := wasmedge.NewTableType(wasmedge.ValTypeFuncRef(), limits)
				if err != nil {
					t.Fatal(err)
				}
				defer tt.Close()
				return create(tt)
			}
			for _, min := range []uint64{10_000_001, 1 << 62} {
				if tab, err := tableOf(wasmedge.NewLimits64(min)); !errors.Is(err, wasmedge.ErrInvalidArgument) {
					tab.Close()
					t.Errorf("a table with %d elements = %v, want ErrInvalidArgument", min, err)
				}
			}
			tab, err := tableOf(wasmedge.NewLimits(1))
			if err != nil {
				t.Fatal(err)
			}
			defer tab.Close()
			for _, delta := range []uint64{10_000_000, 1 << 62, 1<<64 - 1} {
				if err := tab.Grow(delta); !errors.Is(err, wasmedge.ErrTableOutOfBounds) {
					t.Errorf("Grow(%d) = %v, want ErrTableOutOfBounds", delta, err)
				}
			}
			if err := tab.Grow(9); err != nil {
				t.Fatal(err)
			}
			if size, err := tab.Size(); err != nil || size != 10 {
				t.Fatalf("Size = %d, %v; want 10", size, err)
			}

			host, err := wasmedge.NewModule("T")
			if err != nil {
				t.Fatal(err)
			}
			defer host.Close()
			if err := host.AddTable("tab", tab); err != nil {
				t.Fatal(err)
			}
			vm, err := wasmedge.NewVM()
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			if err := vm.RegisterModule(host); err != nil {
				t.Fatal(err)
			}
			if err := vm.RegisterBytes("m", wasmGrowTableModule(true)); err != nil {
				t.Fatal(err)
			}
			checkGuestGrowth(t, vm, [][2]int32{{9_999_991, -1}, {1, 10}, {0, 11}})
		})
	}
}

// TestGuestTablesStayWithinTheConfiguredSize checks the table limit of a
// Config. It limits the tables that guests define. The limit applies to the
// growth through guest code and through Table.Grow.
func TestGuestTablesStayWithinTheConfiguredSize(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if size := cfg.MaxTableSize(); size != 10_000_000 {
		t.Fatalf("default MaxTableSize = %d, want 10000000", size)
	}
	if err := cfg.SetMaxTableSize(16); err != nil {
		t.Fatal(err)
	}
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterBytes("m", wasmGrowTableModule(false)); err != nil {
		t.Fatal(err)
	}
	m, err := vm.RegisteredModule("m")
	if err != nil {
		t.Fatal(err)
	}
	tab, err := m.FindTable("tab")
	if err != nil {
		t.Fatal(err)
	}
	if err := tab.Grow(16); !errors.Is(err, wasmedge.ErrTableOutOfBounds) {
		t.Fatalf("Grow(16) of a table with one element = %v, want ErrTableOutOfBounds", err)
	}
	if err := tab.Grow(14); err != nil {
		t.Fatalf("Grow(14): %v", err)
	}
	checkGuestGrowth(t, vm, [][2]int32{{2, -1}, {1, 15}, {0, 16}})
	if size, err := tab.Size(); err != nil || size != 16 {
		t.Fatalf("Size = %d, %v; want 16", size, err)
	}
}

// checkGuestGrowth calls the "grow" export of the registered module "m" for
// each step. The first number of a step is the argument. The second number is
// the expected result.
func checkGuestGrowth(t *testing.T, vm *wasmedge.VM, steps [][2]int32) {
	t.Helper()
	for _, step := range steps {
		got, err := vm.ExecuteRegistered("m", "grow", wasmedge.I32(step[0]))
		if err != nil {
			t.Fatal(err)
		}
		if n := got[0].MustGet[int32](); n != step[1] {
			t.Errorf("guest growth by %d = %d, want %d", step[0], n, step[1])
		}
	}
}

// TestConcurrentCallsThroughViewsOfATableOrMemory makes calls through several
// views of a table and a memory at the same time. Native WasmEdge does not
// synchronize the calls of a table or memory. Also, when a table grows, native
// code moves its elements. The binding serializes the calls across the views
// of the table or memory, such as the views that Module.FindTable returns.
func TestConcurrentCallsThroughViewsOfATableOrMemory(t *testing.T) {
	wasmedge.SetLogOff()
	const goroutines, grows = 4, 500
	limits, err := wasmedge.NewLimitsWithMax(1, 1+goroutines*grows)
	if err != nil {
		t.Fatal(err)
	}
	tt, err := wasmedge.NewTableType(wasmedge.ValTypeFuncRef(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer tt.Close()
	table, err := wasmedge.NewTable(tt)
	if err != nil {
		t.Fatal(err)
	}
	mt, err := wasmedge.NewMemoryType(limits)
	if err != nil {
		t.Fatal(err)
	}
	defer mt.Close()
	memory, err := wasmedge.NewMemory(mt)
	if err != nil {
		t.Fatal(err)
	}
	mod, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	if err := mod.AddTable("t", table); err != nil {
		t.Fatal(err)
	}
	if err := mod.AddMemory("m", memory); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var forged atomic.Int32
	for range goroutines {
		table, err := mod.FindTable("t")
		if err != nil {
			t.Fatal(err)
		}
		memory, err := mod.FindMemory("m")
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			for range grows {
				if err := table.Grow(1); err != nil {
					t.Error(err)
					return
				}
				// Every element is null.
				if v, err := table.Get(0); err != nil || !v.IsNullRef() {
					forged.Add(1)
				}
				if err := memory.Grow(1); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	view, err := mod.FindTable("t")
	if err != nil {
		t.Fatal(err)
	}
	if size, err := view.Size(); err != nil || size != 1+goroutines*grows {
		t.Errorf("table size = %d, %v; want %d", size, err, 1+goroutines*grows)
	}
	if n := forged.Load(); n != 0 {
		t.Errorf("%d reads of a null element failed or were not null", n)
	}
	mem, err := mod.FindMemory("m")
	if err != nil {
		t.Fatal(err)
	}
	if pages, err := mem.Pages(); err != nil || pages != 1+goroutines*grows {
		t.Errorf("memory pages = %d, %v; want %d", pages, err, 1+goroutines*grows)
	}
}

// TestNullsOfNewTablesPassTheTypeTestsOfGuests checks that the nulls of a
// table from NewTable are those of ref.null in guest code. This is also true
// for the nulls that Table.Grow adds. The type of such a null is the bottom
// type of the hierarchy. For this reason, the type tests of guest code accept
// such a null for any nullable type of the hierarchy.
func TestNullsOfNewTablesPassTheTypeTestsOfGuests(t *testing.T) {
	wasmedge.SetLogOff()
	imp := append(append(encodeName("T"), encodeName("tab")...), 0x01, wtFuncRef, 0x00, 0x01)
	// "test" is ref.test (ref null 0) of the element at its argument, where
	// type 0 is () -> ().
	module := assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil), encodeFuncType([]byte{wtI32}, []byte{wtI32})})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{1, 1}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("test"), 0x00, 0)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x20, 0x00, 0x25, 0x00, 0xfb, 0x15, 0x00)})),
	)
	limits, err := wasmedge.NewLimitsWithMax(1, 2)
	if err != nil {
		t.Fatal(err)
	}
	tt, err := wasmedge.NewTableType(wasmedge.ValTypeFuncRef(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer tt.Close()
	table, err := wasmedge.NewTable(tt)
	if err != nil {
		t.Fatal(err)
	}
	if err := table.Grow(1); err != nil {
		t.Fatal(err)
	}
	host, err := wasmedge.NewModule("T")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	if err := host.AddTable("tab", table); err != nil {
		t.Fatal(err)
	}
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterModule(host); err != nil {
		t.Fatal(err)
	}
	if err := vm.LoadBytes(module); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	for i := range int32(2) {
		got, err := vm.Execute("test", wasmedge.I32(i))
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := got[0].I32(); n != 1 {
			t.Errorf("ref.test (ref null 0) of the null in slot %d = %d, want 1", i, n)
		}
	}

	// A null of a new table of a concrete struct type must not have the type
	// index of another module, which the type test of a guest cannot resolve.
	structs := assembleModule(
		encodeSection(1, encodeVec([][]byte{
			{0x5f, 0x01, wtI32, 0x00},             // 0: (struct (field i32))
			{0x60, 0x01, 0x63, 0x00, 0x01, wtI32}, // 1: ((ref null 0)) -> i32
		})),
		encodeSection(3, []byte{1, 1}),
		encodeSection(4, encodeVec([][]byte{{0x63, 0x00, 0x00, 1}})), // table (ref null 0), 1
		encodeSection(7, encodeVec([][]byte{append(encodeName("test"), 0x00, 0), append(encodeName("t"), 0x01, 0)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x15, 0x00)})), // ref.test (ref null 0)
	)
	guest, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	if err := guest.LoadBytes(structs); err != nil {
		t.Fatal(err)
	}
	if err := guest.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := guest.Instantiate(); err != nil {
		t.Fatal(err)
	}
	active, err := guest.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	guestTable, err := active.FindTable("t")
	if err != nil {
		t.Fatal(err)
	}
	structType, err := guestTable.Type()
	if err != nil {
		t.Fatal(err)
	}
	structTable, err := wasmedge.NewTable(structType)
	if err != nil {
		t.Fatal(err)
	}
	defer structTable.Close()
	null, err := structTable.Get(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guest.Execute("test", null); err != nil {
		t.Errorf("ref.test of a null of a new table of a struct type: %v", err)
	}
}

func TestTableGlobalAndModuleFinalizedWorkflow(t *testing.T) {
	wasmedge.SetLogOff()

	// Standalone Global with Go 1.27 generic methods.
	gtVar, err := wasmedge.NewGlobalType(wasmedge.ValTypeI64(), wasmedge.MutabilityVar)
	if err != nil {
		t.Fatal(err)
	}
	defer gtVar.Close()

	gVar, err := wasmedge.NewGlobal(gtVar, wasmedge.I64(100))
	if err != nil {
		t.Fatal(err)
	}
	defer gVar.Close()

	if err := gVar.SetVal[int64](250); err != nil {
		t.Fatal(err)
	}
	if v, err := gVar.GetVal[int64](); err != nil || v != 250 {
		t.Fatalf("Global.GetVal[int64]() = %d, %v", v, err)
	}

	gtConst, err := wasmedge.NewGlobalType(wasmedge.ValTypeI32(), wasmedge.MutabilityConst)
	if err != nil {
		t.Fatal(err)
	}
	defer gtConst.Close()
	gConst, err := wasmedge.NewGlobal(gtConst, wasmedge.I32(7))
	if err != nil {
		t.Fatal(err)
	}
	defer gConst.Close()
	if err := gConst.Set(wasmedge.I32(8)); !errors.Is(err, wasmedge.ErrSetValueToConst) {
		t.Fatalf("Set on const global = %v, want ErrSetValueToConst", err)
	}

	// Table with init value.
	lim, _ := wasmedge.NewLimitsWithMax(2, 4)
	tt, err := wasmedge.NewTableType(wasmedge.ValTypeExternRef(), lim)
	if err != nil {
		t.Fatal(err)
	}
	defer tt.Close()

	ref := wasmedge.NewExternRef("default-slot")
	defer ref.Close()
	refVal, err := wasmedge.ExternRefVal(ref)
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := wasmedge.NewTableWithInit(tt, refVal)
	if err != nil {
		t.Fatal(err)
	}
	defer tbl.Close()

	slot0, err := tbl.Get(0)
	if err != nil {
		t.Fatal(err)
	}
	if s, ok, err := slot0.ExternRef(); err != nil || !ok || s != "default-slot" {
		t.Fatalf("Table slot 0 = %v, %v, %v", s, ok, err)
	}

	// Test hostData and the finalization contract of ModuleInstanceAdd* in
	// WasmEdge 0.19.0.
	hostMod, err := wasmedge.NewModuleWithData("env", "custom-host-meta")
	if err != nil {
		t.Fatal(err)
	}
	defer hostMod.Close()

	if meta, ok, err := hostMod.HostData(); err != nil || !ok || meta != "custom-host-meta" {
		t.Fatalf("HostData = %v, %v, %v", meta, ok, err)
	}

	ft, err := wasmedge.NewFunctionType(
		[]wasmedge.ValType{wasmedge.ValTypeI32(), wasmedge.ValTypeI32()},
		[]wasmedge.ValType{wasmedge.ValTypeI32()},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()

	fn1, err := wasmedge.NewFunction(ft, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{wasmedge.I32(args[0].MustGet[int32]() * args[1].MustGet[int32]())}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := hostMod.AddFunction("host_op", fn1); err != nil {
		t.Fatalf("AddFunction before execution: %v", err)
	}
	// fn1 is now disowned, so fn1.Type returns ErrClosed.
	if _, err := fn1.Type(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("disowned Function.Type() = %v, want ErrClosed", err)
	}

	// Run code through an Executor and a Store, with pre and post hooks, to
	// finalize hostMod.
	var preCount, postCount atomic.Int32
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	if err := exec.SetPreHostHook(func() { preCount.Add(1) }); err != nil {
		t.Fatal(err)
	}
	if err := exec.SetPostHostHook(func() { postCount.Add(1) }); err != nil {
		t.Fatal(err)
	}

	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := exec.RegisterImport(store, hostMod); err != nil {
		t.Fatal(err)
	}

	loader, _ := wasmedge.NewLoader(nil)
	defer loader.Close()
	validator, _ := wasmedge.NewValidator(nil)
	defer validator.Close()

	ast, err := loader.ParseBytes(wasmHostBridgeModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	if err := validator.Validate(ast); err != nil {
		t.Fatal(err)
	}

	inst, err := exec.Instantiate(store, ast)
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	callHostFn, err := inst.FindFunction("call_host")
	if err != nil {
		t.Fatal(err)
	}
	rets, err := exec.Invoke(callHostFn, wasmedge.I32(6), wasmedge.I32(7))
	if err != nil {
		t.Fatal(err)
	}
	if rets[0].MustGet[int32]() != 42 {
		t.Fatalf("Invoke call_host(6, 7) = %d, want 42", rets[0].MustGet[int32]())
	}
	if preCount.Load() != 1 || postCount.Load() != 1 {
		t.Fatalf("pre/post hooks = (%d, %d), want (1, 1)", preCount.Load(), postCount.Load())
	}

	// hostMod is now finalized in WasmEdge 0.19.0. The addition of another
	// function must fail with ErrWrongVMWorkflow, and the caller must keep
	// ownership of fn2.
	fn2, err := wasmedge.NewFunction(ft, func(_ *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{wasmedge.I32(0)}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn2.Close()

	err = hostMod.AddFunction("extra_fn", fn2)
	if !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("AddFunction after finalization = %v, want ErrWrongVMWorkflow", err)
	}
	// AddFunction did not take ownership of fn2 when it failed.
	if _, err := fn2.Type(); err != nil {
		t.Fatalf("fn2 should remain valid and owned by caller after failed AddFunction: %v", err)
	}
}

func TestBorrowedViewPinsOwnerAcrossGC(t *testing.T) {
	wasmedge.SetLogOff()

	var borrowedMem *wasmedge.Memory
	func() {
		vm, err := wasmedge.NewVM()
		if err != nil {
			t.Fatal(err)
		}
		if err := vm.LoadBytes(wasmHostBridgeModule()); err != nil {
			t.Fatal(err)
		}
		// Register env.host_op so Instantiate succeeds.
		mod, _ := wasmedge.NewModule("env")
		ft, _ := wasmedge.NewFunctionType(
			[]wasmedge.ValType{wasmedge.ValTypeI32(), wasmedge.ValTypeI32()},
			[]wasmedge.ValType{wasmedge.ValTypeI32()},
		)
		fn, _ := wasmedge.NewFunction(ft, func(_ *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
			return []wasmedge.Value{wasmedge.I32(0)}, nil
		}, 0)
		_ = ft.Close()
		_ = mod.AddFunction("host_op", fn)
		if err := vm.RegisterModule(mod); err != nil {
			t.Fatal(err)
		}
		if err := vm.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := vm.Instantiate(); err != nil {
			t.Fatal(err)
		}
		active, err := vm.ActiveModule()
		if err != nil {
			t.Fatal(err)
		}
		borrowedMem, err = active.FindMemory("memory")
		if err != nil {
			t.Fatal(err)
		}
		// Drop the local references to vm, mod, and active.
	}()

	runtime.GC()
	runtime.GC()

	// borrowedMem pins vm, which pins mod. Memory access must still succeed
	// safely.
	if err := borrowedMem.WriteVal[int32](0, 987654); err != nil {
		t.Fatalf("WriteVal on borrowed memory after GC: %v", err)
	}
	got, err := borrowedMem.ReadVal[int32](0)
	if err != nil || got != 987654 {
		t.Fatalf("ReadVal after GC = %d, %v", got, err)
	}
}

// TestExternalizedGuestObjectsStayWithTheirModule checks the externrefs that
// guest code makes from its own objects. Such an externref still belongs to
// the module that made the object. A host externref that a guest converts to
// anyref and back stays a Go value.
func TestExternalizedGuestObjectsStayWithTheirModule(t *testing.T) {
	wasmedge.SetLogOff()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var (
		kept     []wasmedge.Value
		inFrame  []wasmedge.Value
		frameErr error
	)
	hostType, err := wasmedge.NewFunctionType([]wasmedge.ValType{wasmedge.ValTypeExternRef()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hostType.Close()
	h, err := wasmedge.NewFunction(hostType, func(cf *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		kept = append(kept, args[0])
		mod, err := cf.Module()
		if err != nil {
			return nil, err
		}
		getExt, err := mod.FindFunction("get_ext")
		if err != nil {
			return nil, err
		}
		frameExec, err := cf.Executor()
		if err != nil {
			return nil, err
		}
		inFrame, frameErr = frameExec.Invoke(getExt, args[0])
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	if err := env.AddFunction("h", h); err != nil {
		t.Fatal(err)
	}
	if err := exec.RegisterImport(store, env); err != nil {
		t.Fatal(err)
	}
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmExternGCModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	if err := validator.Validate(ast); err != nil {
		t.Fatal(err)
	}
	first, err := exec.Instantiate(store, ast)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := exec.Instantiate(store, ast)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	function := func(mod *wasmedge.Module, name string) *wasmedge.Function {
		t.Helper()
		fn, err := mod.FindFunction(name)
		if err != nil {
			t.Fatal(err)
		}
		return fn
	}

	if _, err := exec.Invoke(function(first, "run")); err != nil {
		t.Fatal(err)
	}
	if frameErr != nil || len(inFrame) != 1 || inFrame[0].MustGet[int32]() != 7 {
		t.Fatalf("get_ext of the calling module's object = %v, %v", inFrame, frameErr)
	}
	object := kept[0]
	if v, ok, err := object.ExternRef(); v != nil || ok || !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("ExternRef of a guest object = %v, %v, %v", v, ok, err)
	}
	// The object was valid only during the callback that received it.
	for _, mod := range []*wasmedge.Module{first, second} {
		if _, err := exec.Invoke(function(mod, "get_ext"), object); !errors.Is(err, wasmedge.ErrClosed) {
			t.Fatalf("get_ext of a guest object after its callback: %v", err)
		}
	}

	tableType, err := wasmedge.NewTableType(wasmedge.ValTypeExternRef(), wasmedge.Limits{Min: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer tableType.Close()
	table, err := wasmedge.NewTable(tableType)
	if err != nil {
		t.Fatal(err)
	}
	defer table.Close()
	if err := table.Set(0, object); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("storing a guest object in a table: %v", err)
	}
	globalType, err := wasmedge.NewGlobalType(wasmedge.ValTypeExternRef(), wasmedge.MutabilityVar)
	if err != nil {
		t.Fatal(err)
	}
	defer globalType.Close()
	global, err := wasmedge.NewGlobal(globalType, wasmedge.NullExternRef())
	if err != nil {
		t.Fatal(err)
	}
	defer global.Close()
	if err := global.Set(object); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("storing a guest object in a global: %v", err)
	}

	resultType, err := wasmedge.NewFunctionType(nil, []wasmedge.ValType{wasmedge.ValTypeExternRef()})
	if err != nil {
		t.Fatal(err)
	}
	defer resultType.Close()
	host, err := wasmedge.NewFunction(resultType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{object}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	if _, err := exec.Invoke(host); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("host result that the call did not receive: %v", err)
	}

	if _, err := exec.Invoke(function(second, "run_i31"), wasmedge.I32(7)); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := kept[len(kept)-1].ExternRef(); v != nil || ok || !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("ExternRef of an i31 = %v, %v, %v", v, ok, err)
	}

	ref := wasmedge.NewExternRef("go value")
	defer ref.Close()
	hostRef, err := wasmedge.ExternRefVal(ref)
	if err != nil {
		t.Fatal(err)
	}
	back, err := exec.Invoke(function(second, "roundtrip"), hostRef)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok, err := back[0].ExternRef(); v != "go value" || !ok || err != nil {
		t.Fatalf("ExternRef of a converted host externref = %v, %v, %v", v, ok, err)
	}
}

// TestGoNullsPassTheTypeTestsOfGuestNulls checks that the type tests of guest
// code accept a null from Go like a null of their own.
func TestGoNullsPassTheTypeTestsOfGuestNulls(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.LoadBytes(wasmNullTestModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	nilFunc, err := wasmedge.FuncRefVal(nil)
	if err != nil {
		t.Fatal(err)
	}
	nilExtern, err := wasmedge.ExternRefVal(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []struct {
		name string
		arg  wasmedge.Value
	}{
		{"test_fr", wasmedge.NullFuncRef()},
		{"test_fr", nilFunc},
		{"cast_fr", wasmedge.NullFuncRef()},
		{"test_typed", wasmedge.NullFuncRef()},
		// A nullable parameter accepts every null.
		{"take_struct", wasmedge.NullFuncRef()},
		{"test_ext", wasmedge.NullExternRef()},
		{"test_ext", nilExtern},
	} {
		if got, err := vm.Execute(call.name, call.arg); err != nil || got[0].MustGet[int32]() != 1 {
			t.Errorf("%s(%v) = %v, %v; want 1", call.name, call.arg, got, err)
		}
	}
}

// TestNullArgumentForANonNullableParameter checks that each way to call a
// function refuses a null argument for a parameter of a non-nullable type.
func TestNullArgumentForANonNullableParameter(t *testing.T) {
	wasmedge.SetLogOff()
	// f: ((ref 0)) -> i32 returns ref.is_null of its argument.
	module := assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtI32}), {0x60, 0x01, 0x64, 0x00, 0x01, wtI32}})),
		encodeSection(3, []byte{1, 1}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("f"), 0x00, 0)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x20, 0x00, 0xd1)})),
	)
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(module, "f", wasmedge.NullFuncRef()); !errors.Is(err, wasmedge.ErrNonNullRequired) {
		t.Fatalf("RunBytes(f, null) = %v, want ErrNonNullRequired", err)
	}
	if err := vm.LoadBytes(module); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	active, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	f, err := active.FindFunction("f")
	if err != nil {
		t.Fatal(err)
	}
	exec, err := vm.Executor()
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]func() error{
		"Execute": func() error { _, err := vm.Execute("f", wasmedge.NullFuncRef()); return err },
		"ExecuteContext": func() error {
			_, err := vm.ExecuteContext(context.Background(), "f", wasmedge.NullFuncRef())
			return err
		},
		"Invoke": func() error { _, err := exec.Invoke(f, wasmedge.NullFuncRef()); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, wasmedge.ErrNonNullRequired) {
			t.Errorf("%s(f, null) = %v, want ErrNonNullRequired", name, err)
		}
	}

	// A run instantiates the module that it calls before the call starts.
	path := filepath.Join(t.TempDir(), "f.wasm")
	if err := os.WriteFile(path, module, 0o600); err != nil {
		t.Fatal(err)
	}
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(module)
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	result := func(a *wasmedge.Async, err error) error {
		if err != nil {
			return err
		}
		defer a.Close()
		_, err = a.Result()
		return err
	}
	ctx := context.Background()
	null := wasmedge.NullFuncRef()
	for _, mode := range []wasmedge.RunMode{wasmedge.RunModeInterpreter, wasmedge.RunModeJIT} {
		cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(mode))
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		runVM, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer runVM.Close()
		runs := map[string]func() error{
			"AsyncRunBytes": func() error { return result(runVM.AsyncRunBytes(module, "f", null)) },
			"AsyncRunFile":  func() error { return result(runVM.AsyncRunFile(path, "f", null)) },
			"AsyncRunAST":   func() error { return result(runVM.AsyncRunAST(ast, "f", null)) },
			"RunBytesContext": func() error {
				_, err := runVM.RunBytesContext(ctx, module, "f", null)
				return err
			},
			"RunFileContext": func() error { _, err := runVM.RunFileContext(ctx, path, "f", null); return err },
			"RunASTContext":  func() error { _, err := runVM.RunASTContext(ctx, ast, "f", null); return err },
		}
		for name, run := range runs {
			if err := run(); !errors.Is(err, wasmedge.ErrNonNullRequired) {
				t.Errorf("%v: %s(f, null) = %v, want ErrNonNullRequired", mode, name, err)
			}
		}
		// The check applies only to the arguments of a reference type.
		if got, err := runVM.RunBytesContext(ctx, wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil || got[0].MustGet[int32]() != 3 {
			t.Errorf("%v: RunBytesContext(add, 1, 2) = %v, %v", mode, got, err)
		}
	}
}

// TestFunctionsFromValuesAcceptNoReferenceArguments checks that a function
// from a reference value accepts no non-null reference argument. The binding
// cannot tell which module such a function belongs to. The value can come
// from a module or callback that only reaches the function. For example, Y
// reaches the function of X that Y imports. If such a function accepts a
// non-null reference argument, X can keep it after Y is gone.
func TestFunctionsFromValuesAcceptNoReferenceArguments(t *testing.T) {
	wasmedge.SetLogOff()
	sinkType, answerType := encodeFuncType([]byte{wtFuncRef}, nil), encodeFuncType(nil, []byte{wtI32})
	x := assembleModule( // store keeps its argument in slot 0 of the table, which call0 calls
		encodeSection(1, encodeVec([][]byte{sinkType, answerType})),
		encodeSection(3, encodeVec([][]byte{{0x00}, {0x01}})),
		encodeSection(4, encodeVec([][]byte{{wtFuncRef, 0x00, 0x01}})),
		encodeSection(7, encodeVec([][]byte{append(encodeName("store"), 0x00, 0x00), append(encodeName("call0"), 0x00, 0x01)})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x41, 0x00, 0x20, 0x00, 0x26, 0x00),
			encodeCodeBody(nil, 0x41, 0x00, 0x11, 0x01, 0x00),
		})),
	)
	y := assembleModule( // exposes env.store through get and its table
		encodeSection(1, encodeVec([][]byte{sinkType, answerType, encodeFuncType(nil, []byte{wtFuncRef})})),
		encodeSection(2, encodeVec([][]byte{append(append(encodeName("env"), encodeName("store")...), 0x00, 0x00)})),
		encodeSection(3, encodeVec([][]byte{{0x02}, {0x01}})),
		encodeSection(4, encodeVec([][]byte{{wtFuncRef, 0x00, 0x01}})),
		encodeSection(7, encodeVec([][]byte{append(encodeName("get"), 0x00, 0x01), append(encodeName("answer"), 0x00, 0x02), append(encodeName("tab"), 0x01, 0x00)})),
		encodeSection(9, encodeVec([][]byte{{0x00, 0x41, 0x00, 0x0b, 0x01, 0x00}})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0xd2, 0x00), encodeCodeBody(nil, 0x41, 42)})),
	)
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	parse := func(wasm []byte) *wasmedge.ASTModule {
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
	find := func(m *wasmedge.Module, name string) *wasmedge.Function {
		t.Helper()
		fn, err := m.FindFunction(name)
		if err != nil {
			t.Fatal(err)
		}
		return fn
	}
	funcRef := func(fn *wasmedge.Function) wasmedge.Value {
		t.Helper()
		v, err := wasmedge.FuncRefVal(fn)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	xMod, err := exec.Register(store, parse(x), "env")
	if err != nil {
		t.Fatal(err)
	}
	defer xMod.Close()
	yMod, err := exec.Instantiate(store, parse(y))
	if err != nil {
		t.Fatal(err)
	}
	defer yMod.Close()
	answer := funcRef(find(yMod, "answer"))
	if _, err := exec.Invoke(find(xMod, "store"), answer); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("store of X with a reference to Y: %v", err)
	}

	got, err := exec.Invoke(find(yMod, "get"))
	if err != nil {
		t.Fatal(err)
	}
	fromResult, err := got[0].FuncRef()
	if err != nil {
		t.Fatal(err)
	}
	tab, err := yMod.FindTable("tab")
	if err != nil {
		t.Fatal(err)
	}
	elem, err := tab.Get(0)
	if err != nil {
		t.Fatal(err)
	}
	fromTable, err := elem.FuncRef()
	if err != nil {
		t.Fatal(err)
	}
	for name, fn := range map[string]*wasmedge.Function{"a result": fromResult, "a table": fromTable} {
		if _, err := exec.Invoke(fn, answer); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			t.Fatalf("function from %s with a reference to Y: %v", name, err)
		}
		if _, err := exec.Invoke(fn, wasmedge.NullFuncRef()); err != nil {
			t.Fatalf("function from %s with a null reference: %v", name, err)
		}
	}

	hostType, err := wasmedge.NewFunctionType([]wasmedge.ValType{wasmedge.ValTypeFuncRef(), wasmedge.ValTypeFuncRef()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hostType.Close()
	var inner error
	host, err := wasmedge.NewFunction(hostType, func(cf *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		fn, err := args[0].FuncRef()
		if err != nil {
			return nil, err
		}
		e, err := cf.Executor()
		if err != nil {
			return nil, err
		}
		_, inner = e.Invoke(fn, args[1])
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	if _, err := exec.Invoke(host, funcRef(find(xMod, "store")), answer); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(inner, wasmedge.ErrInvalidArgument) {
		t.Fatalf("function from a callback argument with a reference from another argument: %v", inner)
	}
}

// TestGoExternRefsAreNonNullForGuests checks that a non-null externref from Go
// has the non-nullable type (ref extern) for the type tests of guest code.
// This is true for a host result and for the value of a global.
func TestGoExternRefsAreNonNullForGuests(t *testing.T) {
	wasmedge.SetLogOff()
	ref := wasmedge.NewExternRef("x")
	defer ref.Close()
	val, err := wasmedge.ExternRefVal(ref)
	if err != nil {
		t.Fatal(err)
	}
	resultType, err := wasmedge.NewFunctionType(nil, []wasmedge.ValType{wasmedge.ValTypeExternRef()})
	if err != nil {
		t.Fatal(err)
	}
	defer resultType.Close()
	get, err := wasmedge.NewFunction(resultType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{val}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	globalType, err := wasmedge.NewGlobalType(wasmedge.ValTypeExternRef(), wasmedge.MutabilityConst)
	if err != nil {
		t.Fatal(err)
	}
	defer globalType.Close()
	global, err := wasmedge.NewGlobal(globalType, val)
	if err != nil {
		t.Fatal(err)
	}
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	if err := env.AddFunction("get", get); err != nil {
		t.Fatal(err)
	}
	if err := env.AddGlobal("g", global); err != nil {
		t.Fatal(err)
	}
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	refTest := []byte{0xfb, 0x14, wtExternRef} // ref.test (ref extern)
	module := assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtExternRef}), encodeFuncType(nil, []byte{wtI32})})),
		encodeSection(2, encodeVec([][]byte{
			append(append(encodeName("env"), encodeName("get")...), 0x00, 0x00),
			append(append(encodeName("env"), encodeName("g")...), 0x03, wtExternRef, 0x00),
		})),
		encodeSection(3, encodeVec([][]byte{{1}, {1}})),
		encodeSection(7, encodeVec([][]byte{append(encodeName("result"), 0x00, 1), append(encodeName("global"), 0x00, 2)})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, append([]byte{0x10, 0x00}, refTest...)...),
			encodeCodeBody(nil, append([]byte{0x23, 0x00}, refTest...)...),
		})),
	)
	if got, err := vm.RunBytes(module, "result"); err != nil || got[0].MustGet[int32]() != 1 {
		t.Fatalf("ref.test (ref extern) of a host result = %v, %v; want 1", got, err)
	}
	if got, err := vm.Execute("global"); err != nil || got[0].MustGet[int32]() != 1 {
		t.Fatalf("ref.test (ref extern) of a host global = %v, %v; want 1", got, err)
	}
	if v, err := wasmedge.ExternRefVal(&wasmedge.ExternRef{}); err != nil || !v.IsNullRef() {
		t.Fatalf("ExternRefVal of a zero ExternRef = %v, %v; want a null externref", v, err)
	}
}

// TestHostFuncRefResultsKeepTheirGuestType checks that a host function that
// returns a funcref that it received returns it with the type that the guest
// gave it. This is also true after FuncRefVal makes the funcref again. Thus
// the type tests of guest code see the type of the function instead of func.
func TestHostFuncRefResultsKeepTheirGuestType(t *testing.T) {
	wasmedge.SetLogOff()
	refs := []wasmedge.ValType{wasmedge.ValTypeFuncRef()}
	ft, err := wasmedge.NewFunctionType(refs, refs)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	h, err := wasmedge.NewFunction(ft, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		fn, err := args[0].FuncRef()
		if err != nil {
			return nil, err
		}
		v, err := wasmedge.FuncRefVal(fn)
		return []wasmedge.Value{v}, err
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	if err := env.AddFunction("h", h); err != nil {
		t.Fatal(err)
	}
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	module := assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil), encodeFuncType([]byte{wtFuncRef}, []byte{wtFuncRef}), encodeFuncType(nil, []byte{wtI32})})),
		encodeSection(2, encodeVec([][]byte{append(append(encodeName("env"), encodeName("h")...), 0x00, 0x01)})),
		encodeSection(3, encodeVec([][]byte{{0}, {2}})),
		encodeSection(7, encodeVec([][]byte{append(encodeName("test"), 0x00, 2)})),
		encodeSection(9, encodeVec([][]byte{{0x03, 0x00, 0x01, 0x01}})), // (elem declare func 1)
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil),
			// ref.func 1, call env.h, ref.test (ref null 0)
			encodeCodeBody(nil, 0xd2, 0x01, 0x10, 0x00, 0xfb, 0x15, 0x00),
		})),
	)
	if got, err := vm.RunBytes(module, "test"); err != nil || got[0].MustGet[int32]() != 1 {
		t.Fatalf("ref.test of the function's own type on a host result = %v, %v; want 1", got, err)
	}
}

// TestValidationWaitsForTheUsesOfTheModule checks that a validation waits for
// the other native uses of the module. The reason is that validation writes
// the module in place. In this test, the other use is an instantiation whose
// start function blocks. A host callback gets ErrWrongVMWorkflow instead of a
// wait, because its caller can be such a use.
func TestValidationWaitsForTheUsesOfTheModule(t *testing.T) {
	wasmedge.SetLogOff()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	ast, err := loader.ParseBytes(wasmStartModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	if err := validator.Validate(ast); err != nil {
		t.Fatal(err)
	}
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	var inCallback error
	start, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		inCallback = validator.Validate(ast)
		close(entered)
		<-release
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	if err := env.AddFunction("start", start); err != nil {
		t.Fatal(err)
	}
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	if err := exec.RegisterImport(store, env); err != nil {
		t.Fatal(err)
	}
	instantiated := make(chan error, 1)
	go func() {
		m, err := exec.Instantiate(store, ast)
		if err == nil {
			m.Close()
		}
		instantiated <- err
	}()
	<-entered
	if !errors.Is(inCallback, wasmedge.ErrWrongVMWorkflow) {
		t.Errorf("Validate of the module in a callback of its instantiation = %v, want ErrWrongVMWorkflow", inCallback)
	}
	validated := make(chan error, 1)
	go func() { validated <- validator.Validate(ast) }()
	select {
	case err := <-validated:
		close(release)
		t.Fatalf("Validate = %v during an instantiation of the module", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-instantiated; err != nil {
		t.Fatal(err)
	}
	if err := <-validated; err != nil {
		t.Fatal(err)
	}
}
