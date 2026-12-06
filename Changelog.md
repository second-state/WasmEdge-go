### v0.19.0 (2026-11-28)

Breaking Changes:

* Upgraded the minimum version of the Go toolchain to **Go 1.27**.
* Upgraded the native C API to **[WasmEdge 0.19.0](https://github.com/WasmEdge/WasmEdge/releases/tag/0.19.0)**.
* Redesigned the `wasmedge` package with Go 1.27 idioms and memory-safety best practices:
  * Replaced all `Release()` methods with `Close() error` (`io.Closer`). You can call `Close` more than one time, and from more than one goroutine. If the program does not close a resource, `runtime.AddCleanup` frees it. A borrowed view keeps its owner alive.
  * Replaced the untyped `interface{}` parameters and results with the typed `Value` struct. These functions make a `Value`: `I32`, `U32`, `I64`, `U64`, `F32`, `F64`, `V128Val`, `FuncRefVal`, `ExternRefVal`, `NullFuncRef`, and `NullExternRef`. These generic methods of Go 1.27 read and write typed values: `(Value).Get[T]()`, `(Value).MustGet[T]()`, `(*Memory).ReadVal[T]()`, `(*Memory).WriteVal[T]()`, `(*Global).GetVal[T]()`, and `(*Global).SetVal[T]()`.
  * Removed the deprecated `ExecuteBindgen` and `ExecuteBindgenRegistered`, and all uses of `reflect.SliceHeader` and `_GoStringPtr`.
  * Replaced the `Result` error values with `*Error`, `ErrCategory`, and `ErrCode`, which work with `errors.Is` and `errors.As`. A Go `error` from a `HostFunc` goes through the guest code to the caller. The binding recovers a panic in a `HostFunc`, and the caller gets an error that wraps a `*HostPanicError`. In `RunModeJIT`, `RunModeLazyJIT`, and `RunModeAOT`, a nil dereference in Go code while compiled guest code runs still ends the process.
  * WasmEdge 0.19.0 changed the numbers of most error codes. For example, 0x03 was the code of an exceeded cost limit in v0.14.0. Now it is the code of `ErrWrongVMWorkflow`, and `ErrCostLimitExceeded` is 0x0A. Code that compares the result of `Result.GetCode` with a number still compiles after a change to `Error.Code`, but it matches another error. Compare with the `ErrCode` constants instead, for example with `errors.Is`.
  * Replaced the many constructor variants, such as `NewVMWithConfigAndStore` and `NewExecutorWithConfigAndStatistics`, with functional options of `NewConfig`, `NewVM`, and `NewExecutor`, and with `WASIConfig`.
  * `Module.AddFunction`, `Module.AddTable`, `Module.AddMemory`, and `Module.AddGlobal` now return an `error`. If they fail, the caller keeps ownership of the argument. This matches how WasmEdge 0.19.x finalizes modules.
  * `VM.Cleanup` now returns an `error`. While another VM or executor that uses the store of the VM registers a module, or calls a module by its name, `VM.Cleanup` returns `ErrResourceInUse` and cleans up nothing. A call that ignores the result still compiles.
  * `NewFunction` no longer has the `additional` parameter, and its callback no longer has the `data` parameter. Use a closure as the `HostFunc` to keep such data.
  * The `Limits`, `Memory`, and `Table` APIs use `uint64` sizes and offsets, and support `Memory64`. `*Memory` implements `io.ReaderAt` and `io.WriterAt`.
    * A 32-bit memory has 65536 pages (4 GiB) or fewer. For a larger minimum, `NewMemory` returns `ErrInvalidArgument`. A 64-bit memory has 131072 pages (8 GiB) or fewer, because WasmEdge reserves 8 GiB of address space for a memory. For a larger minimum, `NewMemory` returns `ErrAllocationFailed`.
    * A table from `NewTable` or `NewTableWithInit` has 10,000,000 elements or fewer, also when guest code grows it. The tables that guests define have the same limit by default. `WithMaxTableSize` changes that limit. `NewTableType` rejects 32-bit limits above 2^32-1.
  * Replaced `Memory.GetData` and `Memory.SetData` with `Memory.Get` and `Memory.Set`. `Memory.Get` returns a copy, and a write to this copy does not change guest memory. To change guest memory, use `Memory.Set` or `Memory.WriteAt`. For a view of guest memory, use `Memory.UnsafeSlice`. The view stays valid only while the `Memory` stays reachable.
  * `ValType.IsFuncRef` returns false for a reference to a concrete type index, such as `(ref null $t)`. The C API cannot tell a function type from a struct or array type. `Value.FuncRef` rejects such values with `ErrTypeMismatch`.
  * These rules apply to reference arguments. The package documentation gives the details.
    * A guest function accepts these arguments only if they came from the module of the function:
      * a non-null funcref
      * a reference to another guest object, such as a GC struct or array
      * an externref that guest code made from one of these references with `extern.convert_any`
    * A standalone Go host function accepts a reference to a guest object only while the module of the object is open.
    * A function from a reference value, such as a result, a table element, or a callback argument, accepts none of these arguments. The binding cannot tell the module of such a function.
    * Externrefs from `NewExternRef` work with every function.
  * `Table.Set` and `Global.Set` return `ErrWrongVMWorkflow` for a non-null funcref in the table or global of a module. A table or global from `NewTable`, `NewTableWithInit`, or `NewGlobal` stores only the funcrefs of standalone Go host functions. No table or global stores a reference to another guest object. For these values, `Table.Set` and `Global.Set` also return `ErrWrongVMWorkflow`. See the package documentation.
  * For a value of the wrong type, `Table.Set` and `Global.Set` return an error that matches `ErrTypeMismatch`. This error is not an `*Error`, so it has no `ErrCode`.
  * A `HostFunc` must return one value for each result of its function type. If not, the call fails with `ErrFuncSigMismatch`. A non-null funcref result, or a reference to another guest object, must be a reference that the call received as an argument. If not, the call fails with `ErrInvalidArgument`. This rule also applies to the funcref of a function from `CallFrame.Module`.
  * Guest calls that nest in host callbacks share the native stack of one thread. If less than 64 KiB of this stack is free, a call of a `HostFunc` fails with `ErrCallStackExhausted`. Without this limit, the process ends.
  * A call ends cleanly when a `HostFunc` returns `ErrTerminate`, or when guest code calls WASI `proc_exit`. Such a call returns no values and a nil error. If the start function terminates, `Executor.Instantiate`, `Executor.Register`, `VM.Instantiate`, and the `VM.Register*` methods return `ErrTerminate` and no new module.
  * Asynchronous calls, and the methods that take a `context.Context`, use the executor exclusively until they finish. The other calls of the VM or `Executor` wait for them.
    * `Executor.AsyncInvoke` and `Executor.InvokeContext` run a function of a VM module only through the executor of that VM. Through another executor, they return `ErrWrongVMWorkflow`. `Executor.Invoke` accepts another executor.
    * In a host callback, these operations return `ErrWrongVMWorkflow`:
      * the start of an asynchronous call, or of a call with a `context.Context`
      * `Async.Close`, `Async.Wait`, and `Async.Result` of the call that runs the callback
      * an operation on another VM or `Executor` while one of these holds its gate, because a callback does not wait for that gate:
        * an asynchronous call, or a call with a context
        * a call in `RunModeLazyJIT`
        * an operation that needs exclusive use
  * The `VM.Register*` methods need exclusive use of the VM, because native code registers a module under the exclusive lock of the VM. They wait for the calls of the VM. In a host callback, they return `ErrWrongVMWorkflow` while a call runs.
  * In a host callback of a call that the VM runs, `VM.FunctionType`, `VM.ExportedFunctions`, `VM.ActiveModule`, `VM.ImportModule`, and `VM.WASIModule` return `ErrWrongVMWorkflow`. The other operations of the VM that need its executor do the same. Use the `CallFrame` of the callback instead.
  * In every run mode, `VM.AsyncRunFile`, `VM.AsyncRunBytes`, and `VM.AsyncRunAST` prepare the module and run its start function before they return. The `Async` can cancel only the call. The `Run...Context` methods can stop the start function through their context.
  * The binding instantiates the modules of a store one at a time. This is also true for VMs that share the store. WasmEdge 0.19.0 corrupts its memory when instantiations in a store fail at the same time.
  * In `RunModeLazyJIT`, the calls of the functions of a VM run one at a time. This is also true for calls through an `Executor`. A host callback of such a call cannot run guest code through `CallFrame.Executor`.
  * A VM in `RunModeLazyJIT` keeps its modules to itself (see `RunMode`). Thus, no other executor can reach them through the modules that share functions, tables, globals, or tags with them. These operations return `ErrWrongVMWorkflow`:
    * `WithStore`
    * use of the store of the VM elsewhere
    * registration of the modules of the VM in other stores or VMs
    * registration of modules of other VMs or executors in the VM
    * registration of host modules with tables or reference globals in the VM
  * A call with a null reference argument for a parameter of a non-nullable reference type returns `ErrNonNullRequired`.
  * For a module from `Executor.Instantiate` or `Executor.Register`, `Module.Close` can delay the native deletion. The module can put references into the modules that it imports from. While an open module can reach such references, the deletion waits. If a scan of the code shows that the module cannot do this, the deletion does not wait. See the package documentation.
  * `NewExecutor` with `WithStatistics` waits until no call that can run guest code with those statistics is in progress. Such calls also wait for `NewExecutor`. WasmEdge 0.19.0 resets the cost limit of statistics that it attaches to an executor, and compiled code reads the limit when a call starts. In a host callback, `NewExecutor` returns `ErrWrongVMWorkflow` while such a call runs.
  * If a `HostFunc` or an executor hook calls `runtime.Goexit`, for example through `t.Fatal`, the process ends.
  * `Module.AddFunction` accepts a Go host function only for a module from `NewModule` or `NewModuleWithData`.
  * `Module.AddFunction`, `Module.AddTable`, `Module.AddMemory`, and `Module.AddGlobal` add only to a host module from `NewModule`, `NewModuleWithData`, or `NewWASIModule`. For another module, they return `ErrWrongVMWorkflow`. An example is a guest module from `CallFrame.Module` while its start function runs.
  * `Module.InitWASI` returns `ErrWrongVMWorkflow` for `Preopens` on a module that already has preopened directories.
  * `NewWASIModule` and `Module.InitWASI` return `ErrInvalidArgument` for a preopened directory that WasmEdge cannot open. Without this check, WasmEdge skips such a directory and writes only a log message.
  * With `CompilerOutputNative`, `Compiler.CompileFile` and `Compiler.CompileBytes` return `ErrIllegalPath` if they cannot write the output file. Without this check, WasmEdge writes only a log message, and the call succeeds.
  * `Config.RemoveProposal` also disables proposals that depend on the removed proposal. For example, removing `ProposalFunctionReferences` disables `ProposalGC`.
  * `VM.RegisterModule`, `Executor.RegisterImport`, and their `WithAlias` forms return `ErrWrongVMWorkflow` for a module that can disappear while it is registered. Examples are a view of the active module of a VM, which a run replaces, and a module from `CallFrame.Module`.
  * `VM.Close` returns `ErrResourceInUse` while one of these uses the VM:
    * an `Executor` that uses the statistics of the VM, through `WithStatistics` and `VM.Statistics`
    * another VM that uses the store of the VM, through `WithStore` and `VM.Store`
  * `Close` of the views from `VM.Statistics` and `VM.Store` does nothing.
  * Removed `Module.InitWasmEdgeProcess`. WasmEdge no longer provides the `wasmedge_process` plug-in, and without it the call has no effect.
  * With `ProposalComponent`, `VM.LoadFile`, `VM.LoadBytes`, and the `Run`, `AsyncRun`, and `Run...Context` methods of a VM load only core modules. For a component, they return `ErrMalformedVersion`.
  * `RunToolCLI` and `RunUnifiedCLI` load plugins from the default paths and parse shared plugin options. Other CLI drivers, plugin loading and listing, `InitWASINN`, `NewVM`, `VM.Cleanup`, and `Plugin.CreateModule` wait until the driver returns. `RunCompilerCLI` takes shared access to list plugins for `--version`.
* Replaced `Configure.SetForceInterpreter` with `RunMode`. A universal WASM file runs its AOT code only in `RunModeAOT`. The default `RunModeInterpreter` ignores the AOT section and interprets the module.
* A native AOT library loads only in `RunModeAOT`, but v0.14.0 loaded it in any mode. `CompilerOutputNative` and `wasmedge compile x.wasm x.so` make such a library as a .so, .dylib, or .dll file. In the other modes, `VM.LoadFile`, `VM.RunFile`, `VM.RegisterFile`, and `Loader.ParseFile` fail with `ErrMalformedMagic`. The error message says that the file is a native AOT library, which loads only in `RunModeAOT`.
* In `RunModeAOT`, `Loader.ParseFile` reads a WebAssembly file into memory and parses that copy. If the size of the file changes during the read, it returns `ErrReadError`.
* For an `ASTModule` parsed in `RunModeAOT`, `Loader.Serialize` returns a copy of the original Wasm. If a native library does not expose the original Wasm, it returns an error that matches `errors.ErrUnsupported`. WasmEdge 0.19.0 serializes such a module without its function bodies.
* Renamed or removed these exported identifiers of v0.14.0. An arrow points to the replacement.
  * `Close` replaces `Release` on these types: `AST`, `Async`, `Compiler`, `Configure`, `Executor`, `ExternRef`, `Function`, `FunctionType`, `Global`, `GlobalType`, `Loader`, `Memory`, `MemoryType`, `Module`, `Statistics`, `Store`, `Table`, `TableType`, `VM`, and `Validator`.
  * Types:
    * `AST` → `ASTModule`
    * `CallingFrame` → `CallFrame`
    * `CompilerOptimizationLevel` → `CompilerOptLevel`
    * `Configure` → `Config`
    * `ExternType` → `ExternalType`
    * `FuncRef` → a `Value` from `FuncRefVal`
    * `Limit` → `Limits`, a struct with the fields `Min`, `Max`, `HasMax`, `Shared`, and `Memory64`
    * `Result` → `*Error` and `ErrCode`
    * `ValMut` → `Mutability`
  * Functions:
    * `GetVersion` → `Version`
    * `GetVersionMajor` → `VersionMajor`
    * `GetVersionMinor` → `VersionMinor`
    * `GetVersionPatch` → `VersionPatch`
    * `ListPlugins` → `PluginNames`
    * `LoadPluginDefaultPaths` → `LoadPluginsDefaultPaths`
    * `NewCompilerWithConfig` → `NewCompiler`
    * `NewConfigure` → `NewConfig`
    * `NewExecutorWithConfig` → `NewExecutor` with `WithExecutorConfig`
    * `NewExecutorWithConfigAndStatistics` → `NewExecutor` with `WithExecutorConfig` and `WithStatistics`
    * `NewExecutorWithStatistics` → `NewExecutor` with `WithStatistics`
    * `NewFuncRef` → `FuncRefVal`
    * `NewLimit` → `NewLimits`
    * `NewLimitShared` → `NewSharedLimits`, which needs a maximum
    * `NewLimitSharedWithMax` → `NewSharedLimits`
    * `NewLimitWithMax` → `NewLimitsWithMax`
    * `NewLoaderWithConfig` → `NewLoader`
    * `NewResult` → `NewUserError` or an `ErrCode`
    * `NewVMWithConfig` → `NewVM` with `WithConfig`
    * `NewVMWithConfigAndStore` → `NewVM` with `WithConfig` and `WithStore`
    * `NewVMWithStore` → `NewVM` with `WithStore`
    * `NewValTypeExternRef` → `ValTypeExternRef`
    * `NewValTypeF32` → `ValTypeF32`
    * `NewValTypeF64` → `ValTypeF64`
    * `NewValTypeFuncRef` → `ValTypeFuncRef`
    * `NewValTypeI32` → `ValTypeI32`
    * `NewValTypeI64` → `ValTypeI64`
    * `NewValTypeV128` → `ValTypeV128`
    * `NewValidatorWithConfig` → `NewValidator`
    * `NewWasiModule` → `NewWASIModule` with a `WASIConfig`
    * `RunWasmEdgeAOTCompilerCLI` → `RunCompilerCLI`
    * `RunWasmEdgeCLI` → `RunToolCLI`
    * `RunWasmEdgeUnifiedCLI` → `RunUnifiedCLI`
  * Constants:
    * `ANNOTATIONS` → `ProposalAnnotations`
    * `BULK_MEMORY_OPERATIONS` → `ProposalBulkMemoryOperations`
    * `COMPONENT_MODEL` → `ProposalComponent`
    * `CompilerOptLevel_O0` → `CompilerOptO0`
    * `CompilerOptLevel_O1` → `CompilerOptO1`
    * `CompilerOptLevel_O2` → `CompilerOptO2`
    * `CompilerOptLevel_O3` → `CompilerOptO3`
    * `CompilerOptLevel_Os` → `CompilerOptOs`
    * `CompilerOptLevel_Oz` → `CompilerOptOz`
    * `CompilerOutputFormat_Native` → `CompilerOutputNative`
    * `CompilerOutputFormat_Wasm` → `CompilerOutputWasm`
    * `EXCEPTION_HANDLING` → `ProposalExceptionHandling`
    * `EXTENDED_CONST` → `ProposalExtendedConst`
    * `ErrCategory_UserLevel` → `ErrCategoryUserLevel`
    * `ErrCategory_WASM` → `ErrCategoryWASM`
    * `ExternType_Function` → `ExternalFunction`
    * `ExternType_Global` → `ExternalGlobal`
    * `ExternType_Memory` → `ExternalMemory`
    * `ExternType_Table` → `ExternalTable`
    * `ExternType_Tag` → `ExternalTag`
    * `FUNCTION_REFERENCES` → `ProposalFunctionReferences`
    * `GC` → `ProposalGC`
    * `IMPORT_EXPORT_MUT_GLOBALS` → `ProposalImportExportMutGlobals`
    * `MEMORY64` → `ProposalMemory64`
    * `MULTI_MEMORIES` → `ProposalMultiMemories`
    * `MULTI_VALUE` → `ProposalMultiValue`
    * `NON_TRAP_FLOAT_TO_INT_CONVERSIONS` → `ProposalNonTrapFloatToIntConversions`
    * `REFERENCE_TYPES` → `ProposalReferenceTypes`
    * `RELAXED_SIMD` → `ProposalRelaxSIMD`
    * `SIGN_EXTENSION_OPERATORS` → `ProposalSignExtensionOperators`
    * `SIMD` → `ProposalSIMD`
    * `TAIL_CALL` → `ProposalTailCall`
    * `THREADS` → `ProposalThreads`
    * `ValMut_Const` → `MutabilityConst`
    * `ValMut_Var` → `MutabilityVar`
    * `WASI` → `HostRegistrationWASI`
    * `Bindgen_return_array`, `Bindgen_return_i32`, `Bindgen_return_i64`, and `Bindgen_return_void` → removed with `VM.ExecuteBindgen`
  * Variables:
    * `Result_Fail` → any other error from a `HostFunc`
    * `Result_Success` → a nil error
    * `Result_Terminate` → `ErrTerminate`
  * Methods:
    * `AST.ListExports` → `ASTModule.Exports`
    * `AST.ListImports` → `ASTModule.Imports`
    * `Async.GetResult` → `Async.Result`
    * `Async.WaitFor` → `Async.WaitTimeout`, which takes a `time.Duration`
    * `CallingFrame.GetExecutor` → `CallFrame.Executor`
    * `CallingFrame.GetMemoryByIndex` → `CallFrame.Memory`
    * `CallingFrame.GetModule` → `CallFrame.Module`
    * `Compiler.Compile` → `Compiler.CompileFile`
    * `Compiler.CompileBuffer` → `Compiler.CompileBytes`
    * `Configure.AddConfig` → `Config.AddProposal` or `Config.AddHostRegistration`
    * `Configure.GetCompilerOptimizationLevel` → `Config.CompilerOptLevel`
    * `Configure.GetCompilerOutputFormat` → `Config.CompilerOutputFormat`
    * `Configure.GetMaxMemoryPage` → `Config.MaxMemoryPages`
    * `Configure.HasConfig` → `Config.HasProposal` or `Config.HasHostRegistration`
    * `Configure.IsCompilerDumpIR` → `Config.IsCompilerDumpIR`
    * `Configure.IsCompilerGenericBinary` → `Config.IsCompilerGenericBinary`
    * `Configure.IsForceInterpreter` → `Config.RunMode`
    * `Configure.IsStatisticsCostMeasuring` → `Config.IsCostMeasuring`
    * `Configure.IsStatisticsInstructionCounting` → `Config.IsInstructionCounting`
    * `Configure.IsStatisticsTimeMeasuring` → `Config.IsTimeMeasuring`
    * `Configure.RemoveConfig` → `Config.RemoveProposal` or `Config.RemoveHostRegistration`
    * `Configure.SetCompilerDumpIR` → `Config.SetCompilerDumpIR`
    * `Configure.SetCompilerGenericBinary` → `Config.SetCompilerGenericBinary`
    * `Configure.SetCompilerOptimizationLevel` → `Config.SetCompilerOptLevel`
    * `Configure.SetCompilerOutputFormat` → `Config.SetCompilerOutputFormat`
    * `Configure.SetForceInterpreter` → `Config.SetRunMode`
    * `Configure.SetMaxMemoryPage` → `Config.SetMaxMemoryPages`
    * `Configure.SetStatisticsCostMeasuring` → `Config.SetCostMeasuring`
    * `Configure.SetStatisticsInstructionCounting` → `Config.SetInstructionCounting`
    * `Configure.SetStatisticsTimeMeasuring` → `Config.SetTimeMeasuring`
    * `ExportType.GetExternalName` → `ExportType.ExternalName`
    * `ExportType.GetExternalType` → `ExportType.ExternalType`
    * `ExportType.GetExternalValue` → `ExportType.FunctionType`, `ExportType.TableType`, `ExportType.MemoryType`, `ExportType.GlobalType`, or `ExportType.TagType`
    * `ExternRef.GetRef` → `ExternRef.Get`, or `Value.ExternRef` for an externref that a call returns or a callback gets, which is a `Value`
    * `FuncRef.GetRef` → `Value.FuncRef`
    * `Function.GetFunctionType` → `Function.Type`
    * `FunctionType.GetParameters` → `FunctionType.Params`
    * `FunctionType.GetParametersLength` → `FunctionType.ParamCount`
    * `FunctionType.GetReturns` → `FunctionType.Results`
    * `FunctionType.GetReturnsLength` → `FunctionType.ResultCount`
    * `Global.GetGlobalType` → `Global.Type`
    * `Global.GetValue` → `Global.Get` or `Global.GetVal`
    * `Global.SetValue` → `Global.Set` or `Global.SetVal`
    * `GlobalType.GetMutability` → `GlobalType.Mutability`
    * `GlobalType.GetValType` → `GlobalType.ValType`
    * `ImportType.GetExternalName` → `ImportType.ExternalName`
    * `ImportType.GetExternalType` → `ImportType.ExternalType`
    * `ImportType.GetExternalValue` → `ImportType.FunctionType`, `ImportType.TableType`, `ImportType.MemoryType`, `ImportType.GlobalType`, or `ImportType.TagType`
    * `ImportType.GetModuleName` → `ImportType.ModuleName`
    * `Limit.GetMax` → the field `Limits.Max`
    * `Limit.GetMin` → the field `Limits.Min`
    * `Limit.HasMax` → the field `Limits.HasMax`
    * `Limit.IsShared` → the field `Limits.Shared`
    * `Loader.LoadBuffer` → `Loader.ParseBytes`
    * `Loader.LoadFile` → `Loader.ParseFile`
    * `Memory.GetData` → `Memory.Get`
    * `Memory.GetMemoryType` → `Memory.Type`
    * `Memory.GetPageSize` → `Memory.Pages`
    * `Memory.GrowPage` → `Memory.Grow`
    * `Memory.SetData` → `Memory.Set`
    * `MemoryType.GetLimit` → `MemoryType.Limits`
    * `Module.GetName` → `Module.Name`
    * `Module.InitWasi` → `Module.InitWASI` with a `WASIConfig`
    * `Module.InitWasmEdgeProcess` → removed, because WasmEdge no longer provides the `wasmedge_process` plug-in
    * `Module.ListFunction` → `Module.FunctionNames`
    * `Module.ListGlobal` → `Module.GlobalNames`
    * `Module.ListMemory` → `Module.MemoryNames`
    * `Module.ListTable` → `Module.TableNames`
    * `Module.ListTag` → `Module.TagNames`
    * `Module.WasiGetExitCode` → `Module.WASIExitCode`
    * `Plugin.ListModule` → `Plugin.ModuleNames`
    * `Result.Error` → `Error.Error`
    * `Result.GetCode` → `Error.Code`, which returns another number for most errors
    * `Result.GetErrorCategory` → `Error.Category`
    * `Statistics.GetInstrCount` → `Statistics.InstrCount`
    * `Statistics.GetInstrPerSecond` → `Statistics.InstrPerSecond`
    * `Statistics.GetTotalCost` → `Statistics.TotalCost`
    * `Store.ListModule` → `Store.ModuleNames`
    * `Table.GetData` → `Table.Get`
    * `Table.GetSize` → `Table.Size`
    * `Table.GetTableType` → `Table.Type`
    * `Table.SetData` → `Table.Set`
    * `TableType.GetLimit` → `TableType.Limits`
    * `TableType.GetRefType` → `TableType.RefType`
    * `Tag.GetTagType` → `Tag.Type`
    * `TagType.GetFunctionType` → `TagType.FunctionType`
    * `V128.GetVal` → `V128.Uint64Parts`
    * `VM.AsyncRunWasmAST` → `VM.AsyncRunAST`
    * `VM.AsyncRunWasmBuffer` → `VM.AsyncRunBytes`
    * `VM.AsyncRunWasmFile` → `VM.AsyncRunFile`
    * `VM.ExecuteBindgen` → removed
    * `VM.ExecuteBindgenRegistered` → removed
    * `VM.GetActiveModule` → `VM.ActiveModule`
    * `VM.GetExecutor` → `VM.Executor`
    * `VM.GetFunctionList` → `VM.ExportedFunctions`
    * `VM.GetFunctionType` → `VM.FunctionType`
    * `VM.GetFunctionTypeRegistered` → `VM.RegisteredFunctionType`
    * `VM.GetImportModule` → `VM.ImportModule` or `VM.WASIModule`
    * `VM.GetLoader` → `VM.Loader`
    * `VM.GetRegisteredModule` → `VM.RegisteredModule`
    * `VM.GetStatistics` → `VM.Statistics`
    * `VM.GetStore` → `VM.Store`
    * `VM.GetValidator` → `VM.Validator`
    * `VM.ListRegisteredModule` → `VM.RegisteredModuleNames`
    * `VM.LoadWasmAST` → `VM.LoadAST`
    * `VM.LoadWasmBuffer` → `VM.LoadBytes`
    * `VM.LoadWasmFile` → `VM.LoadFile`
    * `VM.RegisterWasmBuffer` → `VM.RegisterBytes`
    * `VM.RegisterWasmFile` → `VM.RegisterFile`
    * `VM.RunWasmAST` → `VM.RunAST`
    * `VM.RunWasmBuffer` → `VM.RunBytes`
    * `VM.RunWasmFile` → `VM.RunFile`
    * `ValMut.String` → `Mutability.String`
    * `ValType.IsEqual` → `ValType.Equal`

Features:

* Added cancellation and timeouts through a `context.Context`: `VM.ExecuteContext`, `VM.ExecuteRegisteredContext`, `VM.RunFileContext`, `VM.RunBytesContext`, `VM.RunASTContext`, `Executor.InvokeContext`, and `Async.WaitContext`.
* Compiled code uses WasmEdge's default of no cancellation checks. Pass `WithCompilerInterruptible(true)` to the AOT compiler or JIT VM configuration to enable them at a performance cost.
* Added configuration APIs of WasmEdge 0.19.0: `Standard` (`StandardWasm1`, `StandardWasm2`, `StandardWasm3`), `RunMode` (`RunModeInterpreter`, `RunModeJIT`, `RunModeAOT`, `RunModeLazyJIT`), `MaxTableSize`, `MaxStackSize`, `AllowAFUNIX`, and `CompilerInterruptible`.
* Added structured logging: `SetLogLevel`, `SetLogCallback`, and `SetSlogLogger` for `log/slog`.
* Added these APIs:
  * `Loader.Serialize`
  * `NewModuleWithData` and `Module.HostData`
  * `NewTableWithInit`
  * custom stdio file descriptors in `WASIConfig`
  * `VM.RegisterModuleWithAlias` and `Executor.RegisterImportWithAlias`
  * `VM.DeleteRegisteredModule`
  * `Plugin.Name`
  * `InitWASINN`
  * experimental `Executor` hooks that run before and after host functions
* Updated Bazel (`MODULE.bazel`) and the GitHub Actions CI to Go 1.27 and WasmEdge 0.19.0. Bazel checks the SHA256 of the C SDK archive for each platform.
* Added the official runnable examples under `./examples`: `fibonacci`, `aot_compile`, `run_modes`, `host_func`, `linear_memory`, `externref`, `wasi`, `threads`, and `async_cancel`. They replace the external `WasmEdge-go-examples` repository.

### v0.14.0 (2025-02-14)

Breaking Changes:

* Removed `wasmedge.ValType` and `wasmedge.RefType` const values, and introduce the `wasmedge.ValType` struct.
  * Added the `wasmedge.NewValTypeI32()` API to replace the `wasmedge.ValType_I32` const value.
  * Added the `wasmedge.NewValTypeI64()` API to replace the `wasmedge.ValType_I64` const value.
  * Added the `wasmedge.NewValTypeF32()` API to replace the `wasmedge.ValType_F32` const value.
  * Added the `wasmedge.NewValTypeF64()` API to replace the `wasmedge.ValType_F64` const value.
  * Added the `wasmedge.NewValTypeV128()` API to replace the `wasmedge.ValType_V128` const value.
  * Added the `wasmedge.NewValTypeFuncRef()` API to replace the `wasmedge.ValType_FuncRef` const value.
  * Added the `wasmedge.NewValTypeExternRef()` API to replace the `wasmedge.ValType_ExterunRef` const value.
  * Added the `(*wasmedge.ValType).IsEqual()` API to compare the equivalent of two value types.
  * Added the `(*wasmedge.ValType).IsI32()` API to specify the value type is `i32` or not.
  * Added the `(*wasmedge.ValType).IsI64()` API to specify the value type is `i64` or not.
  * Added the `(*wasmedge.ValType).IsF32()` API to specify the value type is `f32` or not.
  * Added the `(*wasmedge.ValType).IsF64()` API to specify the value type is `f64` or not.
  * Added the `(*wasmedge.ValType).IsV128()` API to specify the value type is `v128` or not.
  * Added the `(*wasmedge.ValType).IsFuncRef()` API to specify the value type is `funcref` or not.
  * Added the `(*wasmedge.ValType).IsExternRef()` API to specify the value type is `externref` or not.
  * Added the `(*wasmedge.ValType).IsRef()` API to specify the value type is a reference type or not.
  * Added the `(*wasmedge.ValType).IsRefNull()` API to specify the value type is a nullable reference type or not.
* Updated the supported WASM proposals.
  * Added the `wasmedge.Proposal.GC`.
  * Added the `wasmedge.Proposal.RELAXED_SIMD`.
  * Added the `wasmedge.Proposal.COMPONENT_MODEL`.
* Added the error return in `(*wasmedge.Global).SetValue()` API.
* Applied the new `wasmedge.ValType` struct to all related APIs.
  * `wasmedge.NewFunctionType()` accepts the new `[]*wasmedge.ValType` for parameters now.
  * `(*wasmedge.FunctionType).GetParameters()` returns the new `[]*wasmedge.ValType` now.
  * `(*wasmedge.FunctionType).GetReturns()` returns the new `[]*wasmedge.ValType` now.
  * `wasmedge.NewTableType()` accepts the new `*wasmedge.ValType` instead of `wasmedge.RefType` for parameters now.
  * `(*wasmedge.TableType).GetRefType()` returns the new `*wasmedge.ValType` now.
  * `wasmedge.NewGlobalType()` accepts the new `*wasmedge.ValType` for parameters now.
  * `(*wasmedge.GlobalType).GetValType()` returns the new `*wasmedge.ValType` now.

Features:

* Updated to the [WasmEdge 0.14.0](https://github.com/WasmEdge/WasmEdge/releases/tag/0.14.0).
* Added the new `(*wasmedge.Compiler).CompileBuffer()` API for compiling WASM from buffer.
* Added the tag type and tag instance for the exception-handling proposal.
  * Added the `wasmedge.ExternType_Tag` const value.
  * Added the `wasmedge.TagType` struct for tag type.
  * Added the `(*wasmedge.TagType).GetFunctionType()` API.
  * Added the `wasmedge.Tag` struct for tag instance.
  * Added the `(*wasmedge.Tag).GetTagType()` API.
  * Added the `(*wasmedge.Module).FindTag()` API to retrieve exported tag instances from a module instance.
  * Added the `(*wasmedge.Module).ListTag()` API to list all exported tag instance names from a module instance.
### v0.13.5 (2025-02-04)

This is the internal fix for WasmEdge.

Features:

* Updated to the [WasmEdge 0.13.5](https://github.com/WasmEdge/WasmEdge/releases/tag/0.13.5).

### v0.13.4 (2023-09-05)

This is the internal fix for WasmEdge.

Features:

* Updated to the [WasmEdge 0.13.4](https://github.com/WasmEdge/WasmEdge/releases/tag/0.13.4).

### v0.13.3 (2023-09-05)

This is the internal fix for WasmEdge.

Features:

* Updated to the [WasmEdge 0.13.3](https://github.com/WasmEdge/WasmEdge/releases/tag/0.13.3).

### v0.13.2 (2023-07-26)

This is the internal fix for WasmEdge.

Features:

* Updated to the [WasmEdge 0.13.2](https://github.com/WasmEdge/WasmEdge/releases/tag/0.13.2).

### v0.13.1 (2023-07-25)

This is the internal fix for WasmEdge.

Features:

* Updated to the [WasmEdge 0.13.1](https://github.com/WasmEdge/WasmEdge/releases/tag/0.13.1).

### v0.13.0 (2023-07-19)

Breaking Changes:

* Removed the WasmEdge extensions related APIs. Replaced by the corresponding plug-ins.
  * Removed `wasmedge.NewImageModule()` API.
  * Removed `wasmedge.NewTensorflowModule()` API.
  * Removed `wasmedge.NewTensorflowLiteModule()` API.
* Fixed the `(wasmedge.Executor).Invoke()` API to remove the first `wasmedge.Store` parameter.
* Added `wasmedge.RunWasmEdgeUnifiedCLI()` API.
* Added `wasmedge.AsyncInvoke()` API.

Features:

* Updated to the [WasmEdge 0.13.0](https://github.com/WasmEdge/WasmEdge/releases/tag/0.13.0).

### v0.12.1 (2023-06-28)

Features:

* Updated to the [WasmEdge 0.12.1](https://github.com/WasmEdge/WasmEdge/releases/tag/0.12.1).

### v0.12.0 (2023-03-25)

Breaking Changes:

* `WasmEdge` updated. Please install the `WasmEdge 0.12.0` or newer version.
* Removed the plug-in related module instance creation functions.
  * Developers can use the `wasmedge.Plugin` related APIs to find the plug-in and create the module instances.
  * Removed the `wasmedge.NewWasiNNModule()` API.
  * Removed the `wasmedge.NewWasiCryptoCommonModule()` API.
  * Removed the `wasmedge.NewWasiCryptoAsymmetricCommonModule()` API.
  * Removed the `wasmedge.NewWasiCryptoKxModule()` API.
  * Removed the `wasmedge.NewWasiCryptoSignaturesModule()` API.
  * Removed the `wasmedge.NewWasiCryptoSymmetricModule()` API.
  * Removed the `wasmedge.NewWasmEdgeProcessModule()` API.
* Removed the plug-in related `wasmedge.HostRegistration` const values.
  * The `wasmedge.VM` object will automatically load the module instances of the plug-ins.
  * Removed the `wasmedge.WasmEdge_PROCESS`.
  * Removed the `wasmedge.WasiNN`.
  * Removed the `wasmedge.WasiCrypto_Common`.
  * Removed the `wasmedge.WasiCrypto_AsymmetricCommon`.
  * Removed the `wasmedge.WasiCrypto_Kx`.
  * Removed the `wasmedge.WasiCrypto_Signatures`.
  * Removed the `wasmedge.WasiCrypto_Symmetric`.

Features:

* Updated to the [WasmEdge 0.12.0](https://github.com/WasmEdge/WasmEdge/releases/tag/0.12.0).
* Added new APIs.
  * Added the `(*wasmedge.Module).GetName()` API to retrieve the module instance exported name.
  * Added the plug-in related APIs.
    * Added the `wasmedge.Plugin` struct.
    * Added the `wasmedge.LoadPluginFromPath()` API.
    * Added the `wasmedge.ListPlugins()` API.
    * Added the `wasmedge.FindPlugin()` API.
    * Added the `(*wasmedge.Plugin).ListModule()` API.
    * Added the `(*wasmedge.Plugin).CreateModule()` API.

### v0.11.2 (2022-11-03)

Breaking Changes:

* `WasmEdge` updated. Please install the `WasmEdge 0.11.2` or newer version.

Features:

* Updated to the [WasmEdge 0.11.2](https://github.com/WasmEdge/WasmEdge/releases/tag/0.11.2).
* Added new APIs.
  * Added `wasmedge.SetLogOff()` to turn off the logging.
  * Added `(*wasmedge.Configure).SetForceInterpreter()` to set the forcibly interpreter mode in configuration.
  * Added `(*wasmedge.Configure).IsForceInterpreter()` to retrieve the forcibly interpreter mode setting in configuration.

### v0.11.1 (2022-10-28)

Breaking Changes:

* `WasmEdge` updated. Please install the `WasmEdge 0.11.1` or newer version.

Features:

* Updated to the [WasmEdge 0.11.1](https://github.com/WasmEdge/WasmEdge/releases/tag/0.11.1).

### v0.11.0 (2022-08-31)

Breaking Changes:

* `WasmEdge` updated. Please install the `WasmEdge 0.11.0` or newer version.
* `CallingFrame` in host functions.
  * The second parameter of host functions are replaced by `CallingFrame`.
  * Developers can use the `(*wasmedge.CallingFrame).GetExecutor()` to get the currently used executor.
  * Developers can use the `(*wasmedge.CallingFrame).GetModule()` to get the module instance on the top frame of the stack.
  * Developers can use the `(*wasmedge.CallingFrame).GetMemoryByIndex()` to get the memory instance by index.
  * For simply getting the memory index as previous, developers can use the `GetMemoryByIndex(0)`.

Features:

* Updated to the [WasmEdge 0.11.0](https://github.com/WasmEdge/WasmEdge/releases/tag/0.11.0).
* Supported user-defined error codes.
  * Developers can use the `wasmedge.NewResult()` API to create and return the result with user-defined error code.

### v0.10.1 (2022-08-02)

Fixed issues:

* Supported the platforms with only `tensorflow-lite`. Please build with the `tensorflowlite` tags: `go build --tags tensorflowlite`.

Features:

* Updated to the [WasmEdge 0.10.1](https://github.com/WasmEdge/WasmEdge/releases/tag/0.10.1).
* Supported the `threads` proposal and its data structures.

### v0.10.0 (2022-05-26)

Breaking Changes:

* `WasmEdge` updated. Please install the `WasmEdge 0.10.0` or newer version.
* The `Module`-based resource management.
  * The `Executor` will output a `Module` instance after instantiation now. Developers have the responsibility to destroy them by `(*wasmedge.Module).Release()` API.
  * Merged the `ImportObject` into the `Module`.
  * Removed the `ImportObject` structure.
* `FuncRef` mechanism changes.
  * For the better performance and security, the `FuncRef` related APIs used the `*wasmedge.Function` for the parameters and returns.
* API changes.
  * `wasmedge.NewFuncRef()` is changed to use the `*Function` as it's argument.
  * Added `(wasmedge.FuncRef).GetRef()` to retrieve the `*Function`.
  * Renamed `wasmedge.NewImportObject()` to `wasmedge.NewModule()`.
  * Renamed `(*wasmedge.ImportObject).Release()` to `(*wasmedge.Module).Release()`.
  * Renamed `(*wasmedge.ImportObject).AddFunction()` to `(*wasmedge.Module).AddFunction()`.
  * Renamed `(*wasmedge.ImportObject).AddTable()` to `(*wasmedge.Module).AddTable()`.
  * Renamed `(*wasmedge.ImportObject).AddMemory()` to `(*wasmedge.Module).AddMemory()`.
  * Renamed `(*wasmedge.ImportObject).AddGlobal()` to `(*wasmedge.Module).AddGlobal()`.
  * Renamed `(*wasmedge.ImportObject).NewWasiImportObject()` to `(*wasmedge.Module).NewWasiModule()`.
  * Renamed `(*wasmedge.ImportObject).NewWasmEdgeProcessImportObject()` to `(*wasmedge.Module).NewWasmEdgeProcessModule()`.
  * Renamed `(*wasmedge.ImportObject).InitWASI()` to `(*wasmedge.Module).InitWASI()`.
  * Renamed `(*wasmedge.ImportObject).InitWasmEdgeProcess()` to `(*wasmedge.Module).InitWasmEdgeProcess()`.
  * Renamed `(*wasmedge.ImportObject).WasiGetExitCode()` to `(*wasmedge.Module).WasiGetExitCode`.
  * Renamed `(*wasmedge.VM).RegisterImport()` to `(*wasmedge.VM).RegisterModule()`.
  * Renamed `(*wasmedge.VM).GetImportObject()` to `(*wasmedge.VM).GetImportModule()`.
  * `(*wasmedge.Store).ListFunction()` and `(*wasmedge.Store).ListFunctionRegistered()` is replaced by `(*wasmedge.Module).ListFunction()`.
  * `(*wasmedge.Store).ListTable()` and `(*wasmedge.Store).ListTableRegistered()` is replaced by `(*wasmedge.Module).ListTable()`.
  * `(*wasmedge.Store).ListMemory()` and `(*wasmedge.Store).ListMemoryRegistered()` is replaced by `(*wasmedge.Module).ListMemory()`.
  * `(*wasmedge.Store).ListGlobal()` and `(*wasmedge.Store).ListGlobalRegistered()` is replaced by `(*wasmedge.Module).ListGlobal()`.
  * `(*wasmedge.Store).FindFunction()` and `(*wasmedge.Store).FindFunctionRegistered()` is replaced by `(*wasmedge.Module).FindFunction()`.
  * `(*wasmedge.Store).FindTable()` and `(*wasmedge.Store).FindTableRegistered()` is replaced by `(*wasmedge.Module).FindTable()`.
  * `(*wasmedge.Store).FindMemory()` and `(*wasmedge.Store).FindMemoryRegistered()` is replaced by `(*wasmedge.Module).FindMemory()`.
  * `(*wasmedge.Store).FindGlobal()` and `(*wasmedge.Store).FindGlobalRegistered()` is replaced by `(*wasmedge.Module).FindGlobal()`.
* Temporarily removed the `wasmedge_process` related APIs for supporting plug-in architecture in the future.
  * Removed the `(*wasmedge.Module).NewWasmEdgeProcessModule()` API.
  * Removed the `(*wasmedge.Module).InitWasmEdgeProcess()` API.

Features:

* Updated to the [WasmEdge 0.10.0](https://github.com/WasmEdge/WasmEdge/releases/tag/0.10.0).

Documentation:

* Updated the [documentation](https://wasmedge.org/book/en/embed/go/ref.html).

### v0.9.2 (2022-02-11)

This version is the bug fixing for `WasmEdge-go v0.9.1`, and the version `v0.9.1` is retracted.
Developers should install the [WasmEdge 0.9.1](https://github.com/WasmEdge/WasmEdge/releases/tag/0.9.1) for using this package.

Fixed issues:

* Fixed the lost headers.

Features:

* Updated to the [WasmEdge 0.9.1](https://github.com/WasmEdge/WasmEdge/releases/tag/0.9.1).
* Added the new APIs.
  * Added the `Async` struct for asynchronize function execution.
    * Added `(*Async).WaitFor` API.
    * Added `(*Async).Cancel` API.
    * Added `(*Async).GetResult` API.
    * Added `(*Async).Release` API.
  * Added the asynchronize function execution in `VM`.
    * Added `(*VM).AsyncRunWasmFile` API.
    * Added `(*VM).AsyncRunWasmBuffer` API.
    * Added `(*VM).AsyncRunWasmAST` API.
    * Added `(*VM).AsyncExecute` API.
    * Added `(*VM).AsyncExecuteRegistered` API.
* Synchronized and Updated the `Proposal` order with `WasmEdge 0.9.1`.

### v0.9.1 (2022-02-10) (Retract)

Features:

* Updated to the [WasmEdge 0.9.1](https://github.com/WasmEdge/WasmEdge/releases/tag/0.9.1).
* Added the new APIs.
  * Added the `Async` struct for asynchronize function execution.
    * Added `(*Async).WaitFor` API.
    * Added `(*Async).Cancel` API.
    * Added `(*Async).GetResult` API.
    * Added `(*Async).Release` API.
  * Added the asynchronize function execution in `VM`.
    * Added `(*VM).AsyncRunWasmFile` API.
    * Added `(*VM).AsyncRunWasmBuffer` API.
    * Added `(*VM).AsyncRunWasmAST` API.
    * Added `(*VM).AsyncExecute` API.
    * Added `(*VM).AsyncExecuteRegistered` API.
* Synchronized and Updated the `Proposal` order with `WasmEdge 0.9.1`.

### v0.9.0 (2021-12-09)

Breaking Changes:

* `WasmEdge` updated. Please install the `WasmEdge 0.9.0` or newer version.
* Resource releasing behavior changes.
  * Renamed the `Delete` functions into `Release`.
  * Developers should call the `Release` methods of objects that created by themselves to release resources.
* API changes.
  * AST
    * Renamed `(*AST).Delete` to `(*AST).Release`.
  * Limit
    * Removed `(*Limit).WithMaxVal`.
  * Configure
    * Renamed `(*Configure).Delete` to `(*Configure).Release`.
    * Renamed `(*Configure).SetCompilerInstructionCounting` to `(*Configure).SetStatisticsInstructionCounting`.
    * Renamed `(*Configure).IsCompilerInstructionCounting` to `(*Configure).IsStatisticsInstructionCounting`.
    * Renamed `(*Configure).SetCompilerCostMeasuring` to `(*Configure).SetStatisticsCostMeasuring`.
    * Renamed `(*Configure).IsCompilerCostMeasuring` to `(*Configure).IsStatisticsCostMeasuring`.
  * Statistics
    * Renamed `(*Statistics).Delete` to `(*Statistics).Release`.
  * Compiler
    * Renamed `(*Compiler).Delete` to `(*Compiler).Release`.
  * Loader
    * Renamed `(*Loader).Delete` to `(*Loader).Release`.
  * Validator
    * Renamed `(*Validator).Delete` to `(*Validator).Release`.
  * Interpreter: Renamed `Interpreter` to `Executor`
    * Renamed `NewInterpreter` to `NewExecutor`.
    * Renamed `NewInterpreterWithConfig` to `NewExecutorWithConfig`.
    * Renamed `NewInterpreterWithStatistics` to `NewExecutorWithStatistics`.
    * Renamed `NewInterpreterWithConfigAndStatistics` to `NewExecutorWithConfigAndStatistics`.
    * Renamed `(*Interpreter).Instantiate` to `(*Executor).Instantiate`.
    * Renamed `(*Interpreter).RegisterImport` to `(*Executor).RegisterImport`.
    * Renamed `(*Interpreter).RegisterModule` to `(*Executor).RegisterModule`.
    * Renamed `(*Interpreter).Invoke` to `(*Executor).Invoke`.
    * Renamed `(*Interpreter).InvokeRegistered` to `(*Executor).InvokeRegistered`.
    * Renamed `(*Interpreter).Delete` to `(*Executor).Release`.
  * Store
    * Renamed `(*Store).Delete` to `(*Store).Release`.
  * ImportObject
    * Removed the `additional` column in `NewImportObject`. The additional data to set into host functions are in the `NewFunction` now.
    * Removed the `dirs` column in `NewWasiImportObject` and `InitWasi`. Please combine the `dirs` list into the `preopens`.
    * Renamed `(*ImportObject).Delete` to `(*ImportObject).Release`.
    * Renamed `(*ImportObject).AddHostFunction` to `(*ImportObject).AddFunction`.
  * Instances
    * Merged `HostFunction` into `Function`.
    * Renamed `NewHostFunction` to `NewFunction`.
    * Renamed `(*HostFunction).Delete` to `(*Function).Release`.
    * Added the `additional` column in `NewFunction`.
    * Modified the `NewTable` API.
    * Renamed `(*Table).Delete` to `(*Table).Release`.
    * Modified the `NewMemory` API.
    * Renamed `(*Memory).Delete` to `(*Memory).Release`.
    * Modified the `NewGlobal` API.
    * Renamed `(*Global).Delete` to `(*Global).Release`.

Features:

* Updated to the [WasmEdge 0.9.0](https://github.com/WasmEdge/WasmEdge/releases/tag/0.9.0).
  * Added the new APIs.
* Added the CI for testing with [WasmEdge-go-examples](https://github.com/second-state/WasmEdge-go-examples/).

Fixed issues:

* Fixed the bugs in the load-WASM-from-buffer functions.
* Fixed the bugs in bindgen execution functions.
* Fixed the memory issue in `(*Memory).GetData`. Wrap the memory instead of copying.

Documentation:

* Updated the installation guide.
* Added the [quick start guide](https://github.com/second-state/WasmEdge-go/blob/master/docs/go_api.md).

### v0.8.2 (2021-09-09)

Features:

* Updated to the [WasmEdge 0.8.2](https://github.com/WasmEdge/WasmEdge/releases/tag/0.8.2).
* Added the CI for build testing with every tags.

Fixed issues:

* Fixed the GC slice in host function implementation.

Docmentation:

* Added the golang version notification.
* Added the example links.

### v0.8.1 (2021-06-25)

Features:

* Updated to the [WasmEdge 0.8.1](https://github.com/WasmEdge/WasmEdge/releases/tag/0.8.1).
* WasmEdge Golang binding for C API
  * Added the new APIs about compiler options.
  * Added the new APIs about `wasmedge_process` settings.

### v0.8.0 (2021-06-01)

Features:

* WasmEdge Golang binding for C API
  * Please refer to the [README](https://github.com/second-state/WasmEdge-go/blob/master/README.md) for installation.
  * Update to the [WasmEdge 0.8.0](https://github.com/WasmEdge/WasmEdge/releases/tag/0.8.0).
* WasmEdge-go for tensorflow extension
  * The extension of [WasmEdge-tensorflow](https://github.com/second-state/WasmEdge-tensorflow) for supplying the tensorflow related host functions.
  * Please refer to the [MTCNN](https://github.com/second-state/WasmEdge-go-examples/tree/master/go_mtcnn) example.
* WasmEdge-go for image extension
  * The extension of [WasmEdge-image](https://github.com/second-state/WasmEdge-image) for supplying the image related host functions.
* Wasm-bindgen for Golang
  * Support Wasm-bindgen in WasmEdge-go.
  * Please refer to the [BindgenFuncs](https://github.com/second-state/WasmEdge-go-examples/tree/master/go_BindgenFuncs) example.
