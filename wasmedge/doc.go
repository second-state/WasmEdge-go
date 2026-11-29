// Package wasmedge provides idiomatic Go 1.27 bindings for the
// WasmEdge 0.18.1 C API.
//
// # Resource Management and Ownership
//
// These runtime objects own native WasmEdge resources and implement
// [io.Closer]:
//   - [VM], [Config], [Store], [Loader], [Validator], and [Executor]
//   - [ASTModule], [Module], [Function], [Table], [Memory], and [Global]
//   - [Statistics], [Compiler], and [Async]
//   - standalone type descriptors
//
// Release owned objects deterministically with `defer obj.Close()`. The
// binding also uses [runtime.AddCleanup] to register a GC safety net for
// owned native handles. An [ExternRef] owns no native resource, and it has no
// safety net. It keeps its Go value reachable until you close it.
//
// The safety net cannot collect a [VM] or [Module] that one of its own
// [HostFunc] callbacks refers to, for example through a closure. The reason
// is that the binding keeps each host function reachable while its module
// can call it. Close such an object explicitly.
//
// Close is idempotent. You can safely call it multiple times. A method that
// you call on a closed handle returns [ErrClosed]. It does not dereference
// freed C memory.
//
// Close waits for the calls that still use the resource. In a host callback,
// Close returns [ErrWrongVMWorkflow] instead, because the callback's own
// caller can be one of those calls.
//
// A borrowed view automatically keeps its parent Go wrapper alive. For
// example, a [Memory] from [Module.FindMemory] and a [Store] from [VM.Store]
// are borrowed views. A call of Close on a borrowed view invalidates only that
// view. Later calls on the view return [ErrClosed]. The parent of the view and
// the native resource stay open.
//
// These methods add a standalone instance to a host [Module]:
//   - [Module.AddFunction] adds a [Function].
//   - [Module.AddTable] adds a [Table].
//   - [Module.AddMemory] adds a [Memory].
//   - [Module.AddGlobal] adds a [Global].
//
// If the addition succeeds, ownership of the instance transfers to the
// [Module]. If the addition fails, for example after the module is finalized,
// the caller keeps ownership.
//
// # Function References and Callbacks
//
// A guest function accepts these non-null reference arguments only if they
// came from the module that the function belongs to:
//   - a funcref
//   - a reference to another guest object, such as a GC struct or array
//   - an externref that guest code made from one of these references with
//     extern.convert_any
//
// A reference came from the module in these cases:
//   - It is a result of one of the module's functions.
//   - You read it from one of the module's tables or globals.
//
// A table or global whose type names a concrete type index does not count.
// The reason is that an imported table or global uses the type indices of the
// module that exported it. A host callback can also pass the references that
// it receives to the functions that it finds through [CallFrame.Module].
//
// Such a reference fails with [ErrClosed] after one of these events:
//   - Its module closes.
//   - A run of the module's VM replaces the module.
//   - The callback that received the reference returns.
//
// A reference from anywhere else fails with [ErrInvalidArgument]. The reason
// is that the called module can keep the reference after its target is gone.
// A function that you take from a reference value fails with
// [ErrInvalidArgument] for every non-null reference argument. For example,
// the reference value can be one of these:
//   - a result
//   - an element of a table or global
//   - an argument of a host callback
//
// The binding cannot tell which module such a function belongs to. Find the
// function with [Module.FindFunction] instead.
//
// A non-null reference must also fit the parameter type. If it does not fit,
// the call fails with [ErrTypeMismatch]. A null reference for a parameter of
// a non-nullable type fails with [ErrNonNullRequired].
//
// The binding cannot tell which type a concrete type index names. Also,
// results have abstract types, such as struct. For these reasons, a result
// fits a parameter of an abstract type, such as structref. A result does not
// fit a parameter of a concrete struct type.
//
// Pass non-null Go funcrefs directly to standalone Go host functions through
// an [Executor]. You can also store them in standalone Go tables and globals.
// A stored reference keeps its function open until its slot is overwritten or
// the container is destroyed. A table's growth initializer stays alive until
// the table is destroyed. Transfers into a module require a container that
// holds no Go function references.
//
// A standalone Go host function also accepts a reference to a guest object
// while the module that the object came from is open. When that module is no
// longer open, the call fails with [ErrClosed].
//
// A table or global cannot store a non-null reference to another guest
// object, because the module that created the object owns it. An i31 is not
// an object, because WasmEdge keeps its value in the reference. Thus you can
// use an i31 anywhere that its type fits. This is also true for an i31 as an
// externref.
//
// A reference to a concrete type index counts as a reference to another guest
// object. The reason is that the C API cannot tell a function type index from
// a struct or array type index. For the same reason, a table or global of a
// concrete type index accepts these nulls:
//   - [NullFuncRef], a null function reference. If the index names a struct
//     or array type, the type tests of guest code reject this null.
//   - a null of any concrete type index. This is also true for a null that
//     another module typed. In that module, the index can name another type.
//     The type tests of guest code can then reject the null too.
//
// A parameter of a concrete type index also accepts such nulls.
//
// WasmEdge keeps a module alive while the modules that import from it are
// alive. References from other modules to its functions do not keep it
// alive. A module can put references to functions into another module. The
// functions can be its own functions or the functions of the modules that it
// imports from. The module can do this in these ways:
//   - in a table or a mutable reference global that it imports.
//   - as arguments of a function or tag that it imports from a guest module
//     or a plugin.
//   - as arguments of a function that it gets from such a module as a value.
//     For example, it can get the function from an imported global, or as
//     the result of an imported function.
//
// For this reason, [Module.Close] defers the native deletion of a module from
// [Executor.Instantiate] or [Executor.Register]. The deletion waits until no
// open module can reach any references that the module put in other modules.
// The deletion does not wait if a scan of the module code shows that the
// module can put references only in itself. The scan shows this if all of
// these conditions are true:
//   - The module does not write or export what it imports.
//   - The module cannot pass references that it gets from other modules
//     through an exported table, reference global, or function with a
//     reference result.
//   - The module passes no reference to a function that can belong to
//     another module.
//
// The scan counts GC and exception instructions as ways to put references
// outside the module. A [Loader] in [RunModeAOT] parses AOT code instead of
// function bodies. For such a loader, the scan reads the binary that the
// loader parses, or the binary that a native library embeds. A module whose
// binary the scan cannot read counts as one that can put references outside
// itself.
//
// A module reaches these modules:
//   - the modules that it imports from
//   - the modules that put references in it
//   - the modules that those modules reach
//
// The binding does not check other paths, such as these:
//   - references that a module stores in the GC objects of another module.
//   - modules that a VM instantiates.
//   - a module whose instantiation fails after it stored references. For
//     example, the instantiation can fail in the start function. WasmEdge
//     keeps only the last such module of a store. It keeps this module until
//     another instantiation in the store fails or the store is deleted.
//
// If such a module is deleted first, the references that it put in other
// modules remain. A call of such a reference crashes the process.
//
// VM operations that need the VM's executor reject reentry from the host
// callbacks of that VM with [ErrWrongVMWorkflow]. This is also true for the
// callbacks of a VM function that you invoke through another [Executor].
//
// In any host callback, asynchronous calls and the methods that take a
// [context.Context] return [ErrWrongVMWorkflow], because their guest code
// runs on another thread. The callbacks on that thread cannot tell that they
// reenter the caller of the original callback.
//
// A call can hold a lease on a module of a VM. For example, a call holds a
// lease on the module of a function reference that it passes. In any
// callback, an operation that needs to wait for such a lease fails with
// [ErrWrongVMWorkflow] instead. The reason is that the lease can belong to
// the callback's own caller. Use the callback's [CallFrame] to inspect the
// module that calls it, and the memory of that module.
//
// A callback must not wait for another goroutine that uses the same VM or
// Executor. When an operation waits for exclusive use, that goroutine queues
// behind the operation. At the same time, the operation waits for the
// callback to return.
//
// A callback also does not wait for the gate of another VM or Executor. The
// holder of that gate can wait for the caller of the callback. In a callback,
// an operation on another VM or Executor returns [ErrWrongVMWorkflow] while
// one of these holds its gate:
//   - an asynchronous call
//   - a call with a context
//   - a call in [RunModeLazyJIT]
//   - an operation that needs exclusive use
//
// If none of these holds the gate, the operation takes the gate ahead of the
// operations that wait for it.
//
// # Error Handling
//
// The binding returns native WasmEdge failures as [*Error] values. Such an
// error exposes both the [ErrCategory] and the [ErrCode]. It works with
// [errors.Is] and [errors.As]. For example,
// `errors.Is(err, wasmedge.ErrFuncNotFound)` or
// `errors.Is(err, wasmedge.ErrCostLimitExceeded)` matches specific runtime
// conditions. The binding preserves the Go errors that [HostFunc] callbacks
// return across the WebAssembly boundary. You can unwrap them with
// [errors.Is] and [errors.As].
//
// In compiled run modes, a nil dereference in Go code while guest code runs
// ends the process, unless the program calls [EnableFaultRouting]. See
// [RunMode].
//
// # Context and Cancellation
//
// These methods support standard [context.Context] cancellation and
// deadlines for executions that run for a long time:
//   - [VM.ExecuteContext]
//   - [VM.ExecuteRegisteredContext]
//   - [VM.RunFileContext]
//   - [VM.RunBytesContext]
//   - [VM.RunASTContext]
//   - [Executor.InvokeContext]
//   - [Async.WaitContext]
package wasmedge
