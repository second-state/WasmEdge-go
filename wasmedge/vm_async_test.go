package wasmedge_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

func TestVMExecutionMultiValueAndErrors(t *testing.T) {
	wasmedge.SetLogOff()

	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()

	wasm := wasmMathModule()
	rets, err := vm.RunBytes(wasm, "add", wasmedge.I32(19), wasmedge.I32(23))
	if err != nil {
		t.Fatal(err)
	}
	if len(rets) != 1 || rets[0].MustGet[int32]() != 42 {
		t.Fatalf("add(19, 23) = %v", rets)
	}

	// A multi-value return through Execute.
	rets, err = vm.Execute("divmod", wasmedge.I32(17), wasmedge.I32(5))
	if err != nil {
		t.Fatal(err)
	}
	if len(rets) != 2 || rets[0].MustGet[int32]() != 3 || rets[1].MustGet[int32]() != 2 {
		t.Fatalf("divmod(17, 5) = %v, want [3, 2]", rets)
	}
	if _, err := vm.Execute("add", wasmedge.I32(1), wasmedge.Value{}); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("Execute with an uninitialized argument = %v", err)
	}
	if _, err := vm.AsyncExecute("add", wasmedge.I32(1), wasmedge.Value{}); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("AsyncExecute with an uninitialized argument = %v", err)
	}

	// errors.Is matches the error of a trap.
	_, err = vm.Execute("divmod", wasmedge.I32(17), wasmedge.I32(0))
	if !errors.Is(err, wasmedge.ErrDivideByZero) {
		t.Fatalf("divmod(17, 0) err = %v, want ErrDivideByZero", err)
	}

	_, err = vm.Execute("nonexistent")
	if !errors.Is(err, wasmedge.ErrFuncNotFound) {
		t.Fatalf("Execute nonexistent err = %v, want ErrFuncNotFound", err)
	}

	funcs, err := vm.ExportedFunctions()
	if err != nil || len(funcs) != 3 {
		t.Fatalf("ExportedFunctions() = %d, %v; want 3", len(funcs), err)
	}
}

func TestHostFuncErrorPropagationTerminatePanicAndCallFrame(t *testing.T) {
	wasmedge.SetLogOff()

	sentinelErr := errors.New("database connection lost")

	var leakedFrame *wasmedge.CallFrame
	var leakedMem *wasmedge.Memory
	var leakedExport *wasmedge.Memory

	ft, err := wasmedge.NewFunctionType(
		[]wasmedge.ValType{wasmedge.ValTypeI32(), wasmedge.ValTypeI32()},
		[]wasmedge.ValType{wasmedge.ValTypeI32()},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()

	hostMod, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer hostMod.Close()

	fn, err := wasmedge.NewFunction(ft, func(cf *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		leakedFrame = cf
		mem, merr := cf.Memory(0)
		if merr != nil {
			return nil, merr
		}
		leakedMem = mem
		module, err := cf.Module()
		if err != nil {
			return nil, err
		}
		leakedExport, err = module.FindMemory("memory")
		if err != nil {
			return nil, err
		}

		mode := args[0].MustGet[int32]()
		arg := args[1].MustGet[int32]()
		switch mode {
		case 0: // Write to guest memory and return a value.
			if err := mem.WriteVal[int32](128, arg*10); err != nil {
				return nil, err
			}
			return []wasmedge.Value{wasmedge.I32(arg + 1)}, nil
		case 1: // Return a rich Go error.
			return nil, sentinelErr
		case 2: // A clean termination.
			return []wasmedge.Value{wasmedge.I32(0)}, wasmedge.ErrTerminate
		case 3: // A panic in the Go host function.
			panic("boom inside host callback")
		default:
			return []wasmedge.Value{wasmedge.I32(0)}, nil
		}
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := hostMod.AddFunction("host_op", fn); err != nil {
		t.Fatal(err)
	}

	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()

	if err := vm.RegisterModule(hostMod); err != nil {
		t.Fatal(err)
	}
	if err := vm.LoadBytes(wasmHostBridgeModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}

	// Mode 0: a normal call that writes to guest memory. After the callback
	// returns, the binding closes the CallFrame.
	rets, err := vm.Execute("call_host", wasmedge.I32(0), wasmedge.I32(7))
	if err != nil || rets[0].MustGet[int32]() != 8 {
		t.Fatalf("mode 0 = %v, %v", rets, err)
	}
	// After the callback returns, the CallFrame that it kept, and each Memory
	// from that CallFrame, must fail safely with ErrClosed.
	if _, err := leakedFrame.Memory(0); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("leakedFrame.Memory(0) = %v, want ErrClosed", err)
	}
	if _, err := leakedMem.ReadVal[int32](128); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("leakedMem.ReadVal = %v, want ErrClosed", err)
	}
	if _, err := leakedExport.Pages(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("call frame descendant: %v, want ErrClosed", err)
	}
	// Verify the guest memory through ActiveModule.
	active, _ := vm.ActiveModule()
	guestMem, _ := active.FindMemory("memory")
	if v, err := guestMem.ReadVal[int32](128); err != nil || v != 70 {
		t.Fatalf("guest memory[128] = %d, %v; want 70", v, err)
	}

	// Mode 1: the Go sentinel error stays intact across the C/Wasm boundary.
	_, err = vm.Execute("call_host", wasmedge.I32(1), wasmedge.I32(0))
	if !errors.Is(err, sentinelErr) || !errors.Is(err, wasmedge.ErrHostFuncError) {
		t.Fatalf("mode 1 err = %v; want wrapping sentinelErr and ErrHostFuncError", err)
	}

	// Mode 2: ErrTerminate stops the execution cleanly, without an error.
	_, err = vm.Execute("call_host", wasmedge.I32(2), wasmedge.I32(0))
	if err != nil {
		t.Fatalf("mode 2 ErrTerminate returned error %v, want nil", err)
	}

	// Mode 3: the binding safely recovers a panic in the host function as a
	// *HostPanicError.
	_, err = vm.Execute("call_host", wasmedge.I32(3), wasmedge.I32(0))
	var panicErr *wasmedge.HostPanicError
	if !errors.As(err, &panicErr) || panicErr.Value != "boom inside host callback" {
		t.Fatalf("mode 3 err = %v, want *HostPanicError", err)
	}
}

func TestExternRefAndSIMDInVM(t *testing.T) {
	wasmedge.SetLogOff()

	cfg, err := wasmedge.NewConfig(
		wasmedge.WithProposals(wasmedge.ProposalReferenceTypes, wasmedge.ProposalSIMD),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()

	if err := vm.LoadBytes(wasmRefAndSIMDModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}

	type session struct{ User string }
	ref := wasmedge.NewExternRef(&session{User: "alice"})
	defer ref.Close()
	rv, err := wasmedge.ExternRefVal(ref)
	if err != nil {
		t.Fatal(err)
	}

	rets, err := vm.Execute("is_null_extern", rv)
	if err != nil || rets[0].MustGet[int32]() != 0 {
		t.Fatalf("is_null_extern(non-null) = %v, %v", rets, err)
	}
	rets, err = vm.Execute("is_null_extern", wasmedge.NullExternRef())
	if err != nil || rets[0].MustGet[int32]() != 1 {
		t.Fatalf("is_null_extern(null) = %v, %v", rets, err)
	}

	rets, err = vm.Execute("echo_extern", rv)
	if err != nil {
		t.Fatal(err)
	}
	gotObj, ok, err := rets[0].ExternRef()
	if err != nil || !ok || gotObj.(*session).User != "alice" {
		t.Fatalf("echo_extern = %v, %v, %v", gotObj, ok, err)
	}

	vec := wasmedge.NewV128(0xfedcba9876543210, 0x0123456789abcdef)
	rets, err = vm.Execute("echo_v128", wasmedge.V128Val(vec))
	if err != nil || rets[0].MustGet[wasmedge.V128]() != vec {
		t.Fatalf("echo_v128 = %v, %v", rets, err)
	}
}

func TestContextCancellationAndStatisticsCostLimit(t *testing.T) {
	wasmedge.SetLogOff()

	cfg, err := wasmedge.NewConfig(
		wasmedge.WithInstructionCounting(true),
		wasmedge.WithCostMeasuring(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()

	if err := vm.LoadBytes(wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}

	// 1. The timeout of a context cancels a long Wasm spin loop.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, err = vm.ExecuteContext(ctx, "spin", wasmedge.I64(1_000_000_000_000))
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, wasmedge.ErrInterrupted) {
		t.Fatalf("ExecuteContext timeout err = %v; want DeadlineExceeded + ErrInterrupted", err)
	}

	// 2. The instruction counting and the cost limit of statistics.
	stat, err := vm.Statistics()
	if err != nil {
		t.Fatal(err)
	}
	if err := stat.Clear(); err != nil {
		t.Fatal(err)
	}
	costTable := make([]uint64, 512)
	for i := range costTable {
		costTable[i] = 1
	}
	if err := stat.SetCostTable(costTable); err != nil {
		t.Fatal(err)
	}
	if err := stat.SetCostLimit(100); err != nil {
		t.Fatal(err)
	}

	_, err = vm.Execute("spin", wasmedge.I64(10_000))
	if !errors.Is(err, wasmedge.ErrCostLimitExceeded) {
		t.Fatalf("Execute with CostLimit=100 err = %v, want ErrCostLimitExceeded", err)
	}
	if count, err := stat.InstrCount(); err != nil || count == 0 {
		t.Fatalf("InstrCount = %d, %v; want > 0", count, err)
	}
}

// TestCostTableIndexIsTheNativePosition checks which entries of the cost table
// the instructions of a function use. SetCostTable documents these positions.
// If a WasmEdge release moves them, its documentation must change too.
func TestCostTableIndexIsTheNativePosition(t *testing.T) {
	cfg, err := wasmedge.NewConfig(wasmedge.WithCostMeasuring(true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	stat, err := vm.Statistics()
	if err != nil {
		t.Fatal(err)
	}
	costs := make([]uint64, 256)
	costs[8], costs[96] = 1, 10          // end and i32.add
	costs[0x0b], costs[0x6a] = 100, 1000 // their opcodes, the positions of others
	if err := stat.SetCostTable(costs); err != nil {
		t.Fatal(err)
	}
	// The body of add is: local.get 0, local.get 1, i32.add, end.
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	if cost, err := stat.TotalCost(); cost != 11 || err != nil {
		t.Fatalf("TotalCost = %d, %v; want 11, the cost of end and i32.add", cost, err)
	}
}

// TestCostLimitSetBeforeAttachingStatistics checks that a cost limit stays
// when native code attaches the statistics to executors later. Native code
// sets the cost limit of statistics from the configuration of each executor
// that it attaches them to.
func TestCostLimitSetBeforeAttachingStatistics(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithCostMeasuring(true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	stat, err := wasmedge.NewStatistics()
	if err != nil {
		t.Fatal(err)
	}
	defer stat.Close()
	costTable := make([]uint64, 512)
	for i := range costTable {
		costTable[i] = 1
	}
	if err := stat.SetCostTable(costTable); err != nil {
		t.Fatal(err)
	}
	if err := stat.SetCostLimit(100); err != nil {
		t.Fatal(err)
	}
	var execs []*wasmedge.Executor
	for range 2 {
		exec, err := wasmedge.NewExecutor(wasmedge.WithExecutorConfig(cfg), wasmedge.WithStatistics(stat))
		if err != nil {
			t.Fatal(err)
		}
		defer exec.Close()
		execs = append(execs, exec)
	}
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
	mod, err := execs[0].Instantiate(store, ast)
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	spin, err := mod.FindFunction("spin")
	if err != nil {
		t.Fatal(err)
	}
	for i, exec := range execs {
		if _, err := exec.Invoke(spin, wasmedge.I64(10_000)); !errors.Is(err, wasmedge.ErrCostLimitExceeded) {
			t.Fatalf("spin through executor %d = %v, want ErrCostLimitExceeded", i, err)
		}
	}
}

// TestCostLimitOfVMStatisticsSurvivesAttachingAnotherView checks that the
// views that VM.Statistics returns share the cost limit of the VM's
// statistics. The attachment of one view to a new executor keeps the limit
// that another view set.
func TestCostLimitOfVMStatisticsSurvivesAttachingAnotherView(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithCostMeasuring(true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.LoadBytes(wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	limited, err := vm.Statistics()
	if err != nil {
		t.Fatal(err)
	}
	if err := limited.SetCostLimit(100); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.Execute("spin", wasmedge.I64(10_000)); !errors.Is(err, wasmedge.ErrCostLimitExceeded) {
		t.Fatalf("spin = %v, want ErrCostLimitExceeded", err)
	}
	other, err := vm.Statistics()
	if err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor(wasmedge.WithExecutorConfig(cfg), wasmedge.WithStatistics(other))
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	if _, err := vm.Execute("spin", wasmedge.I64(10_000)); !errors.Is(err, wasmedge.ErrCostLimitExceeded) {
		t.Fatalf("spin after attaching another view to an executor = %v, want ErrCostLimitExceeded", err)
	}
}

func TestWASIAndAliasRegistration(t *testing.T) {
	wasmedge.SetLogOff()

	cfg, err := wasmedge.NewConfig(wasmedge.WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()

	wasiMod, err := vm.WASIModule()
	if err != nil {
		t.Fatal(err)
	}
	if err := wasiMod.InitWASI(wasmedge.WASIConfig{
		Args: []string{"prog", "--flag", "val"},
		Envs: []string{"APP_ENV=test"},
	}); err != nil {
		t.Fatal(err)
	}

	rets, err := vm.RunBytes(wasmWASIModule(), "argc")
	if err != nil || rets[0].MustGet[int32]() != 3 {
		t.Fatalf("WASI argc = %v, %v; want 3", rets, err)
	}

	_, err = vm.Execute("exit_with", wasmedge.I32(77))
	if err != nil {
		t.Fatalf("WASI proc_exit(77) returned error: %v", err)
	}
	if code, err := wasiMod.WASIExitCode(); err != nil || code != 77 {
		t.Fatalf("WASIExitCode = %d, %v; want 77", code, err)
	}
	// The store returns a plain module view. Native WASI stdio identifies it
	// as an initialized WASI module.
	store, err := vm.Store()
	if err != nil {
		t.Fatal(err)
	}
	wasiName, err := wasiMod.Name()
	if err != nil {
		t.Fatal(err)
	}
	found, err := store.FindModule(wasiName)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := found.WASIExitCode(); err != nil || code != 77 {
		t.Fatalf("WASIExitCode through the store = %d, %v; want 77", code, err)
	}
	// Native WasmEdge reports EXIT_FAILURE for other modules.
	active, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	host, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	for name, mod := range map[string]*wasmedge.Module{"instantiated": active, "host": host} {
		if code, err := mod.WASIExitCode(); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			t.Fatalf("WASIExitCode of the %s module = %d, %v; want ErrWrongVMWorkflow", name, code, err)
		}
	}

	// Test RegisterBytes, RegisterModuleWithAlias, and DeleteRegisteredModule.
	if err := vm.RegisterBytes("math_v1", wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	regMod, err := vm.RegisteredModule("math_v1")
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModuleWithAlias("math_alias", regMod); err != nil {
		t.Fatal(err)
	}
	rets, err = vm.ExecuteRegistered("math_alias", "add", wasmedge.I32(10), wasmedge.I32(5))
	if err != nil || rets[0].MustGet[int32]() != 15 {
		t.Fatalf("ExecuteRegistered alias = %v, %v", rets, err)
	}
	if err := vm.DeleteRegisteredModule("math_alias"); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RegisteredModule("math_alias"); !errors.Is(err, wasmedge.ErrNotFound) {
		t.Fatalf("RegisteredModule after DeleteRegisteredModule = %v, want ErrNotFound", err)
	}
}

func TestAOTCompilerAndExecution(t *testing.T) {
	wasmedge.SetLogOff()

	cfg, err := wasmedge.NewConfig(
		wasmedge.WithCompilerOutputFormat(wasmedge.CompilerOutputWasm),
		wasmedge.WithCompilerOptLevel(wasmedge.CompilerOptO1),
		wasmedge.WithRunMode(wasmedge.RunModeAOT),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	compiler, err := wasmedge.NewCompiler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer compiler.Close()

	outPath := filepath.Join(t.TempDir(), "math_aot.wasm")
	if err := compiler.CompileBytes(wasmMathModule(), outPath); err != nil {
		t.Fatalf("CompileBytes: %v", err)
	}
	if info, err := os.Stat(outPath); err != nil || info.Size() == 0 {
		t.Fatalf("compiled file stat = %v, %v", info, err)
	}

	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()

	rets, err := vm.RunFile(outPath, "add", wasmedge.I32(100), wasmedge.I32(23))
	if err != nil {
		t.Fatalf("RunFile(AOT): %v", err)
	}
	if rets[0].MustGet[int32]() != 123 {
		t.Fatalf("AOT add(100, 23) = %d, want 123", rets[0].MustGet[int32]())
	}

	aotLoader, err := vm.Loader()
	if err != nil {
		t.Fatal(err)
	}
	interpreter, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer interpreter.Close()
	serializer, err := interpreter.Loader()
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	for name, parse := range map[string]func() (*wasmedge.ASTModule, error){
		"file": func() (*wasmedge.ASTModule, error) { return aotLoader.ParseFile(outPath) },
		"bytes": func() (*wasmedge.ASTModule, error) {
			input := slices.Clone(artifact)
			ast, err := aotLoader.ParseBytes(input)
			clear(input)
			return ast, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ast, err := parse()
			if err != nil {
				t.Fatal(err)
			}
			defer ast.Close()
			for range 2 {
				wasm, err := serializer.Serialize(ast)
				if err != nil {
					t.Fatal(err)
				}
				got, err := interpreter.RunBytes(wasm, "add", wasmedge.I32(2), wasmedge.I32(3))
				if err != nil || len(got) != 1 || got[0].MustGet[int32]() != 5 {
					t.Fatalf("interpreting serialized AOT module = %v, %v", got, err)
				}
				clear(wasm)
			}
		})
	}
}

// TestNativeLibrariesLoadOnlyInRunModeAOT checks that WasmEdge 0.19.0 loads a
// native AOT library only in RunModeAOT. In other run modes, the load fails
// with ErrMalformedMagic. WasmEdge only logs the reason, so the binding adds a
// note to the error.
func TestNativeLibrariesLoadOnlyInRunModeAOT(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithCompilerOutputFormat(wasmedge.CompilerOutputNative))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	compiler, err := wasmedge.NewCompiler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer compiler.Close()
	library := filepath.Join(t.TempDir(), "math.so")
	if err := compiler.CompileBytes(wasmMathModule(), library); err != nil {
		t.Fatal(err)
	}
	check := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, wasmedge.ErrMalformedMagic) || !strings.Contains(err.Error(), "RunModeAOT") {
			t.Errorf("%s of a native library outside RunModeAOT = %v, want ErrMalformedMagic that names RunModeAOT", what, err)
		}
	}
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	_, err = vm.RunFile(library, "add", wasmedge.I32(1), wasmedge.I32(2))
	check("RunFile", err)
	check("RegisterFile", vm.RegisterFile("math", library))
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseFile(library)
	if ast != nil {
		ast.Close()
	}
	check("Loader.ParseFile", err)

	aot, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeAOT))
	if err != nil {
		t.Fatal(err)
	}
	defer aot.Close()
	aotVM, err := wasmedge.NewVM(wasmedge.WithConfig(aot))
	if err != nil {
		t.Fatal(err)
	}
	defer aotVM.Close()
	if got, err := aotVM.RunFile(library, "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil || got[0].MustGet[int32]() != 3 {
		t.Errorf("RunFile of a native library in RunModeAOT = %v, %v", got, err)
	}
	aotLoader, err := aotVM.Loader()
	if err != nil {
		t.Fatal(err)
	}
	native, err := aotLoader.ParseFile(library)
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	wasm, err := loader.Serialize(native)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := vm.RunBytes(wasm, "add", wasmedge.I32(2), wasmedge.I32(3)); err != nil || len(got) != 1 || got[0].MustGet[int32]() != 5 {
		t.Fatalf("interpreting serialized native library = %v, %v", got, err)
	}
}

func TestConcurrentVMsAndAsyncBytes(t *testing.T) {
	wasmedge.SetLogOff()

	wasm := wasmMathModule()
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(n int32) {
			defer wg.Done()
			vm, err := wasmedge.NewVM()
			if err != nil {
				t.Errorf("NewVM: %v", err)
				return
			}
			defer vm.Close()

			a, err := vm.AsyncRunBytes(wasm, "add", wasmedge.I32(n), wasmedge.I32(1000))
			if err != nil {
				t.Errorf("AsyncRunBytes: %v", err)
				return
			}
			defer a.Close()

			rets, err := a.WaitContext(context.Background())
			if err != nil || rets[0].MustGet[int32]() != n+1000 {
				t.Errorf("WaitContext(%d) = %v, %v", n, rets, err)
			}
		}(int32(i))
	}
	wg.Wait()
}

func TestPluginLookupNotFound(t *testing.T) {
	wasmedge.LoadPluginsDefaultPaths()
	_ = wasmedge.PluginNames()
	if _, err := wasmedge.FindPlugin("nonexistent_plugin_xyz"); !errors.Is(err, wasmedge.ErrNotFound) {
		t.Fatalf("FindPlugin = %v, want ErrNotFound", err)
	}
}

// TestThreadsCreateTheFirstModulesOfPluginsTogether checks threads that create
// the first module of the built-in wasi_logging plugin at the same time. In
// WasmEdge 0.19.0, this ended the process, but not every time. For this
// reason, the test runs many child processes for each case.
func TestThreadsCreateTheFirstModulesOfPluginsTogether(t *testing.T) {
	newVM := func() error {
		vm, err := wasmedge.NewVM()
		if err != nil {
			return err
		}
		return vm.Close()
	}
	createModule := func() error {
		plugin, err := wasmedge.FindPlugin("wasi_logging")
		if err != nil {
			return err
		}
		mod, err := plugin.CreateModule("wasi:logging/logging")
		if err != nil {
			return err
		}
		return mod.Close()
	}
	load := func() error { wasmedge.LoadPluginsDefaultPaths(); return nil }
	runCLI := func() error {
		if code, err := wasmedge.RunToolCLI([]string{"wasmedge", "--version"}); code != 0 || err != nil {
			return fmt.Errorf("RunToolCLI = %d, %w", code, err)
		}
		return nil
	}
	cases := map[string]struct{ load, create func() error }{
		"NewVM":                    {load, newVM},
		"NewVM after a CLI driver": {runCLI, newVM},
		"CreateModule":             {load, createModule},
	}
	if name := os.Getenv("WASMEDGE_GO_FIRST_PLUGIN_MODULES_CHILD"); name != "" {
		if err := cases[name].load(); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 8 {
			wg.Go(func() {
				<-start
				if err := cases[name].create(); err != nil {
					t.Error(err)
				}
			})
		}
		close(start)
		wg.Wait()
		return
	}
	for name := range cases {
		t.Run(name, func(t *testing.T) {
			const children = 30
			var wg sync.WaitGroup
			slots := make(chan struct{}, 4)
			for range children {
				wg.Go(func() {
					slots <- struct{}{}
					defer func() { <-slots }()
					cmd := exec.Command(os.Args[0], "-test.run=^TestThreadsCreateTheFirstModulesOfPluginsTogether$", "-test.count=1")
					// A process with the race detector sleeps before it exits.
					cmd.Env = append(os.Environ(), "WASMEDGE_GO_FIRST_PLUGIN_MODULES_CHILD="+name,
						"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Errorf("child process: %v\n%s", err, out[:min(len(out), 400)])
					}
				})
			}
			wg.Wait()
		})
	}
}

func TestAsyncCloseAllowsCancellation(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	a, err := vm.AsyncRunBytes(wasmMathModule(), "spin", wasmedge.I64(1_000_000_000_000))
	if err != nil {
		t.Fatal(err)
	}
	// A failure below must not wait for the spin.
	defer a.Close()
	defer a.Cancel()
	queuedCtx, cancelQueued := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancelQueued()
	if _, err := vm.ExecuteContext(queuedCtx, "add", wasmedge.I32(2), wasmedge.I32(3)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued ExecuteContext: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := a.WaitContext(ctx)
		result <- err
	}()
	closed := make(chan error, 1)
	go func() { closed <- a.Close() }()
	if err := <-result; !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, wasmedge.ErrInterrupted) {
		t.Fatalf("WaitContext: %v", err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if _, err := vm.Execute("add", wasmedge.I32(2), wasmedge.I32(3)); err != nil {
		t.Fatalf("execution after cancellation: %v", err)
	}
}

func TestWaitContextOnCompletedAsyncKeepsExecutorUsable(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	a, err := vm.AsyncRunBytes(wasmMathModule(), "add", wasmedge.I32(2), wasmedge.I32(3))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.Wait(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.WaitContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitContext: %v", err)
	}
	if _, err := vm.Execute("add", wasmedge.I32(7), wasmedge.I32(8)); err != nil {
		t.Fatalf("execution after waiting on a completed async: %v", err)
	}
}

func TestOverlappingCallsPreserveWrappedHostErrors(t *testing.T) {
	wasmedge.SetLogOff()
	native := wasmedge.NewUserError(7, nil)
	cause := errors.New("other host error")
	wrapped := fmt.Errorf("host operation: %w", errors.Join(native, cause))
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, wrapped
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn.Close()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	if _, err := exec.Invoke(fn); !errors.Is(err, wrapped) || !errors.Is(err, cause) {
		t.Fatalf("Invoke error = %v", err)
	}
	a, err := exec.AsyncInvoke(fn)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.Wait(); err != nil {
		t.Fatal(err)
	}
	// Hold a synchronous error in the post-host hook. Meanwhile, other calls
	// on the same executor raise and consume more errors than the old ring
	// held.
	entered, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	if err := exec.SetPostHostHook(func() {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-resume
		}
	}); err != nil {
		t.Fatal(err)
	}
	held := make(chan error, 1)
	intervening := errors.New("intervening host error")
	other, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, intervening
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	go func() {
		_, err := exec.Invoke(fn)
		held <- err
	}()
	<-entered
	for range 4097 {
		if _, err := exec.Invoke(other); !errors.Is(err, intervening) {
			close(resume)
			t.Fatalf("intervening host invocation: %v", err)
		}
	}
	close(resume)
	var result *wasmedge.Error
	if err := <-held; !errors.Is(err, cause) || !errors.As(err, &result) || result.Code() != 7 {
		t.Fatalf("held synchronous invocation = %v", err)
	}
	for range 2 {
		_, err := a.Result()
		var result *wasmedge.Error
		if !errors.Is(err, wrapped) || !errors.Is(err, cause) || !errors.As(err, &result) || result.Code() != 7 {
			t.Fatalf("Result error = %v", err)
		}
	}
}

func TestVMHookDoesNotPreventOwnerCollection(t *testing.T) {
	create := func() weak.Pointer[wasmedge.VM] {
		vm, err := wasmedge.NewVM()
		if err != nil {
			t.Fatal(err)
		}
		exec, err := vm.Executor()
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.SetPreHostHook(func() { runtime.KeepAlive(vm) }); err != nil {
			t.Fatal(err)
		}
		return weak.Make(vm)
	}
	owner := create()
	runtime.GC()
	if owner.Value() != nil {
		t.Fatal("executor hook kept its unreachable VM alive")
	}
}

func TestRegisteredModuleViewsCloseTogether(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterBytes("", wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	mod, err := vm.RegisteredModule("")
	if err != nil {
		t.Fatal(err)
	}
	fn, err := mod.FindFunction("add")
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.DeleteRegisteredModule(""); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RegisteredModule(""); !errors.Is(err, wasmedge.ErrNotFound) {
		t.Fatalf("empty name after deletion: %v", err)
	}
	if _, err := mod.Name(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("module view: %v", err)
	}
	if _, err := fn.Type(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("function view: %v", err)
	}
}

func TestSharedStoreWASIModuleIsTheImportedOne(t *testing.T) {
	cfg, err := wasmedge.NewConfig(wasmedge.WithHostRegistration(wasmedge.HostRegistrationWASI))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	first, err := wasmedge.NewVM(wasmedge.WithConfig(cfg), wasmedge.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := wasmedge.NewVM(wasmedge.WithConfig(cfg), wasmedge.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	wasi, err := second.WASIModule()
	if err != nil {
		t.Fatal(err)
	}
	// The second VM's guests import the WASI module that the first VM
	// registered in the shared store.
	if _, err := second.RunBytes(wasmWASIModule(), "exit_with", wasmedge.I32(7)); err != nil {
		t.Fatal(err)
	}
	if code, err := wasi.WASIExitCode(); err != nil || code != 7 {
		t.Fatalf("WASIExitCode of the second VM's WASI module = %d, %v", code, err)
	}
}

// TestUnregisteredWASIModuleOfAVMInASharedStore checks a VM whose WASI module
// the shared store does not hold. Another VM registered its own WASI module
// under the name first. The VM keeps the view of its module apart from the
// registrations under that name. The WASI module of the VM stays when the VM
// registers another module under the name. The views of the WASI module close
// when one of these operations deletes the module:
//   - Cleanup
//   - Close
//   - DeleteRegisteredModule of the name
func TestUnregisteredWASIModuleOfAVMInASharedStore(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithHostRegistration(wasmedge.HostRegistrationWASI))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	const name = "wasi_snapshot_preview1"
	// setup makes two VMs on a store and closes the first VM, whose WASI
	// module the store held. It returns the second VM and the view of its
	// WASI module.
	setup := func(t *testing.T) (*wasmedge.VM, *wasmedge.Module) {
		t.Helper()
		store, err := wasmedge.NewStore()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		first, err := wasmedge.NewVM(wasmedge.WithConfig(cfg), wasmedge.WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		second, err := wasmedge.NewVM(wasmedge.WithConfig(cfg), wasmedge.WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { second.Close() })
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		wasi, err := second.WASIModule()
		if err != nil {
			t.Fatal(err)
		}
		return second, wasi
	}
	for how, register := range map[string]func(*wasmedge.VM) error{
		"RegisterModule": func(vm *wasmedge.VM) error {
			mod, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{})
			if err != nil {
				return err
			}
			t.Cleanup(func() { mod.Close() })
			return vm.RegisterModule(mod)
		},
		"RegisterBytes": func(vm *wasmedge.VM) error {
			return vm.RegisterBytes(name, wasmMathModule())
		},
	} {
		t.Run(how+" under its name", func(t *testing.T) {
			vm, wasi := setup(t)
			if err := register(vm); err != nil {
				t.Fatal(err)
			}
			if got, err := wasi.Name(); err != nil || got != name {
				t.Errorf("Name of the VM's WASI module = %q, %v", got, err)
			}
			if _, err := vm.ImportModule(wasmedge.HostRegistrationWASI); err != nil {
				t.Errorf("ImportModule(HostRegistrationWASI) = %v", err)
			}
		})
	}
	for how, op := range map[string]func(*wasmedge.VM) error{
		"Cleanup":                (*wasmedge.VM).Cleanup,
		"Close":                  (*wasmedge.VM).Close,
		"DeleteRegisteredModule": func(vm *wasmedge.VM) error { return vm.DeleteRegisteredModule(name) },
	} {
		t.Run(how, func(t *testing.T) {
			vm, wasi := setup(t)
			if err := op(vm); err != nil {
				t.Fatal(err)
			}
			if _, err := wasi.Name(); !errors.Is(err, wasmedge.ErrClosed) {
				t.Errorf("Name of the VM's WASI module after %s = %v, want ErrClosed", how, err)
			}
		})
	}
}

// TestOnlyHostModulesTakeAdditions checks that only the host modules that the
// program creates take additions. While the start function of a guest module
// runs, native code did not finalize the module yet. If a view of that module
// from CallFrame.Module takes additions, the callback can change the exports
// of the module.
func TestOnlyHostModulesTakeAdditions(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	limits, err := wasmedge.NewLimitsWithMax(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	var errs map[string]error
	start, err := wasmedge.NewFunction(ft, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		mod, err := frame.Module()
		if err != nil {
			return nil, err
		}
		errs = map[string]error{}
		mt, _ := wasmedge.NewMemoryType(limits)
		mem, _ := wasmedge.NewMemory(mt)
		if errs["AddMemory"] = mod.AddMemory("memory", mem); errs["AddMemory"] != nil {
			mem.Close()
		}
		gt, _ := wasmedge.NewGlobalType(wasmedge.ValTypeI32(), wasmedge.MutabilityVar)
		global, _ := wasmedge.NewGlobal(gt, wasmedge.I32(5))
		if errs["AddGlobal"] = mod.AddGlobal("g", global); errs["AddGlobal"] != nil {
			global.Close()
		}
		tt, _ := wasmedge.NewTableType(wasmedge.ValTypeFuncRef(), limits)
		table, _ := wasmedge.NewTable(tt)
		if errs["AddTable"] = mod.AddTable("t", table); errs["AddTable"] != nil {
			table.Close()
		}
		fn, _ := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) { return nil, nil }, 0)
		if errs["AddFunction"] = mod.AddFunction("f", fn); errs["AddFunction"] != nil {
			fn.Close()
		}
		mt.Close()
		gt.Close()
		tt.Close()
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
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterBytes("guest", wasmStartModule()); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"AddFunction", "AddGlobal", "AddMemory", "AddTable"} {
		if err, ok := errs[op]; !ok || !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			t.Errorf("%s on the guest module in its start function = %v, want ErrWrongVMWorkflow", op, err)
		}
	}
	guest, err := vm.RegisteredModule("guest")
	if err != nil {
		t.Fatal(err)
	}
	if names, err := guest.MemoryNames(); err != nil || len(names) != 0 {
		t.Errorf("memories of the guest module = %v, %v; want none", names, err)
	}
}

func TestWASIPreopensCannotBeReplaced(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	mod, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{Preopens: []string{"/sandbox:" + first}})
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	sandbox, err := mod.WASINativeHandler(3)
	if err != nil {
		t.Fatal(err)
	}
	// WasmEdge keeps the descriptors that exist, so it ignores a new
	// directory. The old directory stays open to the guest.
	if err := mod.InitWASI(wasmedge.WASIConfig{Preopens: []string{"/sandbox:" + second}}); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("InitWASI replacing a preopen: %v", err)
	}
	if err := mod.InitWASI(wasmedge.WASIConfig{Args: []string{"next"}}); err != nil {
		t.Fatalf("InitWASI keeping the preopens: %v", err)
	}
	if got, err := mod.WASINativeHandler(3); err != nil || got != sandbox {
		t.Fatalf("preopen after reinitialization = %d, %v; want %d", got, err, sandbox)
	}

	fresh, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if err := fresh.InitWASI(wasmedge.WASIConfig{Preopens: []string{"/sandbox:" + second}}); err != nil {
		t.Fatalf("InitWASI adding the first preopen: %v", err)
	}
	if _, err := fresh.WASINativeHandler(3); err != nil {
		t.Fatalf("added preopen: %v", err)
	}
}

// TestWASIPreopensCannotBeReplacedAfterGuestDescriptorChanges checks that
// InitWASI refuses new preopens after a guest changes the descriptors. A
// guest can close or renumber the descriptors of preopened directories, so
// the descriptors do not show whether a module has preopens. InitWASI must
// not add new preopens while the old directories stay open.
func TestWASIPreopensCannotBeReplacedAfterGuestDescriptorChanges(t *testing.T) {
	for _, op := range []string{"close", "renumber"} {
		t.Run(op, func(t *testing.T) {
			mod, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{Preopens: []string{"/a:" + t.TempDir(), "/b:" + t.TempDir()}})
			if err != nil {
				t.Fatal(err)
			}
			defer mod.Close()
			vm, err := wasmedge.NewVM()
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			if err := vm.RegisterModule(mod); err != nil {
				t.Fatal(err)
			}
			args := []wasmedge.Value{wasmedge.I32(3)}
			if op == "renumber" {
				args = append(args, wasmedge.I32(4))
			}
			if got, err := vm.RunBytes(wasmWASIFdModule(), op, args...); err != nil || got[0].MustGet[int32]() != 0 {
				t.Fatalf("%s(3) = %v, %v", op, got, err)
			}
			if _, err := mod.WASINativeHandler(3); err == nil {
				t.Fatalf("descriptor 3 is still open after %s", op)
			}
			if err := mod.InitWASI(wasmedge.WASIConfig{Preopens: []string{"/x:" + t.TempDir()}}); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
				t.Fatalf("InitWASI with new preopens after the guest's %s = %v, want ErrWrongVMWorkflow", op, err)
			}
		})
	}
}

// TestWASIReportsUnopenedPreopens checks that the binding reports a preopened
// directory that WasmEdge cannot open. WasmEdge skips such a directory and
// only logs a message, so the guest does not get the directory. A module that
// received no directory can still get its preopens.
func TestWASIReportsUnopenedPreopens(t *testing.T) {
	wasmedge.SetLogOff()
	missing := "/sandbox:" + filepath.Join(t.TempDir(), "missing")
	for _, preopens := range [][]string{{missing}, {"/a:" + t.TempDir(), missing}} {
		if mod, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{Preopens: preopens}); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			mod.Close()
			t.Fatalf("NewWASIModule with preopens %q = %v, want ErrInvalidArgument", preopens, err)
		}
	}

	cfg, err := wasmedge.NewConfig(wasmedge.WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	standalone, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer standalone.Close()
	own, err := vm.WASIModule()
	if err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]*wasmedge.Module{"standalone": standalone, "VM": own} {
		if err := mod.InitWASI(wasmedge.WASIConfig{Preopens: []string{missing}}); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			t.Fatalf("InitWASI of the %s module with a missing preopen = %v, want ErrInvalidArgument", name, err)
		}
		if err := mod.InitWASI(wasmedge.WASIConfig{Preopens: []string{"/sandbox:" + t.TempDir()}}); err != nil {
			t.Fatalf("InitWASI of the %s module with a preopen that exists: %v", name, err)
		}
		if _, err := mod.WASINativeHandler(3); err != nil {
			t.Fatalf("preopen of the %s module: %v", name, err)
		}
	}

	partial, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()
	if err := partial.InitWASI(wasmedge.WASIConfig{Preopens: []string{"/a:" + t.TempDir(), missing}}); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("InitWASI with one missing preopen of two = %v, want ErrInvalidArgument", err)
	}
	if err := partial.InitWASI(wasmedge.WASIConfig{Preopens: []string{"/b:" + t.TempDir()}}); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("InitWASI after one preopen of two opened = %v, want ErrWrongVMWorkflow", err)
	}
}

func TestWASIReportsUnappliedDescriptors(t *testing.T) {
	bad := int32(-1)
	if _, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{StdoutFd: &bad}); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("NewWASIModule with invalid stdout: %v", err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("os.Pipe returns Windows handles, not C runtime descriptors")
	}
	mod, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	fd := int32(writer.Fd())
	if err := mod.InitWASI(wasmedge.WASIConfig{StdoutFd: &fd}); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("InitWASI replacing stdout: %v", err)
	}
	if got, err := mod.WASINativeHandler(1); err != nil || got != 1 {
		t.Fatalf("stdout after rejected update = %d, %v", got, err)
	}
}

func TestStoreViewRetainsRegisteredModule(t *testing.T) {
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
	owned, err := exec.Register(store, ast, "math")
	if err != nil {
		t.Fatal(err)
	}
	owner := weak.Make(owned)
	view, err := store.FindModule("math")
	if err != nil {
		t.Fatal(err)
	}
	owned = nil
	runtime.GC()
	if owner.Value() == nil {
		t.Fatal("registered module was collected while its view was live")
	}
	if name, err := view.Name(); name != "math" || err != nil {
		t.Fatalf("module name = %q, %v", name, err)
	}
	if err := owner.Value().Close(); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(view)
	vm, err := wasmedge.NewVM(wasmedge.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := store.Close(); !errors.Is(err, wasmedge.ErrResourceInUse) {
		t.Fatalf("closing attached store: %v", err)
	}
	if err := vm.RegisterBytes("math", wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	values, err := vm.ExecuteRegistered("math", "divmod", wasmedge.I32(17), wasmedge.I32(5))
	if err != nil || len(values) != 2 || values[0].MustGet[int32]() != 3 || values[1].MustGet[int32]() != 2 {
		t.Fatalf("ExecuteRegistered after reusing the name: %v, %v", values, err)
	}
	shared, err := store.FindModule("math")
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Name(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("shared view after closing VM: %v", err)
	}
}

func TestVMViewsInvalidateOnReplacementAndClose(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(20), wasmedge.I32(22)); err != nil {
		t.Fatal(err)
	}
	active, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	fn, err := active.FindFunction("add")
	if err != nil {
		t.Fatal(err)
	}
	ft, err := vm.FunctionType("add")
	if err != nil {
		t.Fatal(err)
	}
	exports, err := vm.ExportedFunctions()
	if err != nil || len(exports) == 0 {
		t.Fatalf("exports: %v, %v", exports, err)
	}
	a, err := vm.AsyncRunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.Result(); err != nil {
		t.Fatal(err)
	}
	if _, err := active.Name(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("old active module: %v", err)
	}
	if _, err := fn.Type(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("old function: %v", err)
	}
	for _, oldType := range []*wasmedge.FunctionType{ft, exports[0].Type} {
		if _, err := oldType.ParamCount(); !errors.Is(err, wasmedge.ErrClosed) {
			t.Fatalf("old function type: %v", err)
		}
	}
	loader, err := vm.Loader()
	if err != nil {
		t.Fatal(err)
	}
	stats, err := vm.Statistics()
	if err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor(wasmedge.WithStatistics(stats))
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	if err := vm.Close(); !errors.Is(err, wasmedge.ErrResourceInUse) {
		t.Fatalf("closing VM with attached statistics: %v", err)
	}
	if err := exec.Close(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := loader.ParseBytes(wasmMathModule()); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("loader after VM close: %v", err)
	}
	if _, err := stats.InstrCount(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("statistics after VM close: %v", err)
	}
}

func TestFuncRefRetainsFunction(t *testing.T) {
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
	owner := weak.Make(fn)
	value, err := wasmedge.FuncRefVal(fn)
	if err != nil {
		t.Fatal(err)
	}
	fn = nil
	runtime.GC()
	if owner.Value() == nil {
		t.Fatal("function was collected while its reference value was live")
	}
	borrowed, err := value.FuncRef()
	if err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	a, err := exec.AsyncInvoke(borrowed)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := a.Result(); err != nil {
		t.Fatal(err)
	}
}

func TestContextRunUsesJITPreparation(t *testing.T) {
	for _, tc := range []struct {
		mode wasmedge.RunMode
		file string
	}{
		{wasmedge.RunModeJIT, "wasm-jit.ll"},
		{wasmedge.RunModeLazyJIT, "wasm-lazy-jit.ll"},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			t.Chdir(t.TempDir())
			cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(tc.mode), wasmedge.WithCompilerDumpIR(true))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			values, err := vm.RunBytesContext(context.Background(), wasmMathModule(), "add", wasmedge.I32(20), wasmedge.I32(22))
			if err != nil || len(values) != 1 || values[0].MustGet[int32]() != 42 {
				t.Fatalf("RunBytesContext: %v, %v", values, err)
			}
			if _, err := os.Stat(tc.file); err != nil {
				t.Fatalf("native JIT did not generate %s: %v", tc.file, err)
			}
		})
	}
}

func TestCompilerInterruptibleDefault(t *testing.T) {
	cfg, err := wasmedge.NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if cfg.IsCompilerInterruptible() {
		t.Fatal("compiler interruptibility should be off by default")
	}
}

func TestCompilerProducesInterruptibleAOT(t *testing.T) {
	wasmedge.SetLogOff()
	compileCfg, err := wasmedge.NewConfig(wasmedge.WithCompilerInterruptible(true))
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
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeAOT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunFile(path, "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := vm.ExecuteContext(ctx, "spin", wasmedge.I64(1_000_000_000_000)); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, wasmedge.ErrInterrupted) {
		t.Fatalf("AOT cancellation: %v", err)
	}
}

func TestRegisterModuleAllowsLookupFromHostCallback(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	host, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	ft, err := wasmedge.NewFunctionType(
		[]wasmedge.ValType{wasmedge.ValTypeI32(), wasmedge.ValTypeI32()}, []wasmedge.ValType{wasmedge.ValTypeI32()},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	entered := make(chan struct{})
	lookup := make(chan struct{})
	fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		close(entered)
		<-lookup
		if _, err := vm.RegisteredModule("env"); err != nil {
			return nil, err
		}
		return []wasmedge.Value{wasmedge.I32(42)}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.AddFunction("host_op", fn); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(host); err != nil {
		t.Fatal(err)
	}
	other, err := wasmedge.NewModule("other")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	executed := make(chan error, 1)
	go func() {
		_, err := vm.RunBytes(wasmHostBridgeModule(), "call_host", wasmedge.I32(0), wasmedge.I32(0))
		executed <- err
	}()
	select {
	case <-entered:
	case err := <-executed:
		t.Fatalf("guest did not enter host callback: %v", err)
	}
	registered := make(chan error, 1)
	go func() { registered <- vm.RegisterModuleWithAlias("other_alias", other) }()
	// Give the registration time to wait for the native VM lock.
	time.Sleep(20 * time.Millisecond)
	close(lookup)
	if err := <-executed; err != nil {
		t.Fatal(err)
	}
	if err := <-registered; err != nil {
		t.Fatal(err)
	}
}

func TestVMCloseLetsHostCallbackFinish(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	resume := sync.OnceFunc(func() { close(proceed) })
	defer resume()

	host := newStartHost(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		close(entered)
		<-proceed
		if err := vm.Close(); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			return nil, fmt.Errorf("reentrant Close while another Close is waiting: %v", err)
		}
		if _, err := vm.RegisteredModule("env"); !errors.Is(err, wasmedge.ErrClosed) {
			return nil, fmt.Errorf("module lookup on a closing VM returned %v", err)
		}
		return nil, nil
	})
	if err := vm.RegisterModule(host); err != nil {
		t.Fatal(err)
	}
	executed := make(chan error, 1)
	go func() { executed <- vm.RegisterBytes("guest", wasmStartModule()) }()
	select {
	case <-entered:
	case err := <-executed:
		t.Fatalf("failed to enter start function: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- vm.Close() }()
	deadline := time.Now().Add(time.Second)
	for {
		view, err := vm.Executor()
		if errors.Is(err, wasmedge.ErrClosed) {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("VM did not enter closing state: %v", err)
		}
		if err := view.Close(); err != nil {
			t.Fatal(err)
		}
		runtime.Gosched()
	}
	resume()
	if err := <-executed; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}

func newStartHost(t *testing.T, start wasmedge.HostFunc) *wasmedge.Module {
	t.Helper()
	host, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, start, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn.Close()
	if err := host.AddFunction("start", fn); err != nil {
		t.Fatal(err)
	}
	return host
}

func TestContextRunPreservesModuleAndStartError(t *testing.T) {
	for _, mode := range []wasmedge.RunMode{wasmedge.RunModeInterpreter, wasmedge.RunModeJIT, wasmedge.RunModeLazyJIT} {
		t.Run(mode.String(), func(t *testing.T) {
			cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(mode))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			startErr := errors.New("start failed")
			host := newStartHost(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				return nil, startErr
			})
			if err := vm.RegisterModule(host); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, err := vm.RunBytesContext(ctx, wasmMathModule(), "add", wasmedge.I32(20), wasmedge.I32(22)); err != nil {
				t.Fatal(err)
			}
			ft, err := vm.FunctionType("add")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := vm.RunFileContext(ctx, filepath.Join(t.TempDir(), "missing.wasm"), "run"); err == nil {
				t.Fatal("RunFileContext succeeded for a missing file")
			}
			if _, err := ft.Results(); err != nil {
				t.Fatalf("original signature after load failure: %v", err)
			}
			if _, err := vm.RunBytesContext(ctx, wasmStartModule(), "run"); !errors.Is(err, startErr) {
				t.Fatalf("RunBytesContext error = %v, want %v", err, startErr)
			}
			if _, err := ft.Results(); err != nil {
				t.Fatalf("original signature after start failure: %v", err)
			}
		})
	}
}

func TestRegisteredAliasesOutliveBorrowedWrapper(t *testing.T) {
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterBytes("math", wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	view, err := store.FindModule("math")
	if err != nil {
		t.Fatal(err)
	}
	exec, err := vm.Executor()
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.RegisterImportWithAlias(store, view, "store-alias"); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModuleWithAlias("vm-alias", view); err != nil {
		t.Fatal(err)
	}
	if err := view.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"store-alias", "vm-alias"} {
		found, err := store.FindModule(name)
		if err != nil {
			t.Fatalf("find %s: %v", name, err)
		}
		found.Close()
		values, err := vm.ExecuteRegistered(name, "add", wasmedge.I32(20), wasmedge.I32(22))
		if err != nil || len(values) != 1 || values[0].MustGet[int32]() != 42 {
			t.Fatalf("execute %s: %v, %v", name, values, err)
		}
	}
}

func TestExecutorRegisterPermitsOtherRegistrationsFromStart(t *testing.T) {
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
	other, err := wasmedge.NewModule("other")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	host := newStartHost(t, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		exec, err := frame.Executor()
		if err != nil {
			return nil, err
		}
		return nil, exec.RegisterImport(store, other)
	})
	if err := exec.RegisterImport(store, host); err != nil {
		t.Fatal(err)
	}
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
	mod, err := exec.Register(store, ast, "guest")
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	if _, err := store.FindModule("other"); err != nil {
		t.Fatalf("nested module lookup: %v", err)
	}
}

func TestGuestFuncRefTracksActiveInstance(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	values, err := vm.RunBytesContext(context.Background(), wasmFuncRefModule(), "get_ref")
	if err != nil || len(values) != 1 {
		t.Fatalf("get_ref: %v, %v", values, err)
	}
	fn, err := values[0].FuncRef()
	if err != nil {
		t.Fatal(err)
	}
	exec, err := vm.Executor()
	if err != nil {
		t.Fatal(err)
	}
	answer, err := exec.Invoke(fn)
	if err != nil || len(answer) != 1 || answer[0].MustGet[int32]() != 42 {
		t.Fatalf("invoke reference: %v, %v", answer, err)
	}
	if values, err := vm.Execute("echo_ref", wasmedge.NullFuncRef()); err != nil || len(values) != 1 || !values[0].IsNullRef() {
		t.Fatalf("null guest reference: %v, %v", values, err)
	}
	active, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	echo, err := active.FindFunction("echo_ref")
	if err != nil {
		t.Fatal(err)
	}
	// A reference from the active module can return to it, though its
	// non-null type differs from the funcref parameter.
	for name, call := range map[string]func() ([]wasmedge.Value, error){
		"Execute": func() ([]wasmedge.Value, error) { return vm.Execute("echo_ref", values[0]) },
		"ExecuteContext": func() ([]wasmedge.Value, error) {
			return vm.ExecuteContext(context.Background(), "echo_ref", values[0])
		},
		"Invoke": func() ([]wasmedge.Value, error) { return exec.Invoke(echo, values[0]) },
	} {
		echoed, err := call()
		if err != nil || len(echoed) != 1 {
			t.Fatalf("%s with a reference from the module: %v, %v", name, echoed, err)
		}
		ref, err := echoed[0].FuncRef()
		if err != nil {
			t.Fatal(err)
		}
		if answer, err := exec.Invoke(ref); err != nil || len(answer) != 1 || answer[0].MustGet[int32]() != 42 {
			t.Fatalf("%s echoed a reference that answers %v, %v", name, answer, err)
		}
	}
	goType, err := wasmedge.NewFunctionType(nil, []wasmedge.ValType{wasmedge.ValTypeI32()})
	if err != nil {
		t.Fatal(err)
	}
	defer goType.Close()
	goFn, err := wasmedge.NewFunction(goType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{wasmedge.I32(1)}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer goFn.Close()
	goRef, err := wasmedge.FuncRefVal(goFn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vm.Execute("echo_ref", goRef); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("Go function reference: %v", err)
	}
	syncValues, err := vm.Execute("get_ref")
	if err != nil || len(syncValues) != 1 {
		t.Fatalf("synchronous get_ref: %v, %v", syncValues, err)
	}
	if _, err := vm.RunBytes(wasmFuncRefModule(), "answer"); err != nil {
		t.Fatal(err)
	}
	if _, err := fn.Type(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("function from the previous instance: %v", err)
	}
	if _, err := syncValues[0].FuncRef(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("value from the previous instance: %v", err)
	}
	if _, err := vm.Execute("echo_ref", syncValues[0]); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("reference from the previous instance: %v", err)
	}
	values, err = vm.Execute("get_ref")
	if err != nil || len(values) != 1 {
		t.Fatalf("get_ref after replacement: %v, %v", values, err)
	}
	fn, err = values[0].FuncRef()
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := fn.Type(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("function from a closed VM: %v", err)
	}
}

func TestHostFuncReferenceResultsAndWASIOwnership(t *testing.T) {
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
	mod, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	if err := mod.AddFunction("source", source); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("transferring callback ownership to WASI: %v", err)
	}
	ref, err := wasmedge.FuncRefVal(source)
	if err != nil {
		t.Fatalf("function owner must survive rejected transfer: %v", err)
	}
	refType := []wasmedge.ValType{wasmedge.ValTypeFuncRef()}
	resultType, err := wasmedge.NewFunctionType(refType, refType)
	if err != nil {
		t.Fatal(err)
	}
	defer resultType.Close()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	for _, tc := range []struct {
		name string
		fn   wasmedge.HostFunc
		arg  wasmedge.Value
		want error
	}{
		{"external", func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			return []wasmedge.Value{ref}, nil
		}, wasmedge.NullFuncRef(), wasmedge.ErrInvalidArgument},
		{"echo", func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
			return args, nil
		}, ref, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callback, err := wasmedge.NewFunction(resultType, tc.fn, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer callback.Close()
			values, err := exec.Invoke(callback, tc.arg)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Invoke: %v, %v, want %v", values, err, tc.want)
			}
			if tc.want == nil {
				fn, err := values[0].FuncRef()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := exec.Invoke(fn); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestHostResultsAndGlobalsRejectMismatchedTypes(t *testing.T) {
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	// Native code copies only the payload, so the binding must check the
	// types. If not, these bits read as a null funcref, and a non-reference
	// i32 becomes an externref.
	forged := wasmedge.V128Val(wasmedge.NewV128(0, 0x70630000))
	for _, tc := range []struct {
		name   string
		result wasmedge.ValType
		value  wasmedge.Value
		want   error
	}{
		{"v128 as funcref", wasmedge.ValTypeFuncRef(), forged, wasmedge.ErrTypeMismatch},
		{"i32 as externref", wasmedge.ValTypeExternRef(), wasmedge.I32(1), wasmedge.ErrTypeMismatch},
		{"externref as funcref", wasmedge.ValTypeFuncRef(), wasmedge.NullExternRef(), wasmedge.ErrTypeMismatch},
		{"i64 as i32", wasmedge.ValTypeI32(), wasmedge.I64(1<<32 | 7), wasmedge.ErrTypeMismatch},
		{"null funcref", wasmedge.ValTypeFuncRef(), wasmedge.NullFuncRef(), nil},
		{"i32", wasmedge.ValTypeI32(), wasmedge.I32(7), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ft, err := wasmedge.NewFunctionType(nil, []wasmedge.ValType{tc.result})
			if err != nil {
				t.Fatal(err)
			}
			defer ft.Close()
			fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				return []wasmedge.Value{tc.value}, nil
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer fn.Close()
			if values, err := exec.Invoke(fn); !errors.Is(err, tc.want) {
				t.Fatalf("Invoke = %v, %v; want %v", values, err, tc.want)
			}
		})
	}

	externType, err := wasmedge.NewGlobalType(wasmedge.ValTypeExternRef(), wasmedge.MutabilityVar)
	if err != nil {
		t.Fatal(err)
	}
	defer externType.Close()
	if _, err := wasmedge.NewGlobal(externType, wasmedge.I32(1)); !errors.Is(err, wasmedge.ErrTypeMismatch) {
		t.Fatalf("NewGlobal(externref, i32): %v", err)
	}
	global, err := wasmedge.NewGlobal(externType, wasmedge.NullExternRef())
	if err != nil {
		t.Fatal(err)
	}
	defer global.Close()
	for _, v := range []wasmedge.Value{forged, wasmedge.I32(1), wasmedge.NullFuncRef()} {
		if err := global.Set(v); !errors.Is(err, wasmedge.ErrTypeMismatch) {
			t.Fatalf("Set(%s) on externref global: %v", v, err)
		}
	}
	funcType, err := wasmedge.NewGlobalType(wasmedge.ValTypeFuncRef(), wasmedge.MutabilityVar)
	if err != nil {
		t.Fatal(err)
	}
	defer funcType.Close()
	if _, err := wasmedge.NewGlobal(funcType, forged); !errors.Is(err, wasmedge.ErrTypeMismatch) {
		t.Fatalf("NewGlobal(funcref, v128): %v", err)
	}
	i64Type, err := wasmedge.NewGlobalType(wasmedge.ValTypeI64(), wasmedge.MutabilityVar)
	if err != nil {
		t.Fatal(err)
	}
	defer i64Type.Close()
	if _, err := wasmedge.NewGlobal(i64Type, wasmedge.I32(1)); !errors.Is(err, wasmedge.ErrTypeMismatch) {
		t.Fatalf("NewGlobal(i64, i32): %v", err)
	}
}

func TestHostResultCountMustMatchItsType(t *testing.T) {
	wasmedge.SetLogOff()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	for _, tc := range []struct {
		name    string
		results []wasmedge.ValType
		values  []wasmedge.Value
	}{
		{"extra value without results", nil, []wasmedge.Value{wasmedge.I32(1)}},
		{"missing value", []wasmedge.ValType{wasmedge.ValTypeI32()}, nil},
		{"extra value", []wasmedge.ValType{wasmedge.ValTypeI32()}, []wasmedge.Value{wasmedge.I32(1), wasmedge.I32(2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ft, err := wasmedge.NewFunctionType(nil, tc.results)
			if err != nil {
				t.Fatal(err)
			}
			defer ft.Close()
			fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				return tc.values, nil
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer fn.Close()
			if values, err := exec.Invoke(fn); !errors.Is(err, wasmedge.ErrFuncSigMismatch) {
				t.Fatalf("Invoke = %v, %v; want ErrFuncSigMismatch", values, err)
			}
		})
	}
	// A guest that calls a host function without results gets the same
	// error.
	vm := newHostLoopVM(t, nil, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{wasmedge.I32(1)}, nil
	})
	if _, err := vm.RunBytes(wasmHostCallModule(), "run"); !errors.Is(err, wasmedge.ErrFuncSigMismatch) {
		t.Fatalf("guest call of a host function returning an extra value: %v", err)
	}
}

type panickingError struct{}

func (panickingError) Error() string { return "panicking error" }
func (panickingError) Is(error) bool { panic("error classification panic") }

func TestCallbackPanicsDoNotUnwindNativeFrames(t *testing.T) {
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	invoke := func(t *testing.T, exec *wasmedge.Executor, fn *wasmedge.Function) error {
		t.Helper()
		var err error
		escaped := func() (escaped any) {
			defer func() { escaped = recover() }()
			_, err = exec.Invoke(fn)
			return nil
		}()
		if escaped != nil {
			t.Fatalf("callback panic escaped Invoke: %v", escaped)
		}
		return err
	}
	noop, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer noop.Close()

	for _, pre := range []bool{true, false} {
		t.Run(fmt.Sprintf("pre=%v", pre), func(t *testing.T) {
			exec, err := wasmedge.NewExecutor()
			if err != nil {
				t.Fatal(err)
			}
			defer exec.Close()
			hook := func() { panic("hook panic") }
			if pre {
				err = exec.SetPreHostHook(hook)
			} else {
				err = exec.SetPostHostHook(hook)
			}
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := invoke(t, exec, noop); err != nil {
					t.Fatalf("Invoke after a hook panic: %v", err)
				}
			}
		})
	}

	t.Run("error classification", func(t *testing.T) {
		exec, err := wasmedge.NewExecutor()
		if err != nil {
			t.Fatal(err)
		}
		defer exec.Close()
		fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			return nil, panickingError{}
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer fn.Close()
		var panicErr *wasmedge.HostPanicError
		if err := invoke(t, exec, fn); !errors.As(err, &panicErr) {
			t.Fatalf("Invoke with a panicking error: %v", err)
		}
		if err := invoke(t, exec, noop); err != nil {
			t.Fatalf("Invoke after a classification panic: %v", err)
		}
	})
}

func TestConcurrentRunsUseTheirOwnModule(t *testing.T) {
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeJIT))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vm.Close() })

	t.Run("RunBytes", func(t *testing.T) {
		t.Parallel()
		for range 5 {
			values, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(20), wasmedge.I32(22))
			if err != nil || len(values) != 1 || values[0].MustGet[int32]() != 42 {
				t.Fatalf("RunBytes: %v, %v", values, err)
			}
		}
	})
	t.Run("RunBytesContext", func(t *testing.T) {
		t.Parallel()
		for range 5 {
			values, err := vm.RunBytesContext(context.Background(), wasmFuncRefModule(), "answer")
			if err != nil || len(values) != 1 || values[0].MustGet[int32]() != 42 {
				t.Fatalf("RunBytesContext: %v, %v", values, err)
			}
		}
	})
}

func TestVMRunCallbackCanInspectCallingModule(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	host := newStartHost(t, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		if err := vm.Close(); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			return nil, fmt.Errorf("reentrant VM Close: %v", err)
		}
		if _, err := vm.ActiveModule(); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			return nil, fmt.Errorf("reentrant ActiveModule: %v", err)
		}
		if _, err := vm.ExportedFunctions(); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			return nil, fmt.Errorf("reentrant ExportedFunctions: %v", err)
		}
		if _, err := frame.Module(); err != nil {
			return nil, err
		}
		names, err := vm.RegisteredModuleNames()
		if err != nil || !slices.Contains(names, "env") {
			return nil, fmt.Errorf("registered module names from host callback: %v, %v", names, err)
		}
		return nil, nil
	})
	if err := vm.RegisterModule(host); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunBytes(wasmStartModule(), "run"); err != nil {
		t.Fatal(err)
	}
}

// logFlusher waits for the log records that did not reach the callback yet.
// Records arrive in order. For this reason, when a record that flush logs
// arrives, every earlier record already arrived.
type logFlusher struct {
	next    atomic.Int64
	pending sync.Map // sentinel file name -> chan struct{}
}

// observe checks record for a sentinel name. The log callback must call
// observe for every record.
func (f *logFlusher) observe(record wasmedge.LogRecord) {
	f.pending.Range(func(name, done any) bool {
		if strings.Contains(record.Message, name.(string)) {
			f.pending.Delete(name)
			close(done.(chan struct{}))
			return false
		}
		return true
	})
}

// flush logs a sentinel record at error level. The record names a file that
// does not exist.
func (f *logFlusher) flush(t *testing.T) {
	t.Helper()
	name := fmt.Sprintf("wasmedge-go-log-flush-%d.wasm", f.next.Add(1))
	done := make(chan struct{})
	f.pending.Store(name, done)
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	if _, err := loader.ParseFile(filepath.Join(t.TempDir(), name)); err == nil {
		t.Fatal("parsing a missing file succeeded")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("earlier log records were not delivered")
	}
}

func TestRegisteredLazyJITEntryPoints(t *testing.T) {
	run := map[string]func(*wasmedge.VM) ([]wasmedge.Value, error){
		"sync": func(vm *wasmedge.VM) ([]wasmedge.Value, error) {
			return vm.ExecuteRegistered("math", "add", wasmedge.I32(20), wasmedge.I32(22))
		},
		"async": func(vm *wasmedge.VM) ([]wasmedge.Value, error) {
			a, err := vm.AsyncExecuteRegistered("math", "add", wasmedge.I32(20), wasmedge.I32(22))
			if err != nil {
				return nil, err
			}
			defer a.Close()
			return a.Result()
		},
		"context": func(vm *wasmedge.VM) ([]wasmedge.Value, error) {
			return vm.ExecuteRegisteredContext(context.Background(), "math", "add", wasmedge.I32(20), wasmedge.I32(22))
		},
	}
	for name, invoke := range run {
		t.Run(name, func(t *testing.T) {
			var batches atomic.Int64
			var logs logFlusher
			wasmedge.SetLogCallback(func(record wasmedge.LogRecord) {
				if strings.Contains(record.Message, "lazy compiling batch") {
					batches.Add(1)
				}
				logs.observe(record)
			})
			wasmedge.SetLogDebugLevel()
			defer wasmedge.SetLogOff()
			defer wasmedge.SetLogCallback(nil)
			cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeLazyJIT))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			if err := vm.RegisterBytes("math", wasmMathModule()); err != nil {
				t.Fatal(err)
			}
			logs.flush(t)
			if n := batches.Load(); n != 0 {
				t.Fatalf("registered export already compiled: %d batches", n)
			}
			values, err := invoke(vm)
			if err != nil || len(values) != 1 || values[0].MustGet[int32]() != 42 {
				t.Fatalf("registered entry: %v, %v", values, err)
			}
			logs.flush(t)
			if n := batches.Load(); n != 1 {
				t.Fatalf("entry compiled %d Lazy JIT batches, want 1", n)
			}
		})
	}
}

type panickingAsError struct{}

func (panickingAsError) Error() string { return "panicking As" }

func (panickingAsError) As(any) bool { panic("As failed") }

// newHostOpVM returns a VM whose active module is wasmHostBridgeModule, with
// op as its env.host_op import.
func newHostOpVM(t *testing.T, op wasmedge.HostFunc) *wasmedge.VM {
	t.Helper()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vm.Close() })
	host, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	ft, err := wasmedge.NewFunctionType(
		[]wasmedge.ValType{wasmedge.ValTypeI32(), wasmedge.ValTypeI32()}, []wasmedge.ValType{wasmedge.ValTypeI32()},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, op, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.AddFunction("host_op", fn); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(host); err != nil {
		t.Fatal(err)
	}
	if err := vm.LoadBytes(wasmHostBridgeModule()); err != nil {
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

// hostOpCalls returns functions that run call_host of a VM from newHostOpVM
// on the synchronous and the asynchronous paths.
func hostOpCalls(vm *wasmedge.VM) map[string]func() ([]wasmedge.Value, error) {
	return map[string]func() ([]wasmedge.Value, error){
		"Execute": func() ([]wasmedge.Value, error) {
			return vm.Execute("call_host", wasmedge.I32(1), wasmedge.I32(2))
		},
		"ExecuteContext": func() ([]wasmedge.Value, error) {
			return vm.ExecuteContext(context.Background(), "call_host", wasmedge.I32(1), wasmedge.I32(2))
		},
	}
}

func TestHostErrorWithPanickingAsMethod(t *testing.T) {
	wasmedge.SetLogOff()
	vm := newHostOpVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, panickingAsError{}
	})
	// The binding classifies the error on the callback thread, where it
	// recovers panics. The asynchronous call checks its result on a binding
	// goroutine. A panic there ends the process.
	for name, call := range hostOpCalls(vm) {
		_, err := call()
		var panicked *wasmedge.HostPanicError
		if !errors.Is(err, wasmedge.ErrHostFuncError) || !errors.As(err, &panicked) {
			t.Fatalf("%s = %v, want a host panic error", name, err)
		}
	}
}

func TestUserErrorKeepsAll24Bits(t *testing.T) {
	wasmedge.SetLogOff()
	want := wasmedge.NewUserError(0x800005, nil)
	if want.Category() != wasmedge.ErrCategoryUserLevel || want.Code() != 0x800005 {
		t.Fatalf("NewUserError(0x800005) = %v, code %#x", want.Category(), uint32(want.Code()))
	}
	if errors.Is(want, wasmedge.NewUserError(5, nil)) {
		t.Fatal("user error 0x800005 matches user error 5")
	}
	vm := newHostOpVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, wasmedge.NewUserError(0x800005, nil)
	})
	for name, call := range hostOpCalls(vm) {
		_, err := call()
		var got *wasmedge.Error
		if !errors.As(err, &got) || got.Category() != wasmedge.ErrCategoryUserLevel || got.Code() != 0x800005 || !errors.Is(err, want) {
			t.Fatalf("%s = %v, want user error 0x800005", name, err)
		}
	}
}

// TestHostFuncErrCodeIsTheCodeOfTheCall checks that a HostFunc can fail a
// call with an ErrCode, and that the caller then gets that code. Earlier
// versions of the binding used NewResult for this.
func TestHostFuncErrCodeIsTheCodeOfTheCall(t *testing.T) {
	wasmedge.SetLogOff()
	vm := newHostOpVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, wasmedge.ErrMemoryOutOfBounds
	})
	for name, call := range hostOpCalls(vm) {
		_, err := call()
		var got *wasmedge.Error
		if !errors.As(err, &got) || got.Category() != wasmedge.ErrCategoryWASM || got.Code() != wasmedge.ErrMemoryOutOfBounds || !errors.Is(err, wasmedge.ErrMemoryOutOfBounds) {
			t.Errorf("%s = %v, want ErrMemoryOutOfBounds", name, err)
		}
	}
}

// TestCancelledExclusiveWaitLetsCallsRun checks that a call with a context
// can end its wait for exclusive use of the executor. After that, the calls
// that its wait blocked can run beside a call in progress again.
func TestCancelledExclusiveWaitLetsCallsRun(t *testing.T) {
	wasmedge.SetLogOff()
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var blocking atomic.Bool
	blocking.Store(true)
	vm := newHostOpVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		if blocking.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return []wasmedge.Value{wasmedge.I32(0)}, nil
	})
	exec, err := vm.Executor()
	if err != nil {
		t.Fatal(err)
	}
	active, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	callHost, err := active.FindFunction("call_host")
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan error, 1)
	go func() {
		_, err := vm.Execute("call_host", wasmedge.I32(1), wasmedge.I32(2))
		held <- err
	}()
	<-entered
	waits := map[string]func(context.Context) error{
		"ExecuteContext": func(ctx context.Context) error {
			_, err := vm.ExecuteContext(ctx, "call_host", wasmedge.I32(1), wasmedge.I32(2))
			return err
		},
		"InvokeContext": func(ctx context.Context) error {
			_, err := exec.InvokeContext(ctx, callHost, wasmedge.I32(1), wasmedge.I32(2))
			return err
		},
	}
	for name, wait := range waits {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		err := wait(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s beside a call in progress = %v, want DeadlineExceeded", name, err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := vm.Execute("call_host", wasmedge.I32(1), wasmedge.I32(2))
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("Execute after a cancelled %s waits for the call in progress", name)
		}
	}
	unblock()
	if err := <-held; err != nil {
		t.Fatal(err)
	}
}

// TestZeroErrorFromHostFunctionFails checks that a host function that returns
// the zero Error fails. The zero Error has the success code. That code must
// not let a host function that fails return its unset results.
func TestZeroErrorFromHostFunctionFails(t *testing.T) {
	wasmedge.SetLogOff()
	vm := newHostOpVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, new(wasmedge.Error)
	})
	for name, call := range hostOpCalls(vm) {
		if got, err := call(); !errors.Is(err, wasmedge.ErrHostFuncError) {
			t.Fatalf("%s = %v, %v, want a host function error", name, got, err)
		}
	}
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	ft, err := wasmedge.NewFunctionType(nil, []wasmedge.ValType{wasmedge.ValTypeExternRef()})
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	for name, hostErr := range map[string]error{
		"zero":         &wasmedge.Error{},
		"wrapped zero": fmt.Errorf("host op: %w", new(wasmedge.Error)),
	} {
		fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			return nil, hostErr
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		// If the call succeeds, native code reads the unset externref result.
		got, err := exec.Invoke(fn)
		fn.Close()
		var we *wasmedge.Error
		if !errors.Is(err, wasmedge.ErrHostFuncError) || !errors.As(err, &we) {
			t.Fatalf("%s: Invoke = %v, %v, want a host function error", name, got, err)
		}
	}
}

// forDuration runs each function in a loop on its own goroutine for d.
func forDuration(d time.Duration, loops ...func()) {
	deadline := time.Now().Add(d)
	var wg sync.WaitGroup
	for _, loop := range loops {
		wg.Go(func() {
			for time.Now().Before(deadline) {
				loop()
			}
		})
	}
	wg.Wait()
}

func TestCompilerSerializesCompilations(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithCompilerOptLevel(wasmedge.CompilerOptO0))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	compiler, err := wasmedge.NewCompiler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer compiler.Close()
	dir := t.TempDir()
	valid, invalid := wasmAddsModule(100, 100), wasmInvalidModule()
	var stop atomic.Bool
	var wg sync.WaitGroup
	for i := range 4 {
		out := filepath.Join(dir, fmt.Sprintf("invalid-%d.wasm", i))
		wg.Go(func() {
			for !stop.Load() {
				_ = compiler.CompileBytes(invalid, out)
			}
		})
	}
	defer wg.Wait()
	defer stop.Store(true)
	// The native compiler loads and validates with its own per-call state.
	for i := range 3 {
		if err := compiler.CompileBytes(valid, filepath.Join(dir, "valid.wasm")); err != nil {
			t.Fatalf("compilation %d of a valid module: %v", i, err)
		}
	}
}

// TestCompilationsReportAnOutputThatTheyCannotWrite checks that a compilation
// returns an error if it does not write its output. For CompilerOutputNative,
// WasmEdge writes only a log message when the linker fails. An older library at
// the path then looks like the new one. On macOS, the linker ends the process
// if the path is a directory.
func TestCompilationsReportAnOutputThatTheyCannotWrite(t *testing.T) {
	wasmedge.SetLogOff()
	module := wasmMathModule()
	in := filepath.Join(t.TempDir(), "in.wasm")
	if err := os.WriteFile(in, module, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, format := range []wasmedge.CompilerOutputFormat{wasmedge.CompilerOutputNative, wasmedge.CompilerOutputWasm} {
		cfg, err := wasmedge.NewConfig(wasmedge.WithCompilerOutputFormat(format), wasmedge.WithCompilerOptLevel(wasmedge.CompilerOptO0))
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		compiler, err := wasmedge.NewCompiler(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer compiler.Close()
		for how, compile := range map[string]func(out string) error{
			"CompileFile":  func(out string) error { return compiler.CompileFile(in, out) },
			"CompileBytes": func(out string) error { return compiler.CompileBytes(module, out) },
		} {
			t.Run(format.String()+"/"+how, func(t *testing.T) {
				dir := t.TempDir()
				missing := filepath.Join(dir, "missing", "out.so")
				if err := compile(missing); !errors.Is(err, wasmedge.ErrIllegalPath) {
					t.Errorf("a path in a missing directory: %v, want ErrIllegalPath", err)
				}
				// The new file can have the size and content of the older one.
				out := filepath.Join(dir, "out.so")
				for range 3 {
					if err := compile(out); err != nil {
						t.Fatal(err)
					}
				}
				if runtime.GOOS != "windows" && os.Geteuid() != 0 { // Others can write anyway.
					if err := os.Chmod(dir, 0o500); err != nil {
						t.Fatal(err)
					}
					err := compile(out)
					if err := os.Chmod(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					if !errors.Is(err, wasmedge.ErrIllegalPath) {
						t.Errorf("an older file in a read-only directory: %v, want ErrIllegalPath", err)
					}
				}
				if err := compile(dir); !errors.Is(err, wasmedge.ErrIllegalPath) {
					t.Errorf("a directory: %v, want ErrIllegalPath", err)
				}
			})
		}
	}
}

func TestVMLoaderParsesDuringCleanup(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	loader, err := vm.Loader()
	if err != nil {
		t.Fatal(err)
	}
	wasm := wasmAddsModule(2000, 2)
	var parses atomic.Int64
	var failure atomic.Value
	// Native cleanup resets the loader without the lock of native parses.
	forDuration(200*time.Millisecond, func() {
		ast, err := loader.ParseBytes(wasm)
		if err != nil {
			failure.CompareAndSwap(nil, err)
			return
		}
		ast.Close()
		parses.Add(1)
	}, func() {
		if err := vm.Cleanup(); err != nil {
			failure.CompareAndSwap(nil, err)
		}
	})
	if err, _ := failure.Load().(error); err != nil || parses.Load() == 0 {
		t.Fatalf("after %d parses: %v", parses.Load(), err)
	}
}

func TestInitWASIWaitsForGuests(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	wasi, err := vm.WASIModule()
	if err != nil {
		t.Fatal(err)
	}
	if err := vm.LoadBytes(wasmWASIModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	args := func(i int) []string {
		out := make([]string, 1+i%32)
		for j := range out {
			out[j] = strings.Repeat("a", 24+j)
		}
		return out
	}
	if err := wasi.InitWASI(wasmedge.WASIConfig{Args: args(0)}); err != nil {
		t.Fatal(err)
	}
	var failure atomic.Value
	var round atomic.Int64
	reinit := func() {
		n := int(round.Add(1))
		if err := wasi.InitWASI(wasmedge.WASIConfig{Args: args(n), Envs: args(n / 2)}); err != nil {
			failure.CompareAndSwap(nil, err)
		}
	}
	call := func() {
		values, err := vm.Execute("argc")
		if err != nil {
			failure.CompareAndSwap(nil, err)
			return
		}
		if n := values[0].MustGet[int32](); n < 1 || n > 32 {
			failure.CompareAndSwap(nil, fmt.Errorf("argc = %d", n))
		}
	}
	// Native WASI initialization rewrites the environment that guests read.
	forDuration(200*time.Millisecond, reinit, reinit, call, call)
	if err, _ := failure.Load().(error); err != nil {
		t.Fatal(err)
	}
}

var spinSink atomic.Int64

// spin busy-waits for n iterations to vary how goroutines interleave.
func spin(n int) {
	x := 0
	for i := range n {
		x += i * i
	}
	spinSink.Add(int64(x))
}

// TestRegisterVMModuleDuringCleanup registers a VM's module while the VM runs
// Cleanup. The registration takes a lease on the module. VM.Cleanup waits for
// that lease while it resets the registrations of the store.
func TestRegisterVMModuleDuringCleanup(t *testing.T) {
	wasmedge.SetLogOff()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	registrations := map[string]func(*wasmedge.VM, *wasmedge.Store, *wasmedge.Module) error{
		"Executor.RegisterImport": func(_ *wasmedge.VM, store *wasmedge.Store, mod *wasmedge.Module) error {
			return exec.RegisterImport(store, mod)
		},
		"Executor.RegisterImportWithAlias": func(_ *wasmedge.VM, store *wasmedge.Store, mod *wasmedge.Module) error {
			return exec.RegisterImportWithAlias(store, mod, "alias")
		},
		"VM.RegisterModuleWithAlias of another VM": func(other *wasmedge.VM, _ *wasmedge.Store, mod *wasmedge.Module) error {
			return other.RegisterModuleWithAlias("alias", mod)
		},
	}
	for name, register := range registrations {
		t.Run(name, func(t *testing.T) {
			for range 100 {
				store, err := wasmedge.NewStore()
				if err != nil {
					t.Fatal(err)
				}
				vm, err := wasmedge.NewVM(wasmedge.WithStore(store))
				if err != nil {
					t.Fatal(err)
				}
				other, err := wasmedge.NewVM(wasmedge.WithStore(store))
				if err != nil {
					t.Fatal(err)
				}
				if err := vm.RegisterBytes("m", wasmMathModule()); err != nil {
					t.Fatal(err)
				}
				mod, err := vm.RegisteredModule("m")
				if err != nil {
					t.Fatal(err)
				}
				vmStore, err := vm.Store()
				if err != nil {
					t.Fatal(err)
				}
				var registered error
				finishes(t, name+" during Cleanup", func() {
					start := make(chan struct{})
					var wg sync.WaitGroup
					wg.Go(func() {
						<-start
						spin(rand.IntN(20000))
						_ = vm.Cleanup()
					})
					wg.Go(func() {
						<-start
						spin(rand.IntN(20000))
						registered = register(other, vmStore, mod)
					})
					close(start)
					wg.Wait()
				})
				// Cleanup can delete the module first. Without a Cleanup, the
				// store still has the module under its own name.
				if registered != nil && !errors.Is(registered, wasmedge.ErrClosed) && !errors.Is(registered, wasmedge.ErrModuleNameConflict) {
					t.Fatal(registered)
				}
				other.Close()
				vm.Close()
				store.Close()
			}
		})
	}
}

var faultSink int

// TestGoHandlesFaultsAfterCompiledCode checks that Go still turns a nil
// dereference into a panic after compiled code runs. The child process runs
// the check, because a failure ends the process.
func TestGoHandlesFaultsAfterCompiledCode(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_FAULT_CHILD") == "1" {
		wasmedge.SetLogOff()
		cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeJIT))
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
		if err != nil {
			t.Fatal(err)
		}
		defer vm.Close()
		if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.ExecuteContext(context.Background(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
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
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestGoHandlesFaultsAfterCompiledCode$", "-test.count=1")
	cmd.Env = append(os.Environ(), "WASMEDGE_GO_FAULT_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child process: %v\n%s", err, out)
	}
}

// TestVMOperationsFromCallbacksOfLeasingCalls checks VM operations from the
// callback of a call that holds a lease. A call holds a lease on the module of
// each function reference that it passes. From the callback, a VM operation
// that needs the end of that lease fails. It does not wait, because the lease
// ends only after the callback returns.
func TestVMOperationsFromCallbacksOfLeasingCalls(t *testing.T) {
	wasmedge.SetLogOff()
	refType, err := wasmedge.NewFunctionType([]wasmedge.ValType{wasmedge.ValTypeFuncRef()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer refType.Close()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	operations := map[string]func(*wasmedge.VM) error{
		"RunBytes": func(vm *wasmedge.VM) error {
			_, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2))
			return err
		},
		"Instantiate": func(vm *wasmedge.VM) error { return vm.Instantiate() },
		"Cleanup":     func(vm *wasmedge.VM) error { return vm.Cleanup() },
		"Close":       func(vm *wasmedge.VM) error { return vm.Close() },
		"DeleteRegisteredModule": func(vm *wasmedge.VM) error {
			return vm.DeleteRegisteredModule("m")
		},
		// Another VM unregistered the module that this one replaces.
		"RegisterBytes": func(vm *wasmedge.VM) error {
			return vm.RegisterBytes("m", wasmMathModule())
		},
	}
	for name, operation := range operations {
		t.Run(name, func(t *testing.T) {
			vm, err := wasmedge.NewVM()
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
				t.Fatal(err)
			}
			if err := vm.RegisterBytes("m", wasmMathModule()); err != nil {
				t.Fatal(err)
			}
			mod, err := vm.ActiveModule()
			if name == "DeleteRegisteredModule" || name == "RegisterBytes" {
				mod, err = vm.RegisteredModule("m")
			}
			if err != nil {
				t.Fatal(err)
			}
			if name == "RegisterBytes" {
				store, err := vm.Store()
				if err != nil {
					t.Fatal(err)
				}
				other, err := wasmedge.NewVM(wasmedge.WithStore(store))
				if err != nil {
					t.Fatal(err)
				}
				defer other.Close()
				if err := other.DeleteRegisteredModule("m"); err != nil {
					t.Fatal(err)
				}
			}
			add, err := mod.FindFunction("add")
			if err != nil {
				t.Fatal(err)
			}
			ref, err := wasmedge.FuncRefVal(add)
			if err != nil {
				t.Fatal(err)
			}
			var inCallback error
			host, err := wasmedge.NewFunction(refType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				inCallback = operation(vm)
				return nil, nil
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer host.Close()
			finishes(t, name+" from the callback", func() {
				if _, err := exec.Invoke(host, ref); err != nil {
					t.Error(err)
				}
			})
			if !errors.Is(inCallback, wasmedge.ErrWrongVMWorkflow) {
				t.Fatalf("%s from the callback = %v, want ErrWrongVMWorkflow", name, inCallback)
			}
			if got, err := exec.Invoke(add, wasmedge.I32(1), wasmedge.I32(2)); err != nil || got[0].MustGet[int32]() != 3 {
				t.Fatalf("add after the %s that failed = %v, %v", name, got, err)
			}
		})
	}
	t.Run("Close of the VM that registered a module", func(t *testing.T) {
		store, err := wasmedge.NewStore()
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		caller, err := wasmedge.NewVM(wasmedge.WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		defer caller.Close()
		owner, err := wasmedge.NewVM(wasmedge.WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Close()
		var inCallback error
		vm := newHostOpVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			inCallback = owner.Close()
			return []wasmedge.Value{wasmedge.I32(0)}, nil
		})
		host, err := vm.RegisteredModule("env")
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.RegisterModule(host); err != nil {
			t.Fatal(err)
		}
		if err := owner.RegisterBytes("m", wasmHostBridgeModule()); err != nil {
			t.Fatal(err)
		}
		finishes(t, "Close from the callback", func() {
			if _, err := caller.ExecuteRegistered("m", "call_host", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
				t.Error(err)
			}
		})
		if !errors.Is(inCallback, wasmedge.ErrWrongVMWorkflow) {
			t.Fatalf("Close from the callback = %v, want ErrWrongVMWorkflow", inCallback)
		}
	})
}

// TestInvokeOfVMFunctionDuringExclusiveCallOfItsExecutor checks an invocation
// of a VM's function through another executor. The invocation takes both
// gates. A callback of an exclusive call on that executor can take the gate of
// the VM. The callback does not wait for that gate, so it fails if the
// invocation holds the gate. For this reason, the invocation must not hold the
// gate of the VM while it waits for the gate of the executor.
func TestInvokeOfVMFunctionDuringExclusiveCallOfItsExecutor(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	mod, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	add, err := mod.FindFunction("add")
	if err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	host, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		close(entered)
		<-proceed
		return nil, vm.LoadBytes(wasmMathModule())
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	a, err := exec.AsyncInvoke(host)
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	invoked := make(chan error, 1)
	go func() {
		_, err := exec.Invoke(add, wasmedge.I32(1), wasmedge.I32(2))
		invoked <- err
	}()
	// Let the invocation wait for the executor's gate.
	time.Sleep(50 * time.Millisecond)
	close(proceed)
	finishes(t, "the exclusive call and the invocation", func() {
		if _, err := a.Result(); err != nil {
			t.Error(err)
		}
		if err := <-invoked; err != nil {
			t.Error(err)
		}
	})
	a.Close()
}

func TestNestedExecutorPreservesStartErrors(t *testing.T) {
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	startErr := errors.New("nested start failed")
	host := newStartHost(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, startErr
	})
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	if err := exec.RegisterImport(store, host); err != nil {
		t.Fatal(err)
	}
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmStartModule())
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
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		nested, err := frame.Executor()
		if err != nil {
			return nil, err
		}
		if _, err := nested.Instantiate(store, ast); !errors.Is(err, startErr) {
			return nil, fmt.Errorf("nested Instantiate: %w", err)
		}
		_, err = nested.Register(store, ast, "guest")
		return nil, err
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn.Close()
	if _, err := exec.InvokeContext(context.Background(), fn); !errors.Is(err, startErr) {
		t.Fatalf("nested Register: %v", err)
	}
}

// newHostLoopVM returns a VM that provides h as env.h for wasmHostLoopModule
// and wasmHostLoopStartModule. If cfg is not nil, the VM uses cfg.
func newHostLoopVM(t *testing.T, cfg *wasmedge.Config, h wasmedge.HostFunc) *wasmedge.VM {
	t.Helper()
	var opts []wasmedge.VMOption
	if cfg != nil {
		opts = append(opts, wasmedge.WithConfig(cfg))
	}
	vm, err := wasmedge.NewVM(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vm.Close() })
	host, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, h, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.AddFunction("h", fn); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(host); err != nil {
		t.Fatal(err)
	}
	return vm
}

// TestStopRequestsAfterANestedCallConsumedOne checks that later stop requests
// still stop the guest after a nested call consumed one. The first function
// entry that sees a stop request consumes it. That entry can be a nested call
// whose ErrInterrupted a host function handles.
func TestStopRequestsAfterANestedCallConsumedOne(t *testing.T) {
	wasmedge.SetLogOff()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	noop, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer noop.Close()
	// consume returns when a nested call consumes a stop request.
	consume := func(frame *wasmedge.CallFrame, quit *atomic.Bool) error {
		nested, err := frame.Executor()
		if err != nil {
			return err
		}
		for !quit.Load() {
			_, err := nested.Invoke(noop)
			if errors.Is(err, wasmedge.ErrInterrupted) {
				return nil
			}
			if err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
		}
		return errors.New("no stop request")
	}

	t.Run("Cancel", func(t *testing.T) {
		var quit atomic.Bool
		var calls atomic.Int64
		entered := make(chan struct{})
		proceed := make(chan struct{})
		consumed := make(chan error, 1)
		vm := newHostLoopVM(t, nil, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
			if quit.Load() {
				return nil, errors.New("the test gave up")
			}
			if calls.Add(1) == 1 {
				close(entered)
				<-proceed
				consumed <- consume(frame, &quit)
			}
			return nil, nil
		})
		if err := vm.LoadBytes(wasmHostLoopModule()); err != nil {
			t.Fatal(err)
		}
		if err := vm.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := vm.Instantiate(); err != nil {
			t.Fatal(err)
		}
		a, err := vm.AsyncExecute("run")
		if err != nil {
			t.Fatal(err)
		}
		resume := sync.OnceFunc(func() { close(proceed) })
		defer func() { quit.Store(true); resume(); a.Close() }()
		<-entered
		if err := a.Cancel(); err != nil {
			t.Fatal(err)
		}
		resume()
		if err := <-consumed; err != nil {
			t.Fatal(err)
		}
		if err := a.Cancel(); err != nil {
			t.Fatal(err)
		}
		if done, err := a.WaitTimeout(5 * time.Second); !done || err != nil {
			t.Fatalf("a second Cancel did not stop the guest: %v", err)
		}
		if _, err := a.Result(); !errors.Is(err, wasmedge.ErrInterrupted) {
			t.Fatalf("Result = %v, want ErrInterrupted", err)
		}
	})

	// run calls call with a context. It sets the deadline of the context
	// after setup, if any, returns, because setup can take longer than the
	// deadline.
	run := func(t *testing.T, cfg *wasmedge.Config, setup func(*wasmedge.VM) error, call func(context.Context, *wasmedge.VM) error) {
		var ctx context.Context
		var quit atomic.Bool
		var calls atomic.Int64
		vm := newHostLoopVM(t, cfg, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
			if quit.Load() {
				return nil, errors.New("the test gave up")
			}
			if calls.Add(1) == 1 {
				<-ctx.Done()
				if err := consume(frame, &quit); err != nil {
					return nil, err
				}
			}
			return nil, nil
		})
		if setup != nil {
			if err := setup(vm); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- call(ctx, vm) }()
		select {
		case err := <-result:
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, wasmedge.ErrInterrupted) {
				t.Fatalf("err = %v, want DeadlineExceeded and ErrInterrupted", err)
			}
		case <-time.After(5 * time.Second):
			quit.Store(true)
			<-result
			t.Fatal("the deadline did not stop the guest")
		}
	}
	t.Run("ExecuteContext", func(t *testing.T) {
		run(t, nil, func(vm *wasmedge.VM) error {
			if err := vm.LoadBytes(wasmHostLoopModule()); err != nil {
				return err
			}
			if err := vm.Validate(); err != nil {
				return err
			}
			return vm.Instantiate()
		}, func(ctx context.Context, vm *wasmedge.VM) error {
			_, err := vm.ExecuteContext(ctx, "run")
			return err
		})
	})
	t.Run("JIT start function", func(t *testing.T) {
		cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeJIT))
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		run(t, cfg, nil, func(ctx context.Context, vm *wasmedge.VM) error {
			_, err := vm.RunBytesContext(ctx, wasmHostLoopStartModule(), "run")
			return err
		})
	})
}

func TestCancellationProbeDoesNotMeterInstructionsOrRunHooks(t *testing.T) {
	cfg, err := wasmedge.NewConfig(wasmedge.WithInstructionCounting(true), wasmedge.WithCostMeasuring(true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	stats, err := wasmedge.NewStatistics()
	if err != nil {
		t.Fatal(err)
	}
	defer stats.Close()
	costs := make([]uint64, 256)
	costs[8] = 7 // Wasm end
	if err := stats.SetCostTable(costs); err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor(wasmedge.WithExecutorConfig(cfg), wasmedge.WithStatistics(stats))
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	hooks := 0
	if err := exec.SetPreHostHook(func() { hooks++ }); err != nil {
		t.Fatal(err)
	}
	if err := exec.SetPostHostHook(func() { hooks++ }); err != nil {
		t.Fatal(err)
	}
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	inner, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, errors.New("the call entry should consume the stop token")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer inner.Close()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	resume := sync.OnceFunc(func() { close(proceed) })
	defer resume()
	outer, err := wasmedge.NewFunction(ft, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		close(entered)
		<-proceed
		nested, err := frame.Executor()
		if err != nil {
			return nil, err
		}
		if _, err := nested.Invoke(inner); !errors.Is(err, wasmedge.ErrInterrupted) {
			return nil, fmt.Errorf("consuming cancellation at guest entry: %v", err)
		}
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer outer.Close()
	a, err := exec.AsyncInvoke(outer)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { resume(); a.Close() }()
	<-entered
	if err := a.Cancel(); err != nil {
		t.Fatal(err)
	}
	resume()
	if _, err := a.Result(); err != nil {
		t.Fatal(err)
	}
	count, countErr := stats.InstrCount()
	cost, costErr := stats.TotalCost()
	if count != 0 || cost != 0 || hooks != 2 || countErr != nil || costErr != nil {
		t.Fatalf("after cancellation: instructions = %d (%v), cost = %d (%v), hooks = %d", count, countErr, cost, costErr, hooks)
	}
}

func TestModuleNamesRemainValidDuringClose(t *testing.T) {
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	owner, err := wasmedge.NewModule("module-to-close")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := vm.RegisterModuleWithAlias("also-closed", owner); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(owner); err != nil {
		t.Fatal(err)
	}
	names, err := store.ModuleNames()
	if err != nil || !slices.Contains(names, "module-to-close") || !slices.Contains(names, "also-closed") {
		t.Fatalf("names before close: %v, %v", names, err)
	}
	closed := make(chan error, 1)
	go func() { closed <- owner.Close() }()
	for range 20 {
		if _, err := vm.RegisteredModuleNames(); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(names, "module-to-close") || !slices.Contains(names, "also-closed") {
		t.Fatalf("previous names changed: %v", names)
	}
	names, err = store.ModuleNames()
	if err != nil || slices.Contains(names, "module-to-close") || slices.Contains(names, "also-closed") {
		t.Fatalf("names after close: %v, %v", names, err)
	}
}

func TestTerminatingStartDoesNotExecutePreviousModule(t *testing.T) {
	for _, mode := range []wasmedge.RunMode{wasmedge.RunModeInterpreter, wasmedge.RunModeJIT, wasmedge.RunModeLazyJIT} {
		t.Run(mode.String(), func(t *testing.T) {
			cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(mode))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			var calls atomic.Int64
			var terminate atomic.Bool
			host := newStartHost(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				calls.Add(1)
				if terminate.Load() {
					return nil, wasmedge.ErrTerminate
				}
				return nil, nil
			})
			if err := vm.RegisterModule(host); err != nil {
				t.Fatal(err)
			}
			wasm := wasmStartModule()
			if _, err := vm.RunBytes(wasm, "run"); err != nil {
				t.Fatal(err)
			}
			active, err := vm.ActiveModule()
			if err != nil {
				t.Fatal(err)
			}
			terminate.Store(true)

			if _, err := vm.RunBytes(wasm, "run"); err != nil || calls.Load() != 3 {
				t.Fatalf("sync termination: calls = %d, err = %v", calls.Load(), err)
			}
			a, err := vm.AsyncRunBytes(wasm, "run")
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			if values, err := a.Result(); err != nil || len(values) != 0 || calls.Load() != 4 {
				t.Fatalf("async termination: values = %v, calls = %d, err = %v", values, calls.Load(), err)
			}
			if err := a.Cancel(); err != nil {
				t.Fatal(err)
			}
			if values, err := vm.RunBytesContext(context.Background(), wasm, "run"); err != nil || len(values) != 0 || calls.Load() != 5 {
				t.Fatalf("context termination: values = %v, calls = %d, err = %v", values, calls.Load(), err)
			}
			if _, err := active.FindFunction("run"); err != nil {
				t.Fatalf("previous module after termination: %v", err)
			}
		})
	}
}

func TestRunsAndLoadsRejectComponentsOnAReusedVM(t *testing.T) {
	cfg, err := wasmedge.NewConfig(wasmedge.WithProposals(wasmedge.ProposalComponent))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	var calls atomic.Int32
	vm := hostCallVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		calls.Add(1)
		return nil, nil
	}, wasmedge.WithConfig(cfg))
	path := filepath.Join(t.TempDir(), "unit.wasm")
	if err := os.WriteFile(path, wasmHostCallModule(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunFile(path, "run"); err != nil {
		t.Fatal(err)
	}
	component := []byte("\x00asm\x0d\x00\x01\x00")
	if err := os.WriteFile(path, component, 0o600); err != nil {
		t.Fatal(err)
	}
	asyncError := func(a *wasmedge.Async, err error) error {
		if err == nil {
			defer a.Close()
			_, err = a.Result()
		}
		return err
	}
	// A staged load must refuse the component. If not, the previous core
	// module stays selected, and Validate, Instantiate, and Execute run it.
	staged := func(err error) error {
		if err == nil {
			if err = vm.Validate(); err == nil {
				if err = vm.Instantiate(); err == nil {
					_, err = vm.Execute("run")
				}
			}
		}
		return err
	}
	for name, run := range map[string]func() error{
		"staged file":   func() error { return staged(vm.LoadFile(path)) },
		"staged bytes":  func() error { return staged(vm.LoadBytes(component)) },
		"file":          func() error { _, err := vm.RunFile(path, "run"); return err },
		"bytes":         func() error { _, err := vm.RunBytes(component, "run"); return err },
		"async file":    func() error { return asyncError(vm.AsyncRunFile(path, "run")) },
		"async bytes":   func() error { return asyncError(vm.AsyncRunBytes(component, "run")) },
		"context file":  func() error { _, err := vm.RunFileContext(t.Context(), path, "run"); return err },
		"context bytes": func() error { _, err := vm.RunBytesContext(t.Context(), component, "run"); return err },
	} {
		if err := run(); !errors.Is(err, wasmedge.ErrMalformedVersion) {
			t.Errorf("%s = %v, want a core module load error", name, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("previous export called %d times, want 1", got)
	}
}

// TestRunsOfASTModulesLeaseTheModuleOnlyForTheLoad checks that a run of an
// ASTModule ends its lease on the ASTModule before it runs guest code. A
// callback of the start function or of the called function can use the
// ASTModule. If not, a validation of the ASTModule waits as long as these
// functions run, and the uses of the ASTModule that come after the validation
// wait too.
func TestRunsOfASTModulesLeaseTheModuleOnlyForTheLoad(t *testing.T) {
	wasmedge.SetLogOff()
	for _, name := range []string{"RunAST", "RunASTContext", "AsyncRunAST"} {
		t.Run(name, func(t *testing.T) {
			// Its start function and "run" are the same function.
			ast := parseModule(t, wasmStartModule())
			probe := newModuleProbe(t, ast)
			var probed []error
			vm := hostStartVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				probed = append(probed, probe.validate())
				return nil, nil
			})
			if err := usesOfASTModules[name](vm, ast, "run"); err != nil {
				t.Fatal(err)
			}
			if len(probed) != 2 {
				t.Fatalf("the host function ran %d times, want 2", len(probed))
			}
			for i, during := range []string{"the start function", "the call"} {
				if probed[i] != nil {
					t.Errorf("during %s: %v", during, probed[i])
				}
			}
		})
	}
}

// usesOfASTModules are the operations of a VM that use an ASTModule under the
// gate of the VM. The runs call the function name with params.
var usesOfASTModules = map[string]func(vm *wasmedge.VM, ast *wasmedge.ASTModule, name string, params ...wasmedge.Value) error{
	"RegisterAST": func(vm *wasmedge.VM, ast *wasmedge.ASTModule, _ string, _ ...wasmedge.Value) error {
		return vm.RegisterAST("m", ast)
	},
	"Validate with the validator of the VM": func(vm *wasmedge.VM, ast *wasmedge.ASTModule, _ string, _ ...wasmedge.Value) error {
		validator, err := vm.Validator()
		if err != nil {
			return err
		}
		return validator.Validate(ast)
	},
	"LoadAST": func(vm *wasmedge.VM, ast *wasmedge.ASTModule, _ string, _ ...wasmedge.Value) error {
		return vm.LoadAST(ast)
	},
	"RunAST": func(vm *wasmedge.VM, ast *wasmedge.ASTModule, name string, params ...wasmedge.Value) error {
		_, err := vm.RunAST(ast, name, params...)
		return err
	},
	"RunASTContext": func(vm *wasmedge.VM, ast *wasmedge.ASTModule, name string, params ...wasmedge.Value) error {
		_, err := vm.RunASTContext(context.Background(), ast, name, params...)
		return err
	},
	"AsyncRunAST": func(vm *wasmedge.VM, ast *wasmedge.ASTModule, name string, params ...wasmedge.Value) error {
		async, err := vm.AsyncRunAST(ast, name, params...)
		if err != nil {
			return err
		}
		defer async.Close()
		return async.Wait()
	},
}

// moduleProbe validates ast in a host callback, and in a goroutine that the
// callback waits for. A validation needs ast for itself. Thus the probe finds
// out whether another use holds ast at that time.
type moduleProbe struct {
	ast       *wasmedge.ASTModule
	validator *wasmedge.Validator
}

func newModuleProbe(t *testing.T, ast *wasmedge.ASTModule) moduleProbe {
	t.Helper()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { validator.Close() })
	return moduleProbe{ast: ast, validator: validator}
}

func (p moduleProbe) validate() error {
	var errs []error
	if err := p.validator.Validate(p.ast); err != nil {
		errs = append(errs, fmt.Errorf("Validate in the callback: %w", err))
	}
	validated := make(chan error, 1)
	go func() { validated <- p.validator.Validate(p.ast) }()
	select {
	case err := <-validated:
		if err != nil {
			errs = append(errs, fmt.Errorf("Validate in a goroutine that the callback waits for: %w", err))
		}
	case <-time.After(5 * time.Second):
		errs = append(errs, errors.New("Validate in a goroutine that the callback waits for has no result"))
	}
	return errors.Join(errs...)
}

// checkWaitingUse checks a use of the ASTModule of p that waits for a guest.
// newGuest gets the host function that the guest calls once. This function
// runs the probe while the use waits.
func (p moduleProbe) checkWaitingUse(t *testing.T, newGuest func(wasmedge.HostFunc) func() error, use func() error) {
	t.Helper()
	entered, resume := make(chan struct{}), make(chan struct{})
	var probed error
	guest := newGuest(func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		close(entered)
		<-resume
		probed = p.validate()
		return nil, nil
	})
	ran := make(chan error, 1)
	go func() { ran <- guest() }()
	select {
	case <-entered:
	case err := <-ran:
		t.Fatalf("the guest returned %v before its host function ran", err)
	}
	used := make(chan error, 1)
	go func() { used <- use() }()
	// Give the use time to reach its wait for the guest.
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-used:
		t.Errorf("the use returned %v and did not wait for the guest", err)
		used <- nil
	default:
	}
	close(resume)
	if err := <-ran; err != nil {
		t.Errorf("the guest returned %v", err)
	}
	if err := <-used; err != nil {
		t.Errorf("the use returned %v", err)
	}
	if probed != nil {
		t.Error(probed)
	}
}

func parseModule(t *testing.T, wasm []byte) *wasmedge.ASTModule {
	t.Helper()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasm)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ast.Close() })
	return ast
}

// TestUsesOfASTModulesWaitForTheVMWithoutTheModule checks an operation of a VM
// that uses an ASTModule. While the operation waits for a guest of the VM, it
// does not hold the ASTModule. As a result, a callback of that guest can use
// the ASTModule. The callback can also wait for another goroutine that uses
// the ASTModule.
func TestUsesOfASTModulesWaitForTheVMWithoutTheModule(t *testing.T) {
	wasmedge.SetLogOff()
	for name, use := range usesOfASTModules {
		t.Run(name, func(t *testing.T) {
			ast := parseModule(t, wasmMathModule())
			var vm *wasmedge.VM
			newModuleProbe(t, ast).checkWaitingUse(t, func(h wasmedge.HostFunc) func() error {
				vm = newHostLoopVM(t, nil, h)
				return func() error {
					_, err := vm.RunBytes(wasmHostCallModule(), "run")
					return err
				}
			}, func() error { return use(vm, ast, "add", wasmedge.I32(1), wasmedge.I32(2)) })
		})
	}
}

// TestInstantiationsWaitWithoutTheModule checks the other waits of an
// operation that instantiates an ASTModule. While the operation waits, it does
// not hold the ASTModule.
func TestInstantiationsWaitWithoutTheModule(t *testing.T) {
	wasmedge.SetLogOff()
	type setup struct {
		vm    *wasmedge.VM // of store
		exec  *wasmedge.Executor
		store *wasmedge.Store
	}
	newExecutor := func(t *testing.T) *wasmedge.Executor {
		t.Helper()
		exec, err := wasmedge.NewExecutor()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { exec.Close() })
		return exec
	}
	// Each of these functions returns a guest that calls h.
	callOfTheExecutor := func(t *testing.T, s setup, h wasmedge.HostFunc) func() error {
		start, err := newStartHost(t, h).FindFunction("start")
		if err != nil {
			t.Fatal(err)
		}
		return func() error {
			_, err := s.exec.InvokeContext(context.Background(), start)
			return err
		}
	}
	instantiationInTheStore := func(t *testing.T, s setup, h wasmedge.HostFunc) func() error {
		other, ast := newExecutor(t), parseModule(t, wasmStartModule())
		if err := newModuleProbe(t, ast).validator.Validate(ast); err != nil {
			t.Fatal(err)
		}
		if err := other.RegisterImport(s.store, newStartHost(t, h)); err != nil {
			t.Fatal(err)
		}
		return func() error {
			mod, err := other.Instantiate(s.store, ast)
			mod.Close()
			return err
		}
	}
	// The call is on another Executor. It uses mod because it gets a reference
	// to a function of mod.
	callWith := func(t *testing.T, mod *wasmedge.Module, h wasmedge.HostFunc) func() error {
		t.Helper()
		add, err := mod.FindFunction("add")
		if err != nil {
			t.Fatal(err)
		}
		ref, err := wasmedge.FuncRefVal(add)
		if err != nil {
			t.Fatal(err)
		}
		ft, err := wasmedge.NewFunctionType([]wasmedge.ValType{wasmedge.ValTypeFuncRef()}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ft.Close()
		fn, err := wasmedge.NewFunction(ft, h, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { fn.Close() })
		other := newExecutor(t)
		return func() error {
			_, err := other.Invoke(fn, ref)
			return err
		}
	}
	callWithTheActiveModule := func(t *testing.T, s setup, h wasmedge.HostFunc) func() error {
		if _, err := s.vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
			t.Fatal(err)
		}
		mod, err := s.vm.ActiveModule()
		if err != nil {
			t.Fatal(err)
		}
		return callWith(t, mod, h)
	}
	callWithTheReplacedModule := func(t *testing.T, s setup, h wasmedge.HostFunc) func() error {
		if err := s.vm.RegisterBytes("m", wasmMathModule()); err != nil {
			t.Fatal(err)
		}
		mod, err := s.vm.RegisteredModule("m")
		if err != nil {
			t.Fatal(err)
		}
		guest := callWith(t, mod, h)
		// Another VM frees the name "m" in the store. The VM of s keeps its
		// module until it registers another module under that name.
		other, err := wasmedge.NewVM(wasmedge.WithStore(s.store))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { other.Close() })
		if err := other.DeleteRegisteredModule("m"); err != nil {
			t.Fatal(err)
		}
		return guest
	}
	instantiate := func(s setup, ast *wasmedge.ASTModule) error {
		mod, err := s.exec.Instantiate(s.store, ast)
		mod.Close()
		return err
	}
	register := func(s setup, ast *wasmedge.ASTModule) error {
		_, err := s.exec.Register(s.store, ast, "m")
		return err
	}
	run := func(name string) func(setup, *wasmedge.ASTModule) error {
		return func(s setup, ast *wasmedge.ASTModule) error {
			return usesOfASTModules[name](s.vm, ast, "add", wasmedge.I32(1), wasmedge.I32(2))
		}
	}
	for _, tc := range []struct {
		name     string
		newGuest func(*testing.T, setup, wasmedge.HostFunc) func() error
		use      func(setup, *wasmedge.ASTModule) error
	}{
		{"Instantiate waits for a call of the Executor", callOfTheExecutor, instantiate},
		{"Register waits for a call of the Executor", callOfTheExecutor, register},
		{"Instantiate waits for an instantiation in the store", instantiationInTheStore, instantiate},
		{"Register waits for an instantiation in the store", instantiationInTheStore, register},
		{"RunAST waits for an instantiation in the store", instantiationInTheStore, run("RunAST")},
		{"RunASTContext waits for an instantiation in the store", instantiationInTheStore, run("RunASTContext")},
		{"RunAST waits for a call with the active module", callWithTheActiveModule, run("RunAST")},
		{"RunASTContext waits for a call with the active module", callWithTheActiveModule, run("RunASTContext")},
		{"RegisterAST waits for a call with the module that it replaces", callWithTheReplacedModule, run("RegisterAST")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ast := parseModule(t, wasmMathModule())
			probe := newModuleProbe(t, ast)
			if err := probe.validator.Validate(ast); err != nil {
				t.Fatal(err)
			}
			store, err := wasmedge.NewStore()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { store.Close() })
			vm, err := wasmedge.NewVM(wasmedge.WithStore(store))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { vm.Close() })
			s := setup{vm: vm, exec: newExecutor(t), store: store}
			probe.checkWaitingUse(t, func(h wasmedge.HostFunc) func() error { return tc.newGuest(t, s, h) },
				func() error { return tc.use(s, ast) })
		})
	}
}

// TestUsesOfASTModulesWaitForTheModuleWithoutTheVM checks the other order of
// TestUsesOfASTModulesWaitForTheVMWithoutTheModule. While the operation of a
// VM waits for a registration of the ASTModule in another VM, it does not hold
// its own VM. As a result, a callback of that registration can call a function
// of the VM.
func TestUsesOfASTModulesWaitForTheModuleWithoutTheVM(t *testing.T) {
	wasmedge.SetLogOff()
	for name, use := range usesOfASTModules {
		t.Run(name, func(t *testing.T) {
			ast := parseModule(t, wasmStartModule())
			// The VM has its own env.start, which does nothing.
			vm := hostStartVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) { return nil, nil })
			if err := vm.RegisterBytes("math", wasmMathModule()); err != nil {
				t.Fatal(err)
			}
			entered, resume := make(chan struct{}), make(chan struct{})
			var called error
			registering := hostStartVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				close(entered)
				<-resume
				_, called = vm.ExecuteRegistered("math", "add", wasmedge.I32(1), wasmedge.I32(2))
				return nil, nil
			})
			registered := make(chan error, 1)
			go func() { registered <- registering.RegisterAST("other", ast) }()
			select {
			case <-entered:
			case err := <-registered:
				t.Fatalf("RegisterAST = %v before its start function ran", err)
			}
			used := make(chan error, 1)
			go func() { used <- use(vm, ast, "run") }()
			// Give the operation time to reach its wait for the registration.
			time.Sleep(50 * time.Millisecond)
			close(resume)
			if err := <-registered; err != nil {
				t.Errorf("RegisterAST = %v", err)
			}
			if err := <-used; err != nil {
				t.Errorf("%s = %v", name, err)
			}
			if called != nil {
				t.Errorf("ExecuteRegistered in the start function = %v", called)
			}
		})
	}
}

func TestRunASTContextCancelsWhileRegisterASTHoldsTheModule(t *testing.T) {
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmStartModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	registering, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer registering.Close()
	runner, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Close()
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	host := newStartHost(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		close(entered)
		<-resume
		return nil, nil
	})
	if err := registering.RegisterModule(host); err != nil {
		t.Fatal(err)
	}
	registered := make(chan error, 1)
	go func() { registered <- registering.RegisterAST("m", ast) }()
	select {
	case <-entered:
	case err := <-registered:
		t.Fatalf("registration finished before its start function: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runner.RunASTContext(ctx, ast, "run")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunASTContext = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunASTContext waited for the other VM after its deadline")
	}
	release()
	if err := <-registered; err != nil {
		t.Fatal(err)
	}
	if err := ast.Close(); err != nil {
		t.Fatalf("cancelled read retained the AST: %v", err)
	}
}

func TestTerminatingStartReportsErrTerminate(t *testing.T) {
	terminate := func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, wasmedge.ErrTerminate
	}
	wasm := wasmStartModule()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasm)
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
	if err := exec.RegisterImport(store, newStartHost(t, terminate)); err != nil {
		t.Fatal(err)
	}
	if mod, err := exec.Instantiate(store, ast); mod != nil || !errors.Is(err, wasmedge.ErrTerminate) {
		t.Fatalf("Executor.Instantiate = %v, %v", mod, err)
	}
	if mod, err := exec.Register(store, ast, "m"); mod != nil || !errors.Is(err, wasmedge.ErrTerminate) {
		t.Fatalf("Executor.Register = %v, %v", mod, err)
	}
	if names, err := store.ModuleNames(); err != nil || slices.Contains(names, "m") {
		t.Fatalf("store names after a terminated registration: %v, %v", names, err)
	}

	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterModule(newStartHost(t, terminate)); err != nil {
		t.Fatal(err)
	}
	if err := vm.LoadBytes(wasm); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); !errors.Is(err, wasmedge.ErrTerminate) {
		t.Fatalf("VM.Instantiate: %v", err)
	}
	if _, err := vm.ActiveModule(); !errors.Is(err, wasmedge.ErrNotFound) {
		t.Fatalf("active module after a terminated start: %v", err)
	}
	if err := vm.RegisterBytes("m", wasm); !errors.Is(err, wasmedge.ErrTerminate) {
		t.Fatalf("VM.RegisterBytes: %v", err)
	}
	if err := vm.RegisterAST("m", ast); !errors.Is(err, wasmedge.ErrTerminate) {
		t.Fatalf("VM.RegisterAST: %v", err)
	}
	if _, err := vm.RegisteredModule("m"); !errors.Is(err, wasmedge.ErrNotFound) {
		t.Fatalf("registered module after a terminated start: %v", err)
	}

	// A terminated call has no results, synchronously or asynchronously.
	ft, err := wasmedge.NewFunctionType(nil, []wasmedge.ValType{wasmedge.ValTypeI32()})
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, terminate, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn.Close()
	if values, err := exec.Invoke(fn); err != nil || len(values) != 0 {
		t.Fatalf("Invoke after termination = %v, %v", values, err)
	}
}

func TestPausedActiveViewsReportResourceInUse(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	mod, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	fn, err := mod.FindFunction("add")
	if err != nil {
		t.Fatal(err)
	}
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	start, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		// Both the start function and run call it.
		select {
		case <-entered:
		default:
			close(entered)
			<-release
		}
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.AddFunction("start", start); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	// A run can replace the active module at any point of the instantiation
	// of the new module. The start function of the new module runs during
	// that instantiation.
	ran := make(chan error, 1)
	go func() {
		a, err := vm.AsyncRunBytes(wasmStartModule(), "run")
		if err == nil {
			_, err = a.Result()
			a.Close()
		}
		ran <- err
	}()
	<-entered
	_, err = fn.Type()
	close(release)
	if !errors.Is(err, wasmedge.ErrResourceInUse) {
		t.Fatalf("active-module handle during the instantiation of a run: %v", err)
	}
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	if _, err := fn.Type(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("active-module handle after replacement: %v", err)
	}
}

func TestCallFrameExecutorRejectsOtherThreads(t *testing.T) {
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	noop, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer noop.Close()
	var helper error
	fn, err := wasmedge.NewFunction(ft, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		view, err := frame.Executor()
		if err != nil {
			return nil, err
		}
		if _, err := view.Invoke(noop); err != nil {
			return nil, fmt.Errorf("invoke on the callback thread: %w", err)
		}
		// The caller's gate covers only this thread. If not, a helper
		// goroutine can consume a cancellation that is for the caller.
		done := make(chan error)
		go func() {
			_, err := view.Invoke(noop)
			done <- err
		}()
		helper = <-done
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn.Close()
	if _, err := exec.Invoke(fn); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(helper, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("CallFrame executor on another goroutine: %v", helper)
	}
}

// finishes fails the test if f does not return within a few seconds.
func finishes(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

func TestCloseFromCallbackUnderLeaseReturnsError(t *testing.T) {
	i32x2 := []wasmedge.ValType{wasmedge.ValTypeI32(), wasmedge.ValTypeI32()}
	opType, err := wasmedge.NewFunctionType(i32x2, []wasmedge.ValType{wasmedge.ValTypeI32()})
	if err != nil {
		t.Fatal(err)
	}
	defer opType.Close()
	voidType, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer voidType.Close()

	t.Run("calling module", func(t *testing.T) {
		var mod *wasmedge.Module
		var closeErr error
		host, err := wasmedge.NewModule("env")
		if err != nil {
			t.Fatal(err)
		}
		defer host.Close()
		op, err := wasmedge.NewFunction(opType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			closeErr = mod.Close()
			return []wasmedge.Value{wasmedge.I32(0)}, nil
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := host.AddFunction("host_op", op); err != nil {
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
		if err := exec.RegisterImport(store, host); err != nil {
			t.Fatal(err)
		}
		loader, err := wasmedge.NewLoader(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer loader.Close()
		ast, err := loader.ParseBytes(wasmHostBridgeModule())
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
		mod, err = exec.Instantiate(store, ast)
		if err != nil {
			t.Fatal(err)
		}
		defer mod.Close()
		fn, err := mod.FindFunction("call_host")
		if err != nil {
			t.Fatal(err)
		}
		finishes(t, "Invoke closing its own module", func() {
			_, err = exec.Invoke(fn, wasmedge.I32(1), wasmedge.I32(2))
		})
		if err != nil || !errors.Is(closeErr, wasmedge.ErrWrongVMWorkflow) {
			t.Fatalf("Invoke = %v, Close in callback = %v", err, closeErr)
		}
	})

	t.Run("own function", func(t *testing.T) {
		var fn *wasmedge.Function
		var closeErr error
		fn, err := wasmedge.NewFunction(voidType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			closeErr = fn.Close()
			return nil, nil
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer fn.Close()
		exec, err := wasmedge.NewExecutor()
		if err != nil {
			t.Fatal(err)
		}
		defer exec.Close()
		finishes(t, "Invoke closing its own function", func() {
			_, err = exec.Invoke(fn)
		})
		if err != nil || !errors.Is(closeErr, wasmedge.ErrWrongVMWorkflow) {
			t.Fatalf("Invoke = %v, Close in callback = %v", err, closeErr)
		}
	})

	t.Run("registered module", func(t *testing.T) {
		var closeErr error
		env, err := wasmedge.NewModule("env")
		if err != nil {
			t.Fatal(err)
		}
		defer env.Close()
		shutdown, err := wasmedge.NewFunction(voidType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			closeErr = env.Close()
			return nil, nil
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := env.AddFunction("shutdown", shutdown); err != nil {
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
		finishes(t, "ExecuteRegistered closing its module", func() {
			_, err = vm.ExecuteRegistered("env", "shutdown")
		})
		if err != nil || !errors.Is(closeErr, wasmedge.ErrWrongVMWorkflow) {
			t.Fatalf("ExecuteRegistered = %v, Close in callback = %v", err, closeErr)
		}
	})
}

func TestOtherExecutorRunsVMFunctionUnderVMGate(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	host, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	ft, err := wasmedge.NewFunctionType(
		[]wasmedge.ValType{wasmedge.ValTypeI32(), wasmedge.ValTypeI32()}, []wasmedge.ValType{wasmedge.ValTypeI32()},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	entered := make(chan struct{}, 1)
	var reentry error
	op, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		entered <- struct{}{}
		// Let the replacement below start to wait before the callback
		// reenters the VM.
		time.Sleep(200 * time.Millisecond)
		_, reentry = vm.ActiveModule()
		return []wasmedge.Value{wasmedge.I32(0)}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.AddFunction("host_op", op); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(host); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunBytes(wasmHostBridgeModule(), "bump_counter", wasmedge.I32(1)); err != nil {
		t.Fatal(err)
	}
	mod, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	fn, err := mod.FindFunction("call_host")
	if err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()

	invoked := make(chan error, 1)
	go func() {
		_, err := exec.Invoke(fn, wasmedge.I32(1), wasmedge.I32(2))
		invoked <- err
	}()
	<-entered
	finishes(t, "replacing the active module during a call through another executor", func() {
		_, err = vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2))
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-invoked; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(reentry, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("VM reentry from a call through another executor: %v", reentry)
	}
	mod, err = vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	add, err := mod.FindFunction("add")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.AsyncInvoke(add, wasmedge.I32(1), wasmedge.I32(2)); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("AsyncInvoke of a VM function through another executor: %v", err)
	}
	vmExec, err := vm.Executor()
	if err != nil {
		t.Fatal(err)
	}
	if values, err := vmExec.InvokeContext(context.Background(), add, wasmedge.I32(1), wasmedge.I32(2)); err != nil || values[0].MustGet[int32]() != 3 {
		t.Fatalf("InvokeContext through the VM's executor = %v, %v", values, err)
	}
}

func TestContextExecutionIsNotStarvedBySyncCalls(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = vm.Execute("spin", wasmedge.I64(20000))
			}
		})
	}
	defer wg.Wait()
	defer close(stop)
	// Let the synchronous calls overlap so the read gate is never free.
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := vm.ExecuteContext(ctx, "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatalf("ExecuteContext under synchronous load failed after %v: %v", time.Since(start), err)
	}
}

// TestSyncCallsAreNotStarvedByContextExecution checks that exclusive calls
// that follow each other do not starve the calls that share the gate. This is
// also true for the calls of the VM's functions through another executor.
func TestSyncCallsAreNotStarvedByContextExecution(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	active, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	add, err := active.FindFunction("add")
	if err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = vm.ExecuteContext(context.Background(), "spin", wasmedge.I64(200_000))
			}
		})
	}
	defer wg.Wait()
	defer close(stop)
	// Let the exclusive calls overlap so a writer always waits.
	time.Sleep(50 * time.Millisecond)
	for name, call := range map[string]func() ([]wasmedge.Value, error){
		"Execute": func() ([]wasmedge.Value, error) { return vm.Execute("add", wasmedge.I32(1), wasmedge.I32(2)) },
		"Invoke through another executor": func() ([]wasmedge.Value, error) {
			return exec.Invoke(add, wasmedge.I32(1), wasmedge.I32(2))
		},
	} {
		finishes(t, name+" beside exclusive calls", func() {
			if got, err := call(); err != nil || got[0].MustGet[int32]() != 3 {
				t.Errorf("%s = %v, %v", name, got, err)
			}
		})
	}
}

func TestCancelledContextWaiterReleasesGate(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	a, err := vm.AsyncExecute("spin", wasmedge.I64(1<<40))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	defer a.Cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := vm.ExecuteContext(ctx, "add", wasmedge.I32(1), wasmedge.I32(2)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ExecuteContext behind a running call: %v", err)
	}
	if err := a.Cancel(); err != nil {
		t.Fatal(err)
	}
	_, _ = a.Result()
	finishes(t, "Execute after a cancelled waiter", func() {
		_, err = vm.Execute("add", wasmedge.I32(1), wasmedge.I32(2))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMetadataReadsDoNotWaitForAsyncExecute(t *testing.T) {
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	a, err := vm.AsyncExecute("spin", wasmedge.I64(1<<40))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	defer a.Cancel()
	finishes(t, "metadata reads during AsyncExecute", func() {
		if _, err = vm.ActiveModule(); err != nil {
			return
		}
		if _, err = vm.FunctionType("add"); err != nil {
			return
		}
		if _, err = vm.ExportedFunctions(); err != nil {
			return
		}
		if _, err = vm.WASIModule(); errors.Is(err, wasmedge.ErrNotFound) {
			err = nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestJITContextRunInterruptsStartFunction(t *testing.T) {
	for _, mode := range []wasmedge.RunMode{wasmedge.RunModeJIT, wasmedge.RunModeLazyJIT} {
		t.Run(mode.String(), func(t *testing.T) {
			cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(mode), wasmedge.WithCompilerInterruptible(true))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			exec, err := vm.Executor()
			if err != nil {
				t.Fatal(err)
			}
			var hooks atomic.Int64
			if err := exec.SetPreHostHook(func() { hooks.Add(1) }); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			finishes(t, "RunBytesContext with a looping start function", func() {
				_, err = vm.RunBytesContext(ctx, wasmLoopingStartModule(), "run")
			})
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, wasmedge.ErrInterrupted) {
				t.Fatalf("RunBytesContext: %v", err)
			}
			if n := hooks.Load(); n != 0 {
				t.Fatalf("the module has no host calls, but hooks ran %d times", n)
			}
			// A stop request must not stay for the next call.
			values, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(20), wasmedge.I32(22))
			if err != nil || values[0].MustGet[int32]() != 42 {
				t.Fatalf("RunBytes after an interrupted start: %v, %v", values, err)
			}
		})
	}
}

func TestSharedStoreVMsWaitInsteadOfFailing(t *testing.T) {
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterBytes("math", wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	host, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	entered := make(chan struct{})
	release := make(chan struct{})
	block, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		close(entered)
		<-release
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.AddFunction("block", block); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(host); err != nil {
		t.Fatal(err)
	}

	t.Run("new VM during a call", func(t *testing.T) {
		// A new VM on the store does not wait for a call that holds a name.
		executed := make(chan error, 1)
		go func() {
			_, err := vm.ExecuteRegistered("env", "block")
			executed <- err
		}()
		select {
		case <-entered:
		case err := <-executed:
			t.Fatalf("ExecuteRegistered = %v before its host function ran", err)
		}
		other, err := wasmedge.NewVM(wasmedge.WithStore(store))
		close(release)
		if err != nil {
			t.Fatalf("NewVM during ExecuteRegistered on the shared store: %v", err)
		}
		other.Close()
		if err := <-executed; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("concurrent new VMs, calls, and lookups", func(t *testing.T) {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 64)
		for range 8 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					next, err := wasmedge.NewVM(wasmedge.WithStore(store))
					if err != nil {
						errs <- fmt.Errorf("NewVM: %w", err)
						return
					}
					next.Close()
				}
			})
		}
		for range 4 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if _, err := vm.ExecuteRegistered("math", "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
						errs <- fmt.Errorf("ExecuteRegistered: %w", err)
						return
					}
					if _, err := store.FindModule("math"); err != nil {
						errs <- fmt.Errorf("FindModule: %w", err)
						return
					}
				}
			})
		}
		time.Sleep(300 * time.Millisecond)
		close(stop)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})
}

func TestExecutorCloseRejectsItsOwnCallback(t *testing.T) {
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		if err := exec.Close(); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			return nil, fmt.Errorf("reentrant Executor Close: %v", err)
		}
		view, err := frame.Executor()
		if err != nil {
			return nil, err
		}
		return nil, view.Close()
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn.Close()
	if _, err := exec.Invoke(fn); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.InvokeContext(context.Background(), fn); err != nil {
		t.Fatal(err)
	}
}

// TestConcurrentVMCloseFromCallback checks a Close from a host callback that
// reads the views of the VM's registered modules. Meanwhile, the Close of
// another goroutine invalidates the views.
func TestConcurrentVMCloseFromCallback(t *testing.T) {
	wasmedge.SetLogOff()
	for range 50 {
		target, err := wasmedge.NewVM()
		if err != nil {
			t.Fatal(err)
		}
		for i := range 8 {
			if err := target.RegisterBytes(fmt.Sprintf("m%d", i), wasmMathModule()); err != nil {
				t.Fatal(err)
			}
		}
		start, done := make(chan struct{}), make(chan struct{})
		go func() {
			<-start
			target.Close()
			close(done)
		}()
		vm := newHostLoopVM(t, nil, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			close(start)
			for {
				select {
				case <-done:
					return nil, nil
				default:
					target.Close()
				}
			}
		})
		if _, err := vm.RunBytes(wasmHostCallModule(), "run"); err != nil {
			t.Fatal(err)
		}
	}
}

// TestWASIExitCodeOfEveryView checks that every view of a native WASI module
// reports its exit code. This is also true before InitWASI, when native WASI
// stdio does not identify the module yet.
func TestWASIExitCodeOfEveryView(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	for round, code := range []int32{77, 42} {
		if round > 0 {
			// Cleanup registers a new WASI module.
			if err := vm.Cleanup(); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := vm.RunBytes(wasmWASIModule(), "exit_with", wasmedge.I32(code)); err != nil {
			t.Fatal(err)
		}
		wasi, err := vm.WASIModule()
		if err != nil {
			t.Fatal(err)
		}
		name, err := wasi.Name()
		if err != nil {
			t.Fatal(err)
		}
		registered, err := vm.RegisteredModule(name)
		if err != nil {
			t.Fatal(err)
		}
		store, err := vm.Store()
		if err != nil {
			t.Fatal(err)
		}
		found, err := store.FindModule(name)
		if err != nil {
			t.Fatal(err)
		}
		for view, mod := range map[string]*wasmedge.Module{"WASIModule": wasi, "RegisteredModule": registered, "Store.FindModule": found} {
			if got, err := mod.WASIExitCode(); err != nil || got != uint32(code) {
				t.Fatalf("round %d: WASIExitCode of %s = %d, %v; want %d", round, view, got, err, code)
			}
		}
	}
}

// TestHostModuleUnderTheWASINameIsNoWASIModule checks a host module that
// takes the WASI name in a shared store first. That module is not a WASI
// module, but the ImportModule method of the WASI VM returns it.
func TestHostModuleUnderTheWASINameIsNoWASIModule(t *testing.T) {
	wasmedge.SetLogOff()
	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	fake, err := wasmedge.NewModule("wasi_snapshot_preview1")
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	if err := exec.RegisterImport(store, fake); err != nil {
		t.Fatal(err)
	}
	cfg, err := wasmedge.NewConfig(wasmedge.WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg), wasmedge.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	mod, err := vm.WASIModule()
	if err != nil {
		t.Fatal(err)
	}
	if code, err := mod.WASIExitCode(); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("WASIExitCode of the host module = %d, %v; want ErrWrongVMWorkflow", code, err)
	}
	if err := mod.InitWASI(wasmedge.WASIConfig{}); !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("InitWASI of the host module = %v, want ErrWrongVMWorkflow", err)
	}
}

// TestAsyncWaitFromItsOwnCallback checks that a host callback of an
// asynchronous execution cannot wait for that execution. The execution waits
// for the callback to return.
func TestAsyncWaitFromItsOwnCallback(t *testing.T) {
	wasmedge.SetLogOff()
	ready := make(chan *wasmedge.Async, 1)
	var errs []error
	var polled bool
	vm := newHostLoopVM(t, nil, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		a := <-ready
		_, resultErr := a.Result()
		_, waitCtxErr := a.WaitContext(context.Background())
		_, waitTimeoutErr := a.WaitTimeout(time.Minute)
		done, pollErr := a.WaitTimeout(0)
		polled = !done && pollErr == nil
		errs = []error{a.Close(), a.Wait(), resultErr, waitCtxErr, waitTimeoutErr}
		return nil, nil
	})
	if err := vm.LoadBytes(wasmHostCallModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	finishes(t, "the asynchronous execution", func() {
		a, err := vm.AsyncExecute("run")
		if err != nil {
			t.Error(err)
			return
		}
		ready <- a
		if _, err := a.Result(); err != nil {
			t.Error(err)
		}
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	})
	for i, err := range errs {
		if !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			t.Errorf("wait %d from the execution's own callback: %v", i, err)
		}
	}
	if !polled {
		t.Error("WaitTimeout(0) from the execution's own callback did not report it unfinished")
	}
}

// TestAsynchronousCallsInACallback checks that a callback cannot start an
// asynchronous call. The guest code of an asynchronous call runs on another
// thread. The callbacks on that thread cannot tell that they reenter the
// caller of the callback that started the call.
func TestAsynchronousCallsInACallback(t *testing.T) {
	wasmedge.SetLogOff()
	other, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.LoadBytes(wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	if err := other.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := other.Instantiate(); err != nil {
		t.Fatal(err)
	}
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	i32 := []wasmedge.ValType{wasmedge.ValTypeI32()}
	ft, err := wasmedge.NewFunctionType(append(i32, i32...), i32)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	add, err := wasmedge.NewFunction(ft, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{wasmedge.I32(args[0].MustGet[int32]() + args[1].MustGet[int32]())}, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer add.Close()
	ctx := context.Background()
	calls := map[string]func() error{
		"VM.AsyncExecute": func() error {
			a, err := other.AsyncExecute("add", wasmedge.I32(1), wasmedge.I32(2))
			a.Close()
			return err
		},
		"VM.ExecuteContext": func() error {
			_, err := other.ExecuteContext(ctx, "add", wasmedge.I32(1), wasmedge.I32(2))
			return err
		},
		"VM.RunBytesContext": func() error {
			_, err := other.RunBytesContext(ctx, wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2))
			return err
		},
		"Executor.AsyncInvoke": func() error {
			a, err := exec.AsyncInvoke(add, wasmedge.I32(1), wasmedge.I32(2))
			a.Close()
			return err
		},
		"Executor.InvokeContext": func() error {
			_, err := exec.InvokeContext(ctx, add, wasmedge.I32(1), wasmedge.I32(2))
			return err
		},
	}
	errs := map[string]error{}
	vm := newHostLoopVM(t, nil, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		for name, call := range calls {
			errs[name] = call()
		}
		return nil, nil
	})
	finishes(t, "the callback", func() {
		if _, err := vm.RunBytes(wasmHostCallModule(), "run"); err != nil {
			t.Error(err)
		}
	})
	for name, err := range errs {
		if !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			t.Errorf("%s in a callback: %v", name, err)
		}
	}
	for name, call := range calls {
		if err := call(); err != nil {
			t.Errorf("%s outside callbacks: %v", name, err)
		}
	}
}

// TestAsyncInvokeOfACallFrameFunction checks that AsyncInvoke refuses a
// function from a CallFrame. Such a function can belong to a VM. The worker
// thread of an asynchronous call cannot mark the callbacks of that VM.
func TestAsyncInvokeOfACallFrameFunction(t *testing.T) {
	wasmedge.SetLogOff()
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	var asyncErr error
	vm := newHostLoopVM(t, nil, func(cf *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		mod, err := cf.Module()
		if err != nil {
			return nil, err
		}
		run, err := mod.FindFunction("run")
		if err != nil {
			return nil, err
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			var a *wasmedge.Async
			if a, asyncErr = exec.AsyncInvoke(run); a != nil {
				a.Close()
			}
		}()
		<-done
		return nil, nil
	})
	finishes(t, "the callback", func() {
		if _, err := vm.RunBytes(wasmHostCallModule(), "run"); err != nil {
			t.Error(err)
		}
	})
	if !errors.Is(asyncErr, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("AsyncInvoke of a CallFrame function: %v", asyncErr)
	}
}

// TestCallbackDoesNotWaitBehindAnOperationThatWaitsForItsCaller checks a
// callback whose caller holds a lease on a VM's module. An exclusive operation
// holds the gate of the VM and waits for that lease. The callback cannot wait
// for the gate of the VM meanwhile.
func TestCallbackDoesNotWaitBehindAnOperationThatWaitsForItsCaller(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	// Instantiate the loaded module again later.
	if err := vm.LoadBytes(wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	active, err := vm.ActiveModule()
	if err != nil {
		t.Fatal(err)
	}
	add, err := active.FindFunction("add")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := wasmedge.FuncRefVal(add)
	if err != nil {
		t.Fatal(err)
	}
	vmExec, err := vm.Executor()
	if err != nil {
		t.Fatal(err)
	}
	other, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	calls := map[string]func() error{
		"VM.Execute":      func() error { _, err := vm.Execute("add", wasmedge.I32(1), wasmedge.I32(2)); return err },
		"VM.ActiveModule": func() error { _, err := vm.ActiveModule(); return err },
		"VM.FunctionType": func() error { _, err := vm.FunctionType("add"); return err },
		"VM.Validate":     func() error { return vm.Validate() },
		"VM's Executor.Invoke": func() error {
			_, err := vmExec.Invoke(add, wasmedge.I32(1), wasmedge.I32(2))
			return err
		},
		"another Executor.Invoke": func() error {
			_, err := other.Invoke(add, wasmedge.I32(1), wasmedge.I32(2))
			return err
		},
	}
	errs := map[string]error{}
	instantiated := make(chan error, 1)
	refType, err := wasmedge.NewFunctionType([]wasmedge.ValType{wasmedge.ValTypeFuncRef()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer refType.Close()
	host, err := wasmedge.NewFunction(refType, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		// The call holds a lease on the module of its argument. Instantiate
		// waits for that lease while it holds the gate.
		go func() { instantiated <- vm.Instantiate() }()
		// Wait until Instantiate holds the gate. After that, calls from the
		// callback fail and do not run.
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if _, err := vm.ActiveModule(); errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
				break
			}
		}
		for name, call := range calls {
			errs[name] = call()
		}
		return nil, nil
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
	finishes(t, "the callback", func() {
		if _, err := exec.Invoke(host, ref); err != nil {
			t.Error(err)
		}
	})
	if err := <-instantiated; err != nil {
		t.Fatal(err)
	}
	for name, err := range errs {
		if !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			t.Errorf("%s from the callback: %v", name, err)
		}
	}
}

// TestLazyJITCallsRunOneAtATime checks that the calls of a LazyJIT VM run one
// at a time. LazyJIT compiles a function of the VM on demand. This frees the
// instructions that another call can interpret at the same time.
func TestLazyJITCallsRunOneAtATime(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeLazyJIT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.LoadBytes(wasmMathModule()); err != nil {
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
	spinFn, err := active.FindFunction("spin")
	if err != nil {
		t.Fatal(err)
	}
	vmExec, err := vm.Executor()
	if err != nil {
		t.Fatal(err)
	}
	other, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for name, exec := range map[string]*wasmedge.Executor{"the VM's": vmExec, "another": other} {
		// The interpreter runs spin. If the calls do not run one at a time,
		// vm.Execute compiles spin at the same time.
		invoked := make(chan error, 1)
		go func() {
			got, err := exec.Invoke(spinFn, wasmedge.I64(20_000_000))
			if err == nil && got[0].MustGet[int64]() != 0 {
				err = fmt.Errorf("spin = %v", got)
			}
			invoked <- err
		}()
		time.Sleep(50 * time.Millisecond)
		if got, err := vm.Execute("spin", wasmedge.I64(5)); err != nil || got[0].MustGet[int64]() != 0 {
			t.Fatalf("Execute(spin) beside %s executor's Invoke = %v, %v", name, got, err)
		}
		if err := <-invoked; err != nil {
			t.Fatalf("Invoke(spin) through %s executor: %v", name, err)
		}
		if err := vm.Cleanup(); err != nil {
			t.Fatal(err)
		}
		if err := vm.LoadBytes(wasmMathModule()); err != nil {
			t.Fatal(err)
		}
		if err := vm.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := vm.Instantiate(); err != nil {
			t.Fatal(err)
		}
		if active, err = vm.ActiveModule(); err != nil {
			t.Fatal(err)
		}
		if spinFn, err = active.FindFunction("spin"); err != nil {
			t.Fatal(err)
		}
	}
}

// TestLazyJITCallbacksCannotReenterTheirVM checks that a callback of a LazyJIT
// VM cannot call into the VM. A nested call through the CallFrame's executor
// can compile a function that the outer call still interprets. The compilation
// frees the instructions of that function. Other modes allow the nested call.
func TestLazyJITCallbacksCannotReenterTheirVM(t *testing.T) {
	wasmedge.SetLogOff()
	for _, mode := range []wasmedge.RunMode{wasmedge.RunModeLazyJIT, wasmedge.RunModeInterpreter} {
		t.Run(mode.String(), func(t *testing.T) {
			cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(mode))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			host, err := wasmedge.NewModule("env")
			if err != nil {
				t.Fatal(err)
			}
			defer host.Close()
			ft, err := wasmedge.NewFunctionType(nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ft.Close()
			var nested bool
			var reentry error
			h, err := wasmedge.NewFunction(ft, func(cf *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
				if nested {
					return nil, nil
				}
				nested = true
				exec, err := cf.Executor()
				if err != nil {
					return nil, err
				}
				mod, err := cf.Module()
				if err != nil {
					return nil, err
				}
				run, err := mod.FindFunction("run")
				if err != nil {
					return nil, err
				}
				_, reentry = exec.Invoke(run)
				return nil, nil
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := host.AddFunction("h", h); err != nil {
				t.Fatal(err)
			}
			if err := vm.RegisterModule(host); err != nil {
				t.Fatal(err)
			}
			if _, err := vm.RunBytes(wasmHostCallModule(), "run"); err != nil {
				t.Fatalf("run: %v", err)
			}
			if !nested {
				t.Fatal("the host function did not run")
			}
			if mode == wasmedge.RunModeLazyJIT && !errors.Is(reentry, wasmedge.ErrWrongVMWorkflow) {
				t.Fatalf("nested Invoke through the CallFrame's executor = %v, want ErrWrongVMWorkflow", reentry)
			}
			if mode != wasmedge.RunModeLazyJIT && reentry != nil {
				t.Fatalf("nested Invoke through the CallFrame's executor: %v", reentry)
			}
		})
	}
}

// TestLazyJITVMsKeepTheirModulesToThemselves checks that a VM in
// RunModeLazyJIT keeps its modules to itself. The reason is that guest code
// passes functions to the modules that share functions, tables, globals, or
// tags with it. Another executor can then run those functions without the
// gate of the VM.
func TestLazyJITVMsKeepTheirModulesToThemselves(t *testing.T) {
	wasmedge.SetLogOff()
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	refused := func(t *testing.T, op string, err error) {
		t.Helper()
		if !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
			t.Fatalf("%s = %v, want ErrWrongVMWorkflow", op, err)
		}
	}
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeLazyJIT))
	must(t, err)
	defer cfg.Close()
	standalone, err := wasmedge.NewStore()
	must(t, err)
	defer standalone.Close()
	_, err = wasmedge.NewVM(wasmedge.WithConfig(cfg), wasmedge.WithStore(standalone))
	refused(t, "NewVM with WithStore", err)

	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	must(t, err)
	defer vm.Close()
	must(t, vm.RegisterBytes("m", wasmMathModule()))
	store, err := vm.Store()
	must(t, err)
	if _, err := store.FindModule("m"); err != nil {
		t.Fatalf("FindModule in the store of the VM = %v", err)
	}
	// No other VM or Executor uses its store.
	_, err = wasmedge.NewVM(wasmedge.WithStore(store))
	refused(t, "NewVM with the store of the VM", err)
	exec, err := wasmedge.NewExecutor()
	must(t, err)
	defer exec.Close()
	loader, err := wasmedge.NewLoader(nil)
	must(t, err)
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmMathModule())
	must(t, err)
	defer ast.Close()
	validator, err := wasmedge.NewValidator(nil)
	must(t, err)
	defer validator.Close()
	must(t, validator.Validate(ast))
	_, err = exec.Instantiate(store, ast)
	refused(t, "Instantiate in the store of the VM", err)
	_, err = exec.Register(store, ast, "r")
	refused(t, "Register in the store of the VM", err)
	host, err := wasmedge.NewModule("h")
	must(t, err)
	defer host.Close()
	refused(t, "RegisterImport in the store of the VM", exec.RegisterImport(store, host))
	refused(t, "RegisterImportWithAlias in the store of the VM", exec.RegisterImportWithAlias(store, host, "a"))

	// Its modules go to no other store or VM.
	m, err := vm.RegisteredModule("m")
	must(t, err)
	refused(t, "RegisterImport of its module", exec.RegisterImport(standalone, m))
	refused(t, "RegisterImportWithAlias of its module", exec.RegisterImportWithAlias(standalone, m, "a"))
	other, err := wasmedge.NewVM()
	must(t, err)
	defer other.Close()
	refused(t, "RegisterModule of its module in another VM", other.RegisterModule(m))
	refused(t, "RegisterModuleWithAlias of its module in another VM", other.RegisterModuleWithAlias("a", m))

	// It registers its own modules and host modules that cannot hold
	// references. It does not register the modules of other VMs and
	// Executors.
	must(t, vm.RegisterModuleWithAlias("m2", m))
	lib, err := exec.Register(standalone, ast, "lib")
	must(t, err)
	defer lib.Close()
	refused(t, "RegisterModule of a module of an Executor", vm.RegisterModule(lib))
	must(t, other.RegisterBytes("o", wasmMathModule()))
	o, err := other.RegisteredModule("o")
	must(t, err)
	refused(t, "RegisterModule of a module of another VM", vm.RegisterModule(o))
	tableType, err := wasmedge.NewTableType(wasmedge.ValTypeFuncRef(), wasmedge.NewLimits(1))
	must(t, err)
	defer tableType.Close()
	refType, err := wasmedge.NewGlobalType(wasmedge.ValTypeFuncRef(), wasmedge.MutabilityVar)
	must(t, err)
	defer refType.Close()
	i32Type, err := wasmedge.NewGlobalType(wasmedge.ValTypeI32(), wasmedge.MutabilityVar)
	must(t, err)
	defer i32Type.Close()
	add := func(t *testing.T, mod *wasmedge.Module, what string) error {
		t.Helper()
		switch what {
		case "table":
			table, err := wasmedge.NewTable(tableType)
			must(t, err)
			if err := mod.AddTable(what, table); err != nil {
				table.Close()
				return err
			}
		default:
			gt, val := i32Type, wasmedge.I32(0)
			if what == "reference global" {
				gt, val = refType, wasmedge.NullFuncRef()
			}
			global, err := wasmedge.NewGlobal(gt, val)
			must(t, err)
			if err := mod.AddGlobal(what, global); err != nil {
				global.Close()
				return err
			}
		}
		return nil
	}
	for _, what := range []string{"table", "reference global"} {
		holder, err := wasmedge.NewModule("holder")
		must(t, err)
		must(t, add(t, holder, what))
		refused(t, "RegisterModule of a host module with a "+what, vm.RegisterModule(holder))
		holder.Close()
	}
	env, err := wasmedge.NewModule("env")
	must(t, err)
	defer env.Close()
	must(t, vm.RegisterModule(env))
	refused(t, "AddTable to a registered host module", add(t, env, "table"))
	refused(t, "AddGlobal of a reference global to a registered host module", add(t, env, "reference global"))
	must(t, add(t, env, "i32 global"))
	// A host module whose registration fails can still gain a table.
	// Here the registration fails because env took the name.
	twin, err := wasmedge.NewModule("env")
	must(t, err)
	defer twin.Close()
	if err := vm.RegisterModule(twin); !errors.Is(err, wasmedge.ErrModuleNameConflict) {
		t.Fatalf("RegisterModule of a second module named env = %v, want ErrModuleNameConflict", err)
	}
	must(t, add(t, twin, "table"))

	// A standalone host function gets its functions as arguments
	// only through the VM's executor.
	sum, err := m.FindFunction("add")
	must(t, err)
	ref, err := wasmedge.FuncRefVal(sum)
	must(t, err)
	refs := []wasmedge.ValType{wasmedge.ValTypeFuncRef()}
	identityType, err := wasmedge.NewFunctionType(refs, refs)
	must(t, err)
	defer identityType.Close()
	identity, err := wasmedge.NewFunction(identityType, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		return args, nil
	}, 0)
	must(t, err)
	defer identity.Close()
	_, err = exec.Invoke(identity, ref)
	refused(t, "Invoke of a host function with its function through another executor", err)
	_, err = exec.AsyncInvoke(identity, ref)
	refused(t, "AsyncInvoke of a host function with its function through another executor", err)
	vmExec, err := vm.Executor()
	must(t, err)
	if _, err := vmExec.Invoke(identity, ref); err != nil {
		t.Fatalf("Invoke of a host function with its function through its executor = %v", err)
	}
}

// TestCallFrameFunctionsOfStatisticsCode checks a callback of code that a VM
// compiled to update statistics. The callback finds such code through its
// CallFrame. An executor without statistics can also run that code.
func TestCallFrameFunctionsOfStatisticsCode(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeJIT), wasmedge.WithInstructionCounting(true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	plain, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	var entered atomic.Bool
	var plainErr, nestedErr error
	vm := newHostLoopVM(t, cfg, func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		if !entered.CompareAndSwap(false, true) {
			return nil, nil
		}
		mod, err := frame.Module()
		if err != nil {
			return nil, err
		}
		run, err := mod.FindFunction("run")
		if err != nil {
			return nil, err
		}
		_, plainErr = plain.Invoke(run)
		nested, err := frame.Executor()
		if err != nil {
			return nil, err
		}
		_, nestedErr = nested.Invoke(run)
		return nil, nil
	})
	if _, err := vm.RunBytes(wasmHostCallModule(), "run"); err != nil {
		t.Fatal(err)
	}
	if plainErr != nil {
		t.Fatalf("Invoke of a CallFrame function through an executor without statistics = %v", plainErr)
	}
	if nestedErr != nil {
		t.Fatalf("Invoke of a CallFrame function through the frame's executor = %v", nestedErr)
	}
}

// TestStatisticsCodeRunsOnEveryExecutor checks the code that a VM compiles to
// count instructions and measure cost. That code updates the statistics of
// the executor that runs it. An executor without statistics can also run it.
// For this reason, such a VM shares its modules like other VMs.
func TestStatisticsCodeRunsOnEveryExecutor(t *testing.T) {
	wasmedge.SetLogOff()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeJIT), wasmedge.WithCostMeasuring(true), wasmedge.WithInstructionCounting(true))
	must(err)
	defer cfg.Close()
	store, err := wasmedge.NewStore()
	must(err)
	defer store.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg), wasmedge.WithStore(store))
	must(err)
	defer vm.Close()
	_, err = vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2))
	must(err)
	active, err := vm.ActiveModule()
	must(err)
	add, err := active.FindFunction("add")
	must(err)

	plain, err := wasmedge.NewExecutor()
	must(err)
	defer plain.Close()
	stat, err := wasmedge.NewStatistics()
	must(err)
	defer stat.Close()
	counting, err := wasmedge.NewConfig(wasmedge.WithInstructionCounting(true))
	must(err)
	defer counting.Close()
	withStats, err := wasmedge.NewExecutor(wasmedge.WithExecutorConfig(counting), wasmedge.WithStatistics(stat))
	must(err)
	defer withStats.Close()
	vmExec, err := vm.Executor()
	must(err)
	for name, exec := range map[string]*wasmedge.Executor{"the VM's": vmExec, "one with statistics": withStats, "one without statistics": plain} {
		if got, err := exec.Invoke(add, wasmedge.I32(1), wasmedge.I32(2)); err != nil || got[0].MustGet[int32]() != 3 {
			t.Fatalf("Invoke through %s executor = %v, %v; want 3", name, got, err)
		}
	}
	if n, err := stat.InstrCount(); err != nil || n == 0 {
		t.Fatalf("instructions counted by the executor's statistics = %d, %v", n, err)
	}

	// Another VM, which has no statistics, runs a module of the VM.
	must(vm.RegisterBytes("m", wasmMathModule()))
	m, err := vm.RegisteredModule("m")
	must(err)
	other, err := wasmedge.NewVM()
	must(err)
	defer other.Close()
	must(other.RegisterModule(m))
	if got, err := other.ExecuteRegistered("m", "add", wasmedge.I32(3), wasmedge.I32(4)); err != nil || got[0].MustGet[int32]() != 7 {
		t.Fatalf("add(3, 4) in a VM without statistics = %v, %v; want 7", got, err)
	}
}

// TestStatisticsAOTCodeRunsWithoutStatistics checks AOT code that a Compiler
// compiled to count instructions and measure cost. A VM without these
// settings can run it.
func TestStatisticsAOTCodeRunsWithoutStatistics(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(
		wasmedge.WithCompilerOutputFormat(wasmedge.CompilerOutputWasm),
		wasmedge.WithInstructionCounting(true),
		wasmedge.WithCostMeasuring(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	compiler, err := wasmedge.NewCompiler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer compiler.Close()
	path := filepath.Join(t.TempDir(), "math.wasm")
	if err := compiler.CompileBytes(wasmMathModule(), path); err != nil {
		t.Fatal(err)
	}
	aot, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeAOT))
	if err != nil {
		t.Fatal(err)
	}
	defer aot.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(aot))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if got, err := vm.RunFile(path, "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil || got[0].MustGet[int32]() != 3 {
		t.Fatalf("add(1, 2) = %v, %v; want 3", got, err)
	}
}

// goexitIsError calls runtime.Goexit when the binding classifies it.
type goexitIsError struct{}

func (goexitIsError) Error() string { return "goexit in Is" }
func (goexitIsError) Is(error) bool { runtime.Goexit(); return false }

// TestGoexitInCallbacksEndsTheProcess checks that runtime.Goexit in a host
// function or hook, for example through t.Fatal, ends the process with a
// message that gives the reason. This is also true for the methods of the
// error that a host function returns, which the binding runs on the callback
// thread. If the process does not end, the Goexit unwinds through the native
// frames of WasmEdge.
//
// The child process makes the call on a goroutine of its own. The testing
// package does not report the end of that goroutine.
func TestGoexitInCallbacksEndsTheProcess(t *testing.T) {
	if kind := os.Getenv("WASMEDGE_GO_GOEXIT_CHILD"); kind != "" {
		wasmedge.SetLogOff()
		host := func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			switch kind {
			case "host":
				runtime.Goexit()
			case "host-error":
				return nil, goexitIsError{}
			}
			return nil, nil
		}
		vm := newHostLoopVM(t, nil, host)
		if kind == "hook" {
			exec, err := vm.Executor()
			if err != nil {
				t.Fatal(err)
			}
			if err := exec.SetPreHostHook(runtime.Goexit); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			vm.RunBytes(wasmHostCallModule(), "run")
		}()
		<-done
		fmt.Println("RETURNED")
		return
	}
	for kind, want := range map[string]string{"host": "a host function", "host-error": "a host function", "hook": "an executor hook"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestGoexitInCallbacksEndsTheProcess$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_GOEXIT_CHILD="+kind)
		out, err := cmd.CombinedOutput()
		if err == nil || strings.Contains(string(out), "RETURNED") || !strings.Contains(string(out), "wasmedge: "+want+" called runtime.Goexit") {
			t.Fatalf("%s child process: %v\n%s", kind, err, out)
		}
	}
}

// TestCostTableChangesDuringACompiledCall checks SetCostTable during a
// compiled call. Compiled code reads the cost table that it found when its
// call started, so SetCostTable changes that table in place. If native code
// gets a table of another length, longer or shorter, it moves or shortens the
// table that the compiled code reads.
func TestCostTableChangesDuringACompiledCall(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeJIT), wasmedge.WithCostMeasuring(true), wasmedge.WithInstructionCounting(true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	var stats *wasmedge.Statistics
	table := make([]uint64, 1<<20)
	for i := range table {
		table[i] = 1000
	}
	var setErr error
	vm := newHostLoopVM(t, cfg, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		setErr = errors.Join(stats.SetCostTable(table[:1000]), stats.SetCostTable(table))
		return nil, nil
	})
	// h_then_spin(n i64) i64 calls env.h, then counts n down to 0.
	imp := append(encodeName("env"), encodeName("h")...)
	imp = append(imp, 0x00, 0x00)
	module := assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil), encodeFuncType([]byte{wtI64}, []byte{wtI64})})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{1, 1}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("h_then_spin"), 0x00, 1)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil,
			0x10, 0x00, // call h
			0x02, 0x40, 0x03, 0x40, // block loop
			0x20, 0x00, 0x50, 0x0d, 0x01, // local.get 0, i64.eqz, br_if 1
			0x20, 0x00, 0x42, 0x01, 0x7d, 0x21, 0x00, // n = n - 1
			0x0c, 0x00, 0x0b, 0x0b, // br 0, end, end
			0x20, 0x00, // local.get 0
		)})),
	)
	if err := vm.LoadBytes(module); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	if stats, err = vm.Statistics(); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.Execute("h_then_spin", wasmedge.I64(100_000)); err != nil || setErr != nil {
		t.Fatalf("h_then_spin = %v, SetCostTable = %v", err, setErr)
	}
	instrs, err := stats.InstrCount()
	if err != nil {
		t.Fatal(err)
	}
	// Nearly every instruction runs after the host call.
	if cost, err := stats.TotalCost(); err != nil || cost < 900*instrs {
		t.Fatalf("total cost of %d instructions = %d, %v; want about 1000 each", instrs, cost, err)
	}
}

// TestCostLimitStopsARunningInterpretedCall checks that the metering changes
// do not wait for the calls that run. In the test, a watchdog lowers the cost
// limit to stop an interpreted call that loops forever. Also, a host callback
// changes the metering of its own call.
func TestCostLimitStopsARunningInterpretedCall(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeInterpreter), wasmedge.WithCostMeasuring(true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	var stats *wasmedge.Statistics
	table := make([]uint64, 1<<16)
	for i := range table {
		table[i] = 1
	}
	entered := make(chan error, 1)
	vm := newHostLoopVM(t, cfg, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		entered <- errors.Join(stats.SetCostTable(table), stats.SetCostLimit(^uint64(0)))
		return nil, nil
	})
	// h_then_loop calls env.h, then loops forever.
	imp := append(encodeName("env"), encodeName("h")...)
	imp = append(imp, 0x00, 0x00)
	module := assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("h_then_loop"), 0x00, 1)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil,
			0x10, 0x00, // call h
			0x03, 0x40, 0x0c, 0x00, 0x0b, // loop, br 0, end
		)})),
	)
	if err := vm.LoadBytes(module); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	if stats, err = vm.Statistics(); err != nil {
		t.Fatal(err)
	}
	if err := stats.SetCostLimit(1 << 40); err != nil {
		t.Fatal(err)
	}
	call, err := vm.AsyncExecute("h_then_loop")
	if err != nil {
		t.Fatal(err)
	}
	defer call.Close()
	// Stop the loop if the test fails.
	defer call.Cancel()
	if err := <-entered; err != nil {
		t.Fatalf("metering change in a callback of the call = %v", err)
	}
	set := make(chan error, 1)
	go func() { set <- stats.SetCostLimit(1) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	select {
	case err := <-set:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("SetCostLimit waited for the running call")
	}
	if _, err := call.WaitContext(ctx); !errors.Is(err, wasmedge.ErrCostLimitExceeded) {
		t.Fatalf("looping call after SetCostLimit(1) = %v, want ErrCostLimitExceeded", err)
	}
}

// holderModule exports these functions:
//   - f, which returns k
//   - set, which keeps its funcref argument in slot 0 of the table t
//   - callt, which calls that slot
func holderModule(k byte) []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtI32}), encodeFuncType([]byte{wtFuncRef}, nil)})),
		encodeSection(3, encodeVec([][]byte{{0}, {1}, {0}})),
		encodeSection(4, encodeVec([][]byte{{wtFuncRef, 0x00, 1}})),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("f"), 0x00, 0),
			append(encodeName("set"), 0x00, 1),
			append(encodeName("callt"), 0x00, 2),
			append(encodeName("t"), 0x01, 0),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x41, k),
			encodeCodeBody(nil, 0x41, 0, 0x20, 0, 0x26, 0),
			encodeCodeBody(nil, 0x41, 0, 0x11, 0, 0),
		})),
	)
}

// TestVMReplacesItsModuleThatAnotherVMUnregistered checks two VMs, x and y,
// that share a store. The Cleanup or DeleteRegisteredModule of y unregisters
// the module that x registered under "m". x still owns that module. A new
// module that x registers under "m" replaces the old one.
//
// The new module does not share the views of the old one. A module that
// shares them accepts references to the old one. Also, x does not leave the
// old module for native code to delete in place of the new one.
func TestVMReplacesItsModuleThatAnotherVMUnregistered(t *testing.T) {
	wasmedge.SetLogOff()
	callt := append(append(encodeName("m"), encodeName("callt")...), 0x00, 0x00)
	importer := assembleModule( // run calls m.callt
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtI32})})),
		encodeSection(2, encodeVec([][]byte{callt})),
		encodeSection(3, encodeVec([][]byte{{0}})),
		encodeSection(7, encodeVec([][]byte{append(encodeName("run"), 0x00, 1)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x10, 0)})),
	)
	for _, how := range []string{"Cleanup", "DeleteRegisteredModule", "re-register the old module"} {
		t.Run(how, func(t *testing.T) {
			store, err := wasmedge.NewStore()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			x, err := wasmedge.NewVM(wasmedge.WithStore(store))
			if err != nil {
				t.Fatal(err)
			}
			defer x.Close()
			y, err := wasmedge.NewVM(wasmedge.WithStore(store))
			if err != nil {
				t.Fatal(err)
			}
			defer y.Close()
			if err := x.RegisterBytes("m", holderModule(11)); err != nil {
				t.Fatal(err)
			}
			old, err := x.RegisteredModule("m")
			if err != nil {
				t.Fatal(err)
			}
			oldF, err := old.FindFunction("f")
			if err != nil {
				t.Fatal(err)
			}
			oldRef, err := wasmedge.FuncRefVal(oldF)
			if err != nil {
				t.Fatal(err)
			}
			if how == "DeleteRegisteredModule" {
				err = y.DeleteRegisteredModule("m")
			} else {
				err = y.Cleanup()
			}
			if err != nil {
				t.Fatal(err)
			}
			if how == "re-register the old module" {
				if err := x.RegisterModule(old); err != nil {
					t.Fatal(err)
				}
				if got, err := x.ExecuteRegistered("m", "f"); err != nil || got[0].MustGet[int32]() != 11 {
					t.Fatalf("f of the module registered again = %v, %v", got, err)
				}
				return
			}
			if err := x.RegisterBytes("m", holderModule(22)); err != nil {
				t.Fatal(err)
			}
			if _, err := x.ExecuteRegistered("m", "set", oldRef); !errors.Is(err, wasmedge.ErrClosed) {
				t.Fatalf("set of the new module with a reference to the old one = %v, want ErrClosed", err)
			}
			mod, err := x.RegisteredModule("m")
			if err != nil {
				t.Fatal(err)
			}
			f, err := mod.FindFunction("f")
			if err != nil {
				t.Fatal(err)
			}
			ref, err := wasmedge.FuncRefVal(f)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := x.ExecuteRegistered("m", "set", ref); err != nil {
				t.Fatal(err)
			}

			exec, err := wasmedge.NewExecutor()
			if err != nil {
				t.Fatal(err)
			}
			defer exec.Close()
			loader, err := wasmedge.NewLoader(nil)
			if err != nil {
				t.Fatal(err)
			}
			defer loader.Close()
			ast, err := loader.ParseBytes(importer)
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
			z, err := exec.Instantiate(store, ast)
			if err != nil {
				t.Fatal(err)
			}
			defer z.Close()
			run, err := z.FindFunction("run")
			if err != nil {
				t.Fatal(err)
			}
			if err := x.DeleteRegisteredModule("m"); err != nil {
				t.Fatal(err)
			}
			if got, err := exec.Invoke(run); err != nil || got[0].MustGet[int32]() != 22 {
				t.Fatalf("run through the deleted module = %v, %v", got, err)
			}
		})
	}
}

// TestFailedRegistrationKeepsTheModuleThatAnotherVMUnregistered checks two VMs,
// x and y, that share a store. y unregistered the module that x registered
// under "m". Other code can still use that module through a view or through
// another name. For this reason, x keeps the module until x registers another
// module under "m". A registration that fails changes nothing.
func TestFailedRegistrationKeepsTheModuleThatAnotherVMUnregistered(t *testing.T) {
	wasmedge.SetLogOff()
	importer := func(mod string) []byte { // run calls mod.f
		f := append(append(encodeName(mod), encodeName("f")...), 0x00, 0x00)
		return assembleModule(
			encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtI32})})),
			encodeSection(2, encodeVec([][]byte{f})),
			encodeSection(3, encodeVec([][]byte{{0}})),
			encodeSection(7, encodeVec([][]byte{append(encodeName("run"), 0x00, 1)})),
			encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x10, 0)})),
		)
	}
	missing := filepath.Join(t.TempDir(), "missing.wasm")
	for how, register := range map[string]func(x *wasmedge.VM) error{
		"malformed bytes":   func(x *wasmedge.VM) error { return x.RegisterBytes("m", []byte("not wasm")) },
		"missing file":      func(x *wasmedge.VM) error { return x.RegisterFile("m", missing) },
		"unknown import":    func(x *wasmedge.VM) error { return x.RegisterBytes("m", importer("nothing")) },
		"trapping start":    func(x *wasmedge.VM) error { return x.RegisterBytes("m", wasmTrapStartModule()) },
		"terminating start": func(x *wasmedge.VM) error { return x.RegisterBytes("m", wasmStartModule()) },
		"invalid AST": func(x *wasmedge.VM) error {
			loader, err := x.Loader()
			if err != nil {
				return err
			}
			ast, err := loader.ParseBytes(wasmInvalidModule())
			if err != nil {
				return nil // The caller expects an error of the registration.
			}
			defer ast.Close()
			return x.RegisterAST("m", ast)
		},
	} {
		for _, inCallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/in a callback=%t", how, inCallback), func(t *testing.T) {
				store, err := wasmedge.NewStore()
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				x, err := wasmedge.NewVM(wasmedge.WithStore(store))
				if err != nil {
					t.Fatal(err)
				}
				defer x.Close()
				y, err := wasmedge.NewVM(wasmedge.WithStore(store))
				if err != nil {
					t.Fatal(err)
				}
				defer y.Close()
				if err := x.RegisterModule(newStartHost(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
					return nil, wasmedge.ErrTerminate
				})); err != nil {
					t.Fatal(err)
				}
				if err := x.RegisterBytes("m", holderModule(11)); err != nil {
					t.Fatal(err)
				}
				// If the process loaded plugins, their modules are here too.
				before, err := store.ModuleNames()
				if err != nil {
					t.Fatal(err)
				}
				old, err := x.RegisteredModule("m")
				if err != nil {
					t.Fatal(err)
				}
				if err := y.RegisterModuleWithAlias("kept", old); err != nil {
					t.Fatal(err)
				}
				if err := y.DeleteRegisteredModule("m"); err != nil {
					t.Fatal(err)
				}
				// do runs a registration of x, in a host callback of an
				// unrelated VM if inCallback.
				do := func(register func(x *wasmedge.VM) error) (err error) {
					if !inCallback {
						return register(x)
					}
					caller := hostCallVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
						err = register(x)
						return nil, nil
					})
					if _, err := caller.Execute("run"); err != nil {
						t.Fatal(err)
					}
					return err
				}

				if err := do(register); err == nil {
					t.Fatal("the registration did not fail")
				}
				if _, err := old.FindFunction("f"); err != nil {
					t.Fatalf("the view of the old module after the registration that failed: %v", err)
				}
				if got, err := y.ExecuteRegistered("kept", "f"); err != nil || got[0].MustGet[int32]() != 11 {
					t.Fatalf("the old module under its other name = %v, %v", got, err)
				}

				// The module that replaces the old one can import from it.
				if err := do(func(x *wasmedge.VM) error { return x.RegisterBytes("m", importer("kept")) }); err != nil {
					t.Fatal(err)
				}
				if got, err := x.ExecuteRegistered("m", "run"); err != nil || got[0].MustGet[int32]() != 11 {
					t.Fatalf("run of the new module = %v, %v", got, err)
				}
				if _, err := old.FindFunction("f"); !errors.Is(err, wasmedge.ErrClosed) {
					t.Fatalf("the view of the replaced module: %v, want ErrClosed", err)
				}
				replacement, err := x.RegisteredModule("m")
				if err != nil {
					t.Fatal(err)
				}
				if names, err := store.ModuleNames(); err != nil || !slices.Equal(names, before) {
					t.Fatalf("names after the replacement = %v, %v, want %v", names, err, before)
				}
				if err := do(func(x *wasmedge.VM) error { return x.DeleteRegisteredModule("m") }); err != nil {
					t.Fatal(err)
				}
				if _, err := replacement.FindFunction("run"); !errors.Is(err, wasmedge.ErrClosed) {
					t.Fatalf("the view of the deleted module: %v, want ErrClosed", err)
				}
				after := slices.DeleteFunc(before, func(name string) bool { return name == "m" })
				if names, err := store.ModuleNames(); err != nil || !slices.Equal(names, after) {
					t.Fatalf("names after the deletion = %v, %v, want %v", names, err, after)
				}
			})
		}
	}
}

// TestContextMethodsStopWaitingOnceTheContextIsDone checks that a method that
// takes a context ends these waits when the context is done:
//   - the wait for another instantiation in the store
//   - the wait for a VM that clears the registrations of the store
//   - the wait for the leases on the active module that a run replaces
func TestContextMethodsStopWaitingOnceTheContextIsDone(t *testing.T) {
	wasmedge.SetLogOff()
	const deadline = 100 * time.Millisecond
	// expect calls call until call waits. While call returns nil, it does not
	// wait yet. Then expect checks that call waits no longer than its
	// context.
	expect := func(t *testing.T, call func(context.Context) error) {
		t.Helper()
		for {
			ctx, cancel := context.WithTimeout(context.Background(), deadline)
			start := time.Now()
			err := call(ctx)
			took := time.Since(start)
			cancel()
			if err == nil {
				time.Sleep(time.Millisecond) // lets the operation that it waits for begin
				continue
			}
			if !errors.Is(err, context.DeadlineExceeded) || took > 2*time.Second {
				t.Fatalf("call = %v after %v, want DeadlineExceeded after %v", err, took, deadline)
			}
			return
		}
	}
	// blocker returns these values:
	//   - fn, a function with params that blocks until release
	//   - entered, a channel that receives a value when fn runs
	//   - release, which a timer calls if the test does not
	blocker := func(t *testing.T, params []wasmedge.ValType) (fn *wasmedge.Function, entered chan struct{}, release func()) {
		t.Helper()
		ft, err := wasmedge.NewFunctionType(params, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ft.Close()
		entered, released := make(chan struct{}, 1), make(chan struct{})
		var once sync.Once
		release = func() { once.Do(func() { close(released) }) }
		time.AfterFunc(10*time.Second, release)
		fn, err = wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-released
			return nil, nil
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return fn, entered, release
	}
	sharedVMs := func(t *testing.T) (a, b *wasmedge.VM, closeAll func()) {
		t.Helper()
		store, err := wasmedge.NewStore()
		if err != nil {
			t.Fatal(err)
		}
		if a, err = wasmedge.NewVM(wasmedge.WithStore(store)); err != nil {
			t.Fatal(err)
		}
		if b, err = wasmedge.NewVM(wasmedge.WithStore(store)); err != nil {
			t.Fatal(err)
		}
		return a, b, func() {
			a.Close()
			b.Close()
			store.Close()
		}
	}
	// funcRefOf returns a reference to the function answer of mod. A call
	// that passes the reference holds a lease on mod.
	funcRefOf := func(t *testing.T, mod *wasmedge.Module) wasmedge.Value {
		t.Helper()
		answer, err := mod.FindFunction("answer")
		if err != nil {
			t.Fatal(err)
		}
		ref, err := wasmedge.FuncRefVal(answer)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}

	t.Run("another instantiation", func(t *testing.T) {
		a, b, closeAll := sharedVMs(t)
		defer closeAll()
		start, entered, release := blocker(t, nil)
		defer start.Close()
		env, err := wasmedge.NewModule("env")
		if err != nil {
			t.Fatal(err)
		}
		defer env.Close()
		if err := env.AddFunction("start", start); err != nil {
			t.Fatal(err)
		}
		if err := b.RegisterModule(env); err != nil {
			t.Fatal(err)
		}
		instantiated := make(chan error, 1)
		go func() {
			err := b.LoadBytes(wasmStartModule())
			if err == nil {
				err = b.Validate()
			}
			if err == nil {
				err = b.Instantiate()
			}
			instantiated <- err
		}()
		<-entered
		expect(t, func(ctx context.Context) error {
			_, err := a.RunBytesContext(ctx, wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2))
			return err
		})
		release()
		if err := <-instantiated; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a clearing", func(t *testing.T) {
		a, b, closeAll := sharedVMs(t)
		defer closeAll()
		if err := b.RegisterBytes("refs", wasmFuncRefModule()); err != nil {
			t.Fatal(err)
		}
		mod, err := b.RegisteredModule("refs")
		if err != nil {
			t.Fatal(err)
		}
		holder, entered, release := blocker(t, []wasmedge.ValType{wasmedge.ValTypeFuncRef()})
		defer holder.Close()
		exec, err := wasmedge.NewExecutor()
		if err != nil {
			t.Fatal(err)
		}
		defer exec.Close()
		invoked := make(chan error, 1)
		go func() { // holds a lease on the module of answer
			_, err := exec.Invoke(holder, funcRefOf(t, mod))
			invoked <- err
		}()
		<-entered
		cleaned := make(chan error, 1)
		go func() { // waits for that lease, once no call holds the name
			for {
				err := b.Cleanup()
				if !errors.Is(err, wasmedge.ErrResourceInUse) {
					cleaned <- err
					return
				}
			}
		}()
		expect(t, func(ctx context.Context) error {
			_, err := a.ExecuteRegisteredContext(ctx, "refs", "answer")
			return err
		})
		release()
		if err := <-invoked; err != nil {
			t.Fatal(err)
		}
		if err := <-cleaned; err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a lease on the active module", func(t *testing.T) {
		vm, err := wasmedge.NewVM()
		if err != nil {
			t.Fatal(err)
		}
		defer vm.Close()
		if _, err := vm.RunBytes(wasmFuncRefModule(), "answer"); err != nil {
			t.Fatal(err)
		}
		active, err := vm.ActiveModule()
		if err != nil {
			t.Fatal(err)
		}
		ref := funcRefOf(t, active)
		holder, entered, release := blocker(t, []wasmedge.ValType{wasmedge.ValTypeFuncRef()})
		defer holder.Close()
		exec, err := wasmedge.NewExecutor()
		if err != nil {
			t.Fatal(err)
		}
		defer exec.Close()
		invoked := make(chan error, 1)
		go func() { // holds a lease on the active module
			_, err := exec.Invoke(holder, ref)
			invoked <- err
		}()
		<-entered
		expect(t, func(ctx context.Context) error {
			_, err := vm.RunBytesContext(ctx, wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2))
			return err
		})
		release()
		if err := <-invoked; err != nil {
			t.Fatal(err)
		}
		if _, err := ref.FuncRef(); err != nil {
			t.Fatalf("the run replaced the active module after its context was done: %v", err)
		}
	})
}

// TestCallbacksDoNotWaitForTheGateOfAnotherVM checks two VMs whose host
// functions call into each other. A callback does not wait for the gate of
// the other VM while a writer holds that gate. It returns ErrWrongVMWorkflow
// instead. Here the writer is a call with a context or a call in
// RunModeLazyJIT. If the callback waits, the wait never ends. Each writer
// waits for its callback, which waits for the other writer.
func TestCallbacksDoNotWaitForTheGateOfAnotherVM(t *testing.T) {
	wasmedge.SetLogOff()
	hostCall := append(append(encodeName("env"), encodeName("h")...), 0x00, 0x00)
	module := assembleModule( // run calls env.h, and noop does nothing
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(2, encodeVec([][]byte{hostCall})),
		encodeSection(3, encodeVec([][]byte{{0}, {0}})),
		encodeSection(7, encodeVec([][]byte{append(encodeName("run"), 0x00, 1), append(encodeName("noop"), 0x00, 2)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x10, 0x00), encodeCodeBody(nil)})),
	)
	for name, tc := range map[string]struct {
		mode wasmedge.RunMode
		run  func(*wasmedge.VM) error
	}{
		"calls with a context": {wasmedge.RunModeInterpreter, func(vm *wasmedge.VM) error {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			_, err := vm.ExecuteContext(ctx, "run")
			return err
		}},
		"calls in RunModeLazyJIT": {wasmedge.RunModeLazyJIT, func(vm *wasmedge.VM) error {
			_, err := vm.Execute("run")
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(tc.mode))
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			ft, err := wasmedge.NewFunctionType(nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ft.Close()
			var vms [2]*wasmedge.VM
			var inner [2]error
			var entered sync.WaitGroup
			entered.Add(2)
			for i := range vms {
				// h calls the other VM once both calls hold their gates.
				h, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
					entered.Done()
					entered.Wait()
					_, inner[i] = vms[1-i].Execute("noop")
					return nil, nil
				}, 0)
				if err != nil {
					t.Fatal(err)
				}
				env, err := wasmedge.NewModule("env")
				if err != nil {
					t.Fatal(err)
				}
				if err := env.AddFunction("h", h); err != nil {
					t.Fatal(err)
				}
				if vms[i], err = wasmedge.NewVM(wasmedge.WithConfig(cfg)); err != nil {
					t.Fatal(err)
				}
				defer vms[i].Close()
				defer env.Close()
				if err := vms[i].RegisterModule(env); err != nil {
					t.Fatal(err)
				}
				if err := vms[i].LoadBytes(module); err != nil {
					t.Fatal(err)
				}
				if err := vms[i].Validate(); err != nil {
					t.Fatal(err)
				}
				if err := vms[i].Instantiate(); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 2)
			for _, vm := range vms {
				go func() { done <- tc.run(vm) }()
			}
			for range vms {
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("the calls of two VMs whose callbacks call each other hang")
				}
			}
			// The first callback finds the other gate held. When it returns,
			// the second callback can take the gate.
			if !errors.Is(inner[0], wasmedge.ErrWrongVMWorkflow) && !errors.Is(inner[1], wasmedge.ErrWrongVMWorkflow) {
				t.Errorf("callbacks calling the other VM = %v, %v; want ErrWrongVMWorkflow for one", inner[0], inner[1])
			}
			for i, err := range inner {
				if err != nil && !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
					t.Errorf("callback %d calling the other VM = %v", i, err)
				}
			}
		})
	}
}

// hostCallVM makes a VM whose active module exports "run", which calls h.
func hostCallVM(t *testing.T, h wasmedge.HostFunc, opts ...wasmedge.VMOption) *wasmedge.VM {
	t.Helper()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, h, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { env.Close() })
	if err := env.AddFunction("h", fn); err != nil {
		t.Fatal(err)
	}
	vm, err := wasmedge.NewVM(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vm.Close() })
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	if err := vm.LoadBytes(wasmHostCallModule()); err != nil {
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

// TestCallbacksDoNotWaitForTheRegistrationsOfAnotherVM checks host callbacks
// that use another VM. Native code registers or unregisters a module in a VM
// only while no call of the VM runs. It reads the metadata of the VM only
// while it registers no module. A host callback does not wait for either
// condition. It gets ErrWrongVMWorkflow instead.
func TestCallbacksDoNotWaitForTheRegistrationsOfAnotherVM(t *testing.T) {
	wasmedge.SetLogOff()
	t.Run("registrations into a VM whose call runs", func(t *testing.T) {
		var vms [2]*wasmedge.VM
		var errs [2][2]error
		var entered, tried sync.WaitGroup
		entered.Add(2)
		tried.Add(2)
		for i := range vms {
			vms[i] = hostCallVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				// Both calls run while the callbacks register.
				entered.Done()
				entered.Wait()
				defer tried.Wait()
				defer tried.Done()
				mod, err := wasmedge.NewModule(fmt.Sprintf("from%d", i))
				if err != nil {
					return nil, err
				}
				if errs[i][0] = vms[1-i].RegisterModule(mod); errs[i][0] != nil {
					mod.Close()
				}
				errs[i][1] = vms[1-i].RegisterBytes(fmt.Sprintf("bytes%d", i), wasmMathModule())
				return nil, nil
			})
		}
		done := make(chan error, 2)
		for _, vm := range vms {
			go func() { _, err := vm.Execute("run"); done <- err }()
		}
		for range vms {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the calls of two VMs whose callbacks register modules in each other hang")
			}
		}
		for i := range errs {
			for j, err := range errs[i] {
				if !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
					t.Errorf("registration %d of callback %d in the other VM = %v, want ErrWrongVMWorkflow", j, i, err)
				}
			}
		}
	})
	t.Run("metadata of a VM that registers a module", func(t *testing.T) {
		inStart, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		registering := hostCallVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			once.Do(func() {
				close(inStart)
				<-release
			})
			return nil, wasmedge.ErrTerminate
		})
		unblock := sync.OnceFunc(func() { close(release) })
		var readErr error
		reader := hostCallVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			_, readErr = registering.FunctionType("run")
			unblock()
			return nil, nil
		})
		registered := make(chan error, 1)
		// The start function of the module calls env.h.
		go func() { registered <- registering.RegisterBytes("s", wasmHostLoopStartModule()) }()
		<-inStart
		var waited atomic.Bool
		timer := time.AfterFunc(10*time.Second, func() {
			waited.Store(true)
			unblock()
		})
		defer timer.Stop()
		if _, err := reader.Execute("run"); err != nil {
			t.Fatal(err)
		}
		if waited.Load() {
			t.Fatal("the callback waited for the registration of another VM")
		}
		if !errors.Is(readErr, wasmedge.ErrWrongVMWorkflow) {
			t.Errorf("FunctionType of a VM that registers a module = %v, want ErrWrongVMWorkflow", readErr)
		}
		if err := <-registered; !errors.Is(err, wasmedge.ErrTerminate) {
			t.Errorf("RegisterBytes = %v, want ErrTerminate", err)
		}
	})
}

// TestReplacingAnUnregisteredModuleDoesNotHoldUpOtherVMs checks a VM that
// registers a module under the name of its own module. Another VM
// unregistered that module from their store. The VM then deletes the old
// module too. Meanwhile, the VM holds nothing that unrelated VMs and modules
// need for their creation and deletion. This is also true while it waits for
// a call of the VM to end.
func TestReplacingAnUnregisteredModuleDoesNotHoldUpOtherVMs(t *testing.T) {
	wasmedge.SetLogOff()
	entered, proceed := make(chan struct{}), make(chan struct{})
	owner := hostCallVM(t, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		close(entered)
		<-proceed
		return nil, nil
	})
	store, err := owner.Store()
	if err != nil {
		t.Fatal(err)
	}
	other, err := wasmedge.NewVM(wasmedge.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := owner.RegisterBytes("m", wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	if err := other.DeleteRegisteredModule("m"); err != nil {
		t.Fatal(err)
	}
	called := make(chan error, 1)
	go func() { _, err := owner.Execute("run"); called <- err }()
	<-entered
	registered := make(chan error, 1)
	go func() { registered <- owner.RegisterBytes("m", wasmMathModule()) }()
	time.Sleep(100 * time.Millisecond) // until the registration waits
	unrelated := make(chan error, 1)
	go func() {
		vm, err := wasmedge.NewVM()
		if err == nil {
			err = vm.Close()
		}
		unrelated <- err
	}()
	select {
	case err := <-unrelated:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("an unrelated VM could not close while a registration waited for a call")
	}
	close(proceed)
	if err := <-called; err != nil {
		t.Fatal(err)
	}
	if err := <-registered; err != nil {
		t.Fatal(err)
	}
}

// TestFailedCallsOfCallbacksLeaveNoStackTrace checks a host callback that runs
// guest code of its own, which fails, and then deletes its module. WasmEdge
// 0.19.0 records the stack trace of that failure for the thread, with pointers
// to the module. If the caller of the callback then fails without a trace of
// its own, WasmEdge reads the recorded trace again and uses these pointers.
// The child process checks, because this ends the process.
func TestFailedCallsOfCallbacksLeaveNoStackTrace(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_STACK_TRACE_CHILD") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFailedCallsOfCallbacksLeaveNoStackTrace$", "-test.count=1", "-test.v")
		// On Linux, glibc fills freed memory with this pattern. If not, the use
		// of a deleted module can have no effect.
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_STACK_TRACE_CHILD=1", "MALLOC_PERTURB_=85")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out)
		}
		return
	}
	wasmedge.SetLogOff()
	runVM := func() error {
		vm, err := wasmedge.NewVM()
		if err != nil {
			return err
		}
		defer vm.Close()
		if _, err := vm.RunBytes(wasmNestedTrapStartModule(), "run"); !errors.Is(err, wasmedge.ErrUnreachable) {
			return fmt.Errorf("RunBytes in the callback = %w, want ErrUnreachable", err)
		}
		return nil
	}
	path := filepath.Join(t.TempDir(), "trap.wasm")
	if err := os.WriteFile(path, wasmNestedTrapStartModule(), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI := func() error {
		if code, err := wasmedge.RunToolCLI([]string{"wasmedge", path}); code == 0 || err != nil {
			return fmt.Errorf("RunToolCLI in the callback = %d, %w, want a failure of the program", code, err)
		}
		return nil
	}
	errCallback := errors.New("the callback fails")
	// These callers of the callback fail without a stack trace of their own.
	atCostLimit := func(t *testing.T, nested func() error) {
		cfg, err := wasmedge.NewConfig(wasmedge.WithCostMeasuring(true))
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		vm := newHostLoopVM(t, cfg, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
			return nil, nested()
		})
		stats, err := vm.Statistics()
		if err != nil {
			t.Fatal(err)
		}
		if err := stats.SetCostLimit(10); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.RunBytes(wasmHostLoopModule(), "run"); !errors.Is(err, wasmedge.ErrCostLimitExceeded) {
			t.Fatalf("RunBytes = %v, want ErrCostLimitExceeded", err)
		}
	}
	direct := func(call func(fn *wasmedge.Function, exec *wasmedge.Executor) error) func(*testing.T, func() error) {
		return func(t *testing.T, nested func() error) {
			ft, err := wasmedge.NewFunctionType(nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ft.Close()
			fn, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
				if err := nested(); err != nil {
					return nil, err
				}
				return nil, errCallback
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer fn.Close()
			exec, err := wasmedge.NewExecutor()
			if err != nil {
				t.Fatal(err)
			}
			defer exec.Close()
			if err := call(fn, exec); !errors.Is(err, errCallback) {
				t.Fatalf("call of the host function = %v, want the error of the callback", err)
			}
		}
	}
	for caller, check := range map[string]func(*testing.T, func() error){
		"a guest at its cost limit": atCostLimit,
		"Invoke": direct(func(fn *wasmedge.Function, exec *wasmedge.Executor) error {
			_, err := exec.Invoke(fn)
			return err
		}),
		"InvokeContext": direct(func(fn *wasmedge.Function, exec *wasmedge.Executor) error {
			_, err := exec.InvokeContext(t.Context(), fn)
			return err
		}),
	} {
		for how, nested := range map[string]func() error{"VM": runVM, "CLI": runCLI} {
			t.Run(caller+"/"+how, func(t *testing.T) { check(t, nested) })
		}
	}
}

// TestNestedGuestCallsStopBeforeTheStackOverflows checks guest calls that nest
// without end, each in a host callback of the one before. All of them use the
// native stack of one thread, which the interpreter of WasmEdge does not
// limit. The child process checks, because a stack overflow ends the process.
func TestNestedGuestCallsStopBeforeTheStackOverflows(t *testing.T) {
	if os.Getenv("WASMEDGE_GO_NESTED_CALLS_CHILD") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestNestedGuestCallsStopBeforeTheStackOverflows$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "WASMEDGE_GO_NESTED_CALLS_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child process: %v\n%s", err, out[:min(len(out), 4000)])
		}
		return
	}
	wasmedge.SetLogOff()
	depth := 0
	// again calls run of the module that called the host function.
	again := func(frame *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		depth++
		mod, err := frame.Module()
		if err != nil {
			return nil, err
		}
		run, err := mod.FindFunction("run")
		if err != nil {
			return nil, err
		}
		exec, err := frame.Executor()
		if err != nil {
			return nil, err
		}
		return exec.Invoke(run)
	}
	var inNewVM func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error)
	inNewVM = func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		depth++
		return hostCallVM(t, inNewVM).Execute("run")
	}
	for name, tc := range map[string]struct {
		h    wasmedge.HostFunc
		call func(*wasmedge.VM) ([]wasmedge.Value, error)
	}{
		"Execute": {again, func(vm *wasmedge.VM) ([]wasmedge.Value, error) { return vm.Execute("run") }},
		// A call with a context runs on a native thread, whose stack can be
		// smaller.
		"ExecuteContext": {again, func(vm *wasmedge.VM) ([]wasmedge.Value, error) { return vm.ExecuteContext(t.Context(), "run") }},
		"a VM for each call": {inNewVM, func(vm *wasmedge.VM) ([]wasmedge.Value, error) {
			return vm.ExecuteContext(t.Context(), "run")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			depth = 0
			_, err := tc.call(hostCallVM(t, tc.h))
			if !errors.Is(err, wasmedge.ErrCallStackExhausted) {
				t.Errorf("calls that nest without end = %v, want ErrCallStackExhausted", err)
			}
			t.Logf("%d levels", depth)
			if depth < 10 {
				t.Errorf("only %d calls nest", depth)
			}
		})
	}
}

// TestAttachingStatisticsKeepsTheCostLimitOfRunningCalls checks that no call
// runs without the cost limit. WasmEdge resets the cost limit of the
// statistics that it attaches to a new executor. Compiled code reads the
// limit when a call starts. For this reason, NewExecutor attaches statistics
// only while no call that uses them runs. A host callback can have such a
// call as its caller, so it gets ErrWrongVMWorkflow and does not wait for
// that call.
func TestAttachingStatisticsKeepsTheCostLimitOfRunningCalls(t *testing.T) {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(wasmedge.WithCostMeasuring(true), wasmedge.WithRunMode(wasmedge.RunModeJIT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	var attached error
	host, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		stats, err := vm.Statistics()
		if err != nil {
			return nil, err
		}
		exec, err := wasmedge.NewExecutor(wasmedge.WithExecutorConfig(cfg), wasmedge.WithStatistics(stats))
		if err == nil {
			exec.Close()
		}
		attached = err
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
	if err := env.AddFunction("h", host); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunBytes(wasmHostCallModule(), "run"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(attached, wasmedge.ErrWrongVMWorkflow) {
		t.Fatalf("NewExecutor attaching the statistics of the calling VM in a callback = %v, want ErrWrongVMWorkflow", attached)
	}

	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	stats, err := vm.Statistics()
	if err != nil {
		t.Fatal(err)
	}
	if err := stats.SetCostLimit(1000); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			exec, err := wasmedge.NewExecutor(wasmedge.WithExecutorConfig(cfg), wasmedge.WithStatistics(stats))
			if err != nil {
				t.Error(err)
				return
			}
			exec.Close()
		}
	})
	defer wg.Wait()
	defer close(stop)
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		// spin(100000) costs far more than the limit.
		if _, err := vm.Execute("spin", wasmedge.I64(100000)); !errors.Is(err, wasmedge.ErrCostLimitExceeded) {
			cost, _ := stats.TotalCost()
			t.Fatalf("spin while the statistics were attached elsewhere = %v with a total cost of %d, want ErrCostLimitExceeded", err, cost)
		}
		if err := stats.Clear(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCallFrameExecutorOutsideItsCallbackFailsFast checks a goroutine that a
// callback starts. The goroutine can keep the CallFrame's Executor after the
// callback returns. The callback cannot return while such a use leases the
// CallFrame. For this reason, the use fails at once instead of a wait for
// what the caller of the callback holds. Here, the caller holds the ASTModule
// of RegisterAST or the instantiation slot of the store.
func TestCallFrameExecutorOutsideItsCallbackFailsFast(t *testing.T) {
	for name, use := range map[string]func(*wasmedge.Executor, *wasmedge.Store, *wasmedge.ASTModule, *wasmedge.Module) error{
		"Instantiate": func(ex *wasmedge.Executor, store *wasmedge.Store, ast *wasmedge.ASTModule, _ *wasmedge.Module) error {
			m, err := ex.Instantiate(store, ast)
			if err == nil {
				m.Close()
			}
			return err
		},
		"RegisterImport": func(ex *wasmedge.Executor, store *wasmedge.Store, _ *wasmedge.ASTModule, other *wasmedge.Module) error {
			return ex.RegisterImport(store, other)
		},
	} {
		t.Run(name, func(t *testing.T) {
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
			ast, err := loader.ParseBytes(wasmStartModule())
			if err != nil {
				t.Fatal(err)
			}
			defer ast.Close()
			other, err := wasmedge.NewModule("other")
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			used := make(chan error, 1)
			vm := hostStartVM(t, func(cf *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
				ex, err := cf.Executor()
				if err != nil {
					return nil, err
				}
				go func() { used <- use(ex, store, ast, other) }()
				// Give the goroutine time to lease the CallFrame.
				time.Sleep(50 * time.Millisecond)
				return nil, nil
			})
			registered := make(chan error, 1)
			go func() { registered <- vm.RegisterAST("m", ast) }()
			select {
			case err := <-registered:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("RegisterAST waits for a goroutine that uses the CallFrame's Executor")
			}
			if err := <-used; !errors.Is(err, wasmedge.ErrWrongVMWorkflow) {
				t.Fatalf("%s through the CallFrame's Executor outside its callback = %v", name, err)
			}
		})
	}
}

// hostStartVM returns a VM whose env.start is h.
func hostStartVM(t *testing.T, h wasmedge.HostFunc) *wasmedge.VM {
	t.Helper()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	fn, err := wasmedge.NewFunction(ft, h, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { env.Close() })
	if err := env.AddFunction("start", fn); err != nil {
		t.Fatal(err)
	}
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vm.Close() })
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	return vm
}

// TestCallbacksWaitForAMomentaryAttachment checks a host callback that makes
// metered calls on another executor. Meanwhile, another goroutine attaches the
// statistics to new executors. The calls of the callback do not fail. An
// attachment holds the statistics only while it sets their limit again.
func TestCallbacksWaitForAMomentaryAttachment(t *testing.T) {
	wasmedge.SetLogOff()
	stats, err := wasmedge.NewStatistics()
	if err != nil {
		t.Fatal(err)
	}
	defer stats.Close()
	cfg, err := wasmedge.NewConfig(wasmedge.WithCostMeasuring(true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	metered, err := wasmedge.NewExecutor(wasmedge.WithStatistics(stats), wasmedge.WithExecutorConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer metered.Close()
	plain, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	inner, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer inner.Close()
	var calls, failures int
	var firstErr error
	outer, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); calls++ {
			if _, err := metered.Invoke(inner); err != nil {
				if failures++; firstErr == nil {
					firstErr = err
				}
			}
		}
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer outer.Close()
	stop, set := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				set <- nil
				return
			default:
			}
			attached, err := wasmedge.NewExecutor(wasmedge.WithStatistics(stats), wasmedge.WithExecutorConfig(cfg))
			if err != nil {
				set <- err
				return
			}
			if err := attached.Close(); err != nil {
				set <- err
				return
			}
		}
	}()
	_, err = plain.Invoke(outer)
	close(stop)
	if err := <-set; err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if failures != 0 {
		t.Fatalf("%d of %d metered calls in a callback failed, the first with %v", failures, calls, firstErr)
	}
}
