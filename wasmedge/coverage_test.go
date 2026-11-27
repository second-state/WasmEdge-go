package wasmedge_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

func TestFullSurfaceCoverage(t *testing.T) {
	wasmedge.SetLogOff()

	// 1. Check the String methods of the enums, and the Error helpers.
	_ = wasmedge.StandardWasm1.String()
	_ = wasmedge.StandardWasm2.String()
	_ = wasmedge.StandardWasm3.String()
	_ = wasmedge.ProposalImportExportMutGlobals.String()
	_ = wasmedge.ProposalNonTrapFloatToIntConversions.String()
	_ = wasmedge.ProposalSignExtensionOperators.String()
	_ = wasmedge.ProposalMultiValue.String()
	_ = wasmedge.ProposalBulkMemoryOperations.String()
	_ = wasmedge.ProposalReferenceTypes.String()
	_ = wasmedge.ProposalSIMD.String()
	_ = wasmedge.ProposalTailCall.String()
	_ = wasmedge.ProposalExtendedConst.String()
	_ = wasmedge.ProposalFunctionReferences.String()
	_ = wasmedge.ProposalGC.String()
	_ = wasmedge.ProposalMultiMemories.String()
	_ = wasmedge.ProposalRelaxSIMD.String()
	_ = wasmedge.ProposalAnnotations.String()
	_ = wasmedge.ProposalExceptionHandling.String()
	_ = wasmedge.ProposalMemory64.String()
	_ = wasmedge.ProposalThreads.String()
	_ = wasmedge.ProposalComponent.String()
	_ = wasmedge.HostRegistrationWASI.String()
	_ = wasmedge.RunModeInterpreter.String()
	_ = wasmedge.RunModeJIT.String()
	_ = wasmedge.RunModeAOT.String()
	_ = wasmedge.RunModeLazyJIT.String()
	_ = wasmedge.CompilerOptO0.String()
	_ = wasmedge.CompilerOptO1.String()
	_ = wasmedge.CompilerOptO2.String()
	_ = wasmedge.CompilerOptO3.String()
	_ = wasmedge.CompilerOptOs.String()
	_ = wasmedge.CompilerOptOz.String()
	_ = wasmedge.CompilerOutputNative.String()
	_ = wasmedge.CompilerOutputWasm.String()
	_ = wasmedge.MutabilityConst.String()
	_ = wasmedge.MutabilityVar.String()
	_ = wasmedge.ExternalFunction.String()
	_ = wasmedge.ExternalTable.String()
	_ = wasmedge.ExternalMemory.String()
	_ = wasmedge.ExternalGlobal.String()
	_ = wasmedge.ExternalTag.String()
	_ = wasmedge.LogLevelTrace.String()
	_ = wasmedge.LogLevelDebug.String()
	_ = wasmedge.LogLevelInfo.String()
	_ = wasmedge.LogLevelWarn.String()
	_ = wasmedge.LogLevelError.String()
	_ = wasmedge.LogLevelCritical.String()
	_ = wasmedge.ErrCategoryWASM.String()
	_ = wasmedge.ErrCategoryUserLevel.String()
	_ = wasmedge.ErrFuncNotFound.String()

	innerCause := errors.New("inner")
	uerr := wasmedge.NewUserError(0x42, innerCause)
	if uerr.Category() != wasmedge.ErrCategoryUserLevel || uerr.Code() != 0x42 {
		t.Fatalf("NewUserError = (%v, %#x)", uerr.Category(), uerr.Code())
	}
	if !errors.Is(uerr, innerCause) || !errors.Is(uerr, wasmedge.NewUserError(0x42, nil)) {
		t.Fatalf("NewUserError Is/Unwrap failed: %v", uerr)
	}
	if uerr.Message() == "" || uerr.Error() == "" {
		t.Fatal("empty error message")
	}

	// Check the String method of Value, and the unsigned and generic helpers.
	_ = wasmedge.I32(1).String()
	_ = wasmedge.I64(2).String()
	_ = wasmedge.F32(3).String()
	_ = wasmedge.F64(4).String()
	_ = wasmedge.V128Val(wasmedge.NewV128(1, 2)).String()
	_ = wasmedge.NullFuncRef().String()
	_ = wasmedge.NullExternRef().String()
	if u, err := wasmedge.U32(99).Get[uint32](); err != nil || u != 99 {
		t.Fatalf("U32 Get = %d, %v", u, err)
	}

	// 2. Build a host module with a function, a table, a memory, and a global.
	hostMod, err := wasmedge.NewModule("host_all")
	if err != nil {
		t.Fatal(err)
	}
	defer hostMod.Close()

	if name, err := hostMod.Name(); err != nil || name != "host_all" {
		t.Fatalf("Module.Name() = %q, %v", name, err)
	}

	tlim, err := wasmedge.NewLimitsWithMax(2, 6)
	if err != nil {
		t.Fatal(err)
	}
	tt, err := wasmedge.NewTableType(wasmedge.ValTypeFuncRef(), tlim)
	if err != nil {
		t.Fatal(err)
	}
	defer tt.Close()
	if rt, err := tt.RefType(); err != nil || !rt.IsFuncRef() {
		t.Fatalf("TableType.RefType() = %v, %v", rt, err)
	}
	if gotLim, err := tt.Limits(); err != nil || !gotLim.Equal(tlim) {
		t.Fatalf("TableType.Limits() = %+v, %v", gotLim, err)
	}
	tbl, err := wasmedge.NewTable(tt)
	if err != nil {
		t.Fatal(err)
	}
	if sz, err := tbl.Size(); err != nil || sz != 2 {
		t.Fatalf("Table.Size() = %d, %v", sz, err)
	}
	if err := tbl.Grow(1); err != nil {
		t.Fatal(err)
	}
	if err := tbl.Set(0, wasmedge.NullFuncRef()); err != nil {
		t.Fatal(err)
	}
	if _, err := tbl.Type(); err != nil {
		t.Fatal(err)
	}
	if err := hostMod.AddTable("t", tbl); err != nil {
		t.Fatal(err)
	}

	mlim, _ := wasmedge.NewSharedLimits(1, 2)
	mt, err := wasmedge.NewMemoryType(mlim)
	if err != nil {
		t.Fatal(err)
	}
	defer mt.Close()
	mem, err := wasmedge.NewMemory(mt)
	if err != nil {
		t.Fatal(err)
	}
	// Check Type, ByteSize, the other fixed-width types, and UnsafeSlice.
	if _, err := mem.Type(); err != nil {
		t.Fatal(err)
	}
	if bsz, err := mem.ByteSize(); err != nil || bsz != wasmedge.PageSize {
		t.Fatalf("ByteSize = %d, %v", bsz, err)
	}
	_ = mem.WriteVal[int8](0, -5)
	_ = mem.WriteVal[uint8](1, 250)
	_ = mem.WriteVal[int16](2, -1000)
	_ = mem.WriteVal[uint16](4, 60000)
	_ = mem.WriteVal[int32](8, -100000)
	_ = mem.WriteVal[int64](16, -9000000000)
	_ = mem.WriteVal[uint64](24, 18000000000)
	_ = mem.WriteVal[float32](32, 1.5)
	if v, _ := mem.ReadVal[int8](0); v != -5 {
		t.Fatalf("int8 = %d", v)
	}
	if v, _ := mem.ReadVal[uint8](1); v != 250 {
		t.Fatalf("uint8 = %d", v)
	}
	if v, _ := mem.ReadVal[int16](2); v != -1000 {
		t.Fatalf("int16 = %d", v)
	}
	if v, _ := mem.ReadVal[uint16](4); v != 60000 {
		t.Fatalf("uint16 = %d", v)
	}
	if v, _ := mem.ReadVal[int32](8); v != -100000 {
		t.Fatalf("int32 = %d", v)
	}
	if v, _ := mem.ReadVal[int64](16); v != -9000000000 {
		t.Fatalf("int64 = %d", v)
	}
	if v, _ := mem.ReadVal[uint64](24); v != 18000000000 {
		t.Fatalf("uint64 = %d", v)
	}
	if v, _ := mem.ReadVal[float32](32); v != 1.5 {
		t.Fatalf("float32 = %v", v)
	}
	rawView, err := mem.UnsafeSlice(0, 8)
	if err != nil || len(rawView) != 8 {
		t.Fatalf("UnsafeSlice = %d, %v", len(rawView), err)
	}
	if err := hostMod.AddMemory("m", mem); err != nil {
		t.Fatal(err)
	}

	gt, err := wasmedge.NewGlobalType(wasmedge.ValTypeI32(), wasmedge.MutabilityVar)
	if err != nil {
		t.Fatal(err)
	}
	defer gt.Close()
	if vt, err := gt.ValType(); err != nil || !vt.IsI32() {
		t.Fatalf("GlobalType.ValType = %v, %v", vt, err)
	}
	if mut, err := gt.Mutability(); err != nil || mut != wasmedge.MutabilityVar {
		t.Fatalf("GlobalType.Mutability = %v, %v", mut, err)
	}
	glob, err := wasmedge.NewGlobal(gt, wasmedge.I32(123))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := glob.Type(); err != nil {
		t.Fatal(err)
	}
	if err := hostMod.AddGlobal("g", glob); err != nil {
		t.Fatal(err)
	}

	ft, err := wasmedge.NewFunctionType([]wasmedge.ValType{wasmedge.ValTypeI32()}, []wasmedge.ValType{wasmedge.ValTypeI32()})
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	if pc, _ := ft.ParamCount(); pc != 1 {
		t.Fatalf("ParamCount = %d", pc)
	}
	if rc, _ := ft.ResultCount(); rc != 1 {
		t.Fatalf("ResultCount = %d", rc)
	}
	if rets, _ := ft.Results(); len(rets) != 1 || !rets[0].IsI32() {
		t.Fatalf("Results = %v", rets)
	}

	fn, err := wasmedge.NewFunction(ft, func(cf *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		_, _ = cf.Executor()
		_, _ = cf.Module()
		return []wasmedge.Value{wasmedge.I32(args[0].MustGet[int32]() + 1)}, nil
	}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if fv, err := wasmedge.FuncRefVal(fn); err != nil || fv.IsNullRef() {
		t.Fatalf("FuncRefVal = %v, %v", fv, err)
	}
	if err := hostMod.AddFunction("f", fn); err != nil {
		t.Fatal(err)
	}

	// Check the list and find methods of Module.
	if names, _ := hostMod.FunctionNames(); len(names) != 1 || names[0] != "f" {
		t.Fatalf("FunctionNames = %v", names)
	}
	if names, _ := hostMod.TableNames(); len(names) != 1 || names[0] != "t" {
		t.Fatalf("TableNames = %v", names)
	}
	if names, _ := hostMod.MemoryNames(); len(names) != 1 || names[0] != "m" {
		t.Fatalf("MemoryNames = %v", names)
	}
	if names, _ := hostMod.GlobalNames(); len(names) != 1 || names[0] != "g" {
		t.Fatalf("GlobalNames = %v", names)
	}
	_, _ = hostMod.TagNames()
	if _, err := hostMod.FindTable("t"); err != nil {
		t.Fatal(err)
	}
	if _, err := hostMod.FindGlobal("g"); err != nil {
		t.Fatal(err)
	}
	if _, err := hostMod.FindTag("missing"); !errors.Is(err, wasmedge.ErrNotFound) {
		t.Fatalf("FindTag = %v", err)
	}

	// 3. Check Store, Executor.RegisterImportWithAlias, and
	// Executor.InvokeContext.
	stat, err := wasmedge.NewStatistics()
	if err != nil {
		t.Fatal(err)
	}
	defer stat.Close()

	cfg, err := wasmedge.NewConfig(wasmedge.WithProposals(wasmedge.ProposalThreads))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	exec, err := wasmedge.NewExecutor(wasmedge.WithExecutorConfig(cfg), wasmedge.WithStatistics(stat))
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()

	store, err := wasmedge.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if err := exec.RegisterImportWithAlias(store, hostMod, "aliased_host"); err != nil {
		t.Fatal(err)
	}
	if mods, err := store.ModuleNames(); err != nil || len(mods) != 1 || mods[0] != "aliased_host" {
		t.Fatalf("Store.ModuleNames = %v, %v", mods, err)
	}
	foundMod, err := store.FindModule("aliased_host")
	if err != nil {
		t.Fatal(err)
	}
	exportedF, err := foundMod.FindFunction("f")
	if err != nil {
		t.Fatal(err)
	}
	rets, err := exec.InvokeContext(context.Background(), exportedF, wasmedge.I32(9))
	if err != nil || rets[0].MustGet[int32]() != 10 {
		t.Fatalf("InvokeContext = %v, %v", rets, err)
	}
	_, _ = stat.InstrPerSecond()
	_, _ = stat.TotalCost()

	// 4. Check these parts of the API:
	//   - the export types of an AST
	//   - the sub-contexts of a VM
	//   - the workflows with a file or an AST
	//   - CompileFile
	//   - the CLI drivers
	tmpDir := t.TempDir()
	wasmPath := filepath.Join(tmpDir, "bridge.wasm")
	if err := os.WriteFile(wasmPath, wasmHostBridgeModule(), 0o600); err != nil {
		t.Fatal(err)
	}
	mathPath := filepath.Join(tmpDir, "math.wasm")
	if err := os.WriteFile(mathPath, wasmMathModule(), 0o600); err != nil {
		t.Fatal(err)
	}

	vm, err := wasmedge.NewVM(wasmedge.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()

	vmLoader, err := vm.Loader()
	if err != nil {
		t.Fatal(err)
	}
	vmValidator, err := vm.Validator()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vm.Executor(); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.Store(); err != nil {
		t.Fatal(err)
	}

	bridgeAST, err := vmLoader.ParseFile(wasmPath)
	if err != nil {
		t.Fatal(err)
	}
	defer bridgeAST.Close()
	if err := vmValidator.Validate(bridgeAST); err != nil {
		t.Fatal(err)
	}
	exps, err := bridgeAST.Exports()
	if err != nil {
		t.Fatal(err)
	}
	for _, exp := range exps {
		_, _ = exp.ExternalName()
		kind, err := exp.ExternalType()
		if err != nil {
			t.Fatal(err)
		}
		switch kind {
		case wasmedge.ExternalFunction:
			if _, err := exp.FunctionType(); err != nil {
				t.Fatal(err)
			}
		case wasmedge.ExternalTable:
			if _, err := exp.TableType(); err != nil {
				t.Fatal(err)
			}
		case wasmedge.ExternalMemory:
			if _, err := exp.MemoryType(); err != nil {
				t.Fatal(err)
			}
		case wasmedge.ExternalGlobal:
			if _, err := exp.GlobalType(); err != nil {
				t.Fatal(err)
			}
		}
	}

	mathAST, err := vmLoader.ParseFile(mathPath)
	if err != nil {
		t.Fatal(err)
	}
	defer mathAST.Close()

	if err := vm.RegisterFile("math_file", mathPath); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterAST("math_ast", mathAST); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RegisteredFunctionType("math_ast", "add"); err != nil {
		t.Fatal(err)
	}
	if names, err := vm.RegisteredModuleNames(); err != nil || len(names) < 2 {
		t.Fatalf("RegisteredModuleNames = %v, %v", names, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if rets, err := vm.ExecuteRegisteredContext(ctx, "math_file", "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil || rets[0].MustGet[int32]() != 3 {
		t.Fatalf("ExecuteRegisteredContext = %v, %v", rets, err)
	}
	if rets, err := vm.RunFileContext(ctx, mathPath, "add", wasmedge.I32(3), wasmedge.I32(4)); err != nil || rets[0].MustGet[int32]() != 7 {
		t.Fatalf("RunFileContext = %v, %v", rets, err)
	}
	if rets, err := vm.RunAST(mathAST, "add", wasmedge.I32(5), wasmedge.I32(6)); err != nil || rets[0].MustGet[int32]() != 11 {
		t.Fatalf("RunAST = %v, %v", rets, err)
	}
	if rets, err := vm.RunASTContext(ctx, mathAST, "add", wasmedge.I32(7), wasmedge.I32(8)); err != nil || rets[0].MustGet[int32]() != 15 {
		t.Fatalf("RunASTContext = %v, %v", rets, err)
	}
	if _, err := vm.FunctionType("add"); err != nil {
		t.Fatal(err)
	}

	aExec, err := vm.AsyncExecute("add", wasmedge.I32(10), wasmedge.I32(20))
	if err != nil {
		t.Fatal(err)
	}
	_ = aExec.Wait()
	_, _ = aExec.WaitTimeout(time.Second)
	if rets, err := aExec.Result(); err != nil || rets[0].MustGet[int32]() != 30 {
		t.Fatalf("AsyncExecute.Result = %v, %v", rets, err)
	}
	_ = aExec.Close()

	if err := vm.Cleanup(); err != nil {
		t.Fatal(err)
	}

	// Check custom stdio descriptors with NewWASIModule. On Windows, os.Pipe
	// returns Windows handles, not C runtime descriptors.
	if runtime.GOOS != "windows" {
		rPipe, wPipe, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer rPipe.Close()
		defer wPipe.Close()
		outFd := int32(wPipe.Fd())
		wasiCustom, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{
			Args:     []string{"custom"},
			Preopens: []string{tmpDir},
			StdoutFd: &outFd,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = wasiCustom.WASINativeHandler(1)
		_ = wasiCustom.Close()
	}

	// Check Compiler.CompileFile, and the CLI drivers with --version.
	aotOut := filepath.Join(tmpDir, "compiled_from_file.wasm")
	aotCfg, _ := wasmedge.NewConfig(wasmedge.WithCompilerOutputFormat(wasmedge.CompilerOutputWasm))
	defer aotCfg.Close()
	comp, err := wasmedge.NewCompiler(aotCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer comp.Close()
	if err := comp.CompileFile(mathPath, aotOut); err != nil {
		t.Fatalf("CompileFile: %v", err)
	}

	if rc, err := wasmedge.RunCompilerCLI([]string{"wasmedgec", "--version"}); err != nil || rc != 0 {
		t.Fatalf("RunCompilerCLI(--version) = %d, %v", rc, err)
	}
	if rc, err := wasmedge.RunToolCLI([]string{"wasmedge", "--version"}); err != nil || rc != 0 {
		t.Fatalf("RunToolCLI(--version) = %d, %v", rc, err)
	}
	if rc, err := wasmedge.RunUnifiedCLI([]string{"wasmedge", "--version"}); err != nil || rc != 0 {
		t.Fatalf("RunUnifiedCLI(--version) = %d, %v", rc, err)
	}
}
