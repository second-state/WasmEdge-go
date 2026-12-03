# WasmEdge-go Examples

This directory contains all the official `WasmEdge-go` examples. CI runs them with **Go 1.27** and **WasmEdge 0.18.1**, and compares the output of each example with its `expected_output.txt`. Each example is self-contained: it needs no guest toolchain and no other repository.

## Examples Overview

| Example | Description | Key APIs |
| :--- | :--- | :--- |
| [`fibonacci`](./fibonacci/main.go) | Load, validate, instantiate, and invoke a WebAssembly Fibonacci function | `NewVM`, `LoadBytes`, `Execute`, `(Value).MustGet[int32]` |
| [`aot_compile`](./aot_compile/main.go) | Compile WebAssembly bytes to the universal AOT format, and run the result in `RunModeAOT` | `NewCompiler`, `CompileBytes`, `WithCompilerOutputFormat`, `WithRunMode` |
| [`run_modes`](./run_modes/main.go) | Run the same module in the interpreter and the JIT and lazy JIT compilers | `WithRunMode`, `RunModeJIT`, `RunModeLazyJIT`, `RunBytes` |
| [`host_func`](./host_func/main.go) | Expose Go closures as WebAssembly host functions, and get their Go errors back through the guest code | `NewModule`, `NewFunction`, `RegisterModule`, `errors.Is` |
| [`linear_memory`](./linear_memory/main.go) | Write a byte buffer to WebAssembly linear memory, change it in place with guest code, and read it back | `ActiveModule`, `FindMemory`, `Memory.Set`, `Memory.Get` |
| [`externref`](./externref/main.go) | Pass opaque Go structs through WebAssembly as `externref` values | `WithProposals(ProposalReferenceTypes)`, `NewExternRef`, `ExternRefVal` |
| [`wasi`](./wasi/main.go) | Set the WASI arguments and environment, and capture stdout through a pipe on Unix | `NewWASIModule`, `WASIConfig`, `WASIExitCode` |
| [`threads`](./threads/main.go) | Run guest code on more than one goroutine at the same time, with atomic operations on a shared linear memory | `ProposalThreads`, `NewSharedLimits`, `NewExecutor`, `NewStore` |
| [`async_cancel`](./async_cancel/main.go) | Stop a long call with `context.WithTimeout`, or with a cost limit | `AsyncExecute`, `WaitContext`, `Statistics`, `SetCostTable`, `SetCostLimit` |

## What the Examples Do Not Cover

The examples build their WebAssembly modules in Go, in [`internal/wasmfixtures`](./internal/wasmfixtures/fixtures.go). Thus, they need no guest toolchain. But they do not run a module from a toolchain such as Rust or TinyGo. Such a module has its own memory layout, WASI start code, and exports.

The examples also load no plug-ins, because CI installs WasmEdge without plug-ins. The test suite checks only that it cannot find a plug-in that does not exist. No test calls `LoadPluginFromPath`, `FindPlugin`, or `Plugin.CreateModule` with a real plug-in.

[`aot_compile`](./aot_compile/main.go), [`run_modes`](./run_modes/main.go), and the test suite cover the compiled run modes.

## Run the Examples

### With `go run`

Install `libwasmedge` 0.18.1, and load its environment, for example with `source $HOME/.wasmedge/env`. Then run the examples:

```bash
go run ./examples/fibonacci
go run ./examples/aot_compile
go run ./examples/run_modes
go run ./examples/host_func
go run ./examples/linear_memory
go run ./examples/externref
go run ./examples/wasi
go run ./examples/threads
go run ./examples/async_cancel
```

### With Bazel

Bazel downloads Go `1.27.4` and the WasmEdge `0.18.1` C SDK itself. Run an example, or build all of them:

```bash
bazel run //examples/fibonacci --@rules_go//go/config:pure=false
bazel build //examples/... --@rules_go//go/config:pure=false
```
