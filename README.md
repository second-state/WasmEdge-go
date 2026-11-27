# WasmEdge for Go

[WasmEdge](https://github.com/WasmEdge/WasmEdge) is a lightweight, high-performance, and extensible WebAssembly runtime for cloud-native, edge, and decentralized applications. `WasmEdge-go` provides idiomatic **Go 1.27** bindings for the **WasmEdge 0.19.0** C API.

## Requirements

- **Go**: `>= 1.27`. The binding uses the generic methods of Go 1.27, `runtime.AddCleanup`, `context.AfterFunc`, and `log/slog`.
- **Architecture**: 64-bit only. The Bazel SDK targets are Linux amd64/arm64, macOS arm64 and Windows amd64.
- **WasmEdge**: the `0.19.0` shared library (`libwasmedge`) and C headers (`wasmedge/wasmedge.h`)
- **CGO**: `CGO_ENABLED=1`

### Install WasmEdge 0.19.0

```bash
curl -sSf https://raw.githubusercontent.com/WasmEdge/WasmEdge/master/utils/install.sh | bash -s -- -v 0.19.0
source $HOME/.wasmedge/env
```

### Add `WasmEdge-go` to Your Project

```bash
go get github.com/second-state/WasmEdge-go@v0.19.0
```

## Quick Start

### Execute a WebAssembly Function

```go
package main

import (
	"fmt"
	"log"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

func main() {
	wasmedge.SetLogOff()

	cfg, err := wasmedge.NewConfig(
		wasmedge.WithStandard(wasmedge.StandardWasm3),
		wasmedge.WithWASI(),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer cfg.Close()

	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		log.Fatal(err)
	}
	defer vm.Close()

	rets, err := vm.RunFile("fibonacci.wasm", "fib", wasmedge.I32(10))
	if err != nil {
		log.Fatal(err)
	}
	// Get the result as an int32 with a generic method of Value (Go 1.27).
	fmt.Println("fib(10) =", rets[0].MustGet[int32]())
}
```

### Register Go Host Functions & Access Linear Memory

```go
hostMod, err := wasmedge.NewModule("env")
if err != nil {
	log.Fatal(err)
}
defer hostMod.Close()

sig, err := wasmedge.NewFunctionType(
	[]wasmedge.ValType{wasmedge.ValTypeI32(), wasmedge.ValTypeI32()},
	[]wasmedge.ValType{wasmedge.ValTypeI32()},
)
if err != nil {
	log.Fatal(err)
}
defer sig.Close()

fn, err := wasmedge.NewFunction(sig, func(cf *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
	offset := uint64(args[0].MustGet[uint32]())
	val := args[1].MustGet[int32]()

	mem, err := cf.Memory(0)
	if err != nil {
		return nil, err // Go errors unwrap cleanly via errors.Is / errors.As!
	}
	if err := mem.WriteVal[int32](offset, val); err != nil {
		return nil, err
	}
	return []wasmedge.Value{wasmedge.I32(val * 2)}, nil
}, 0)
if err != nil {
	log.Fatal(err)
}
if err := hostMod.AddFunction("write_and_double", fn); err != nil {
	log.Fatal(err)
}
```

### Cancel a Call with a Context

```go
ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
defer cancel()

_, err := vm.ExecuteContext(ctx, "compute", wasmedge.I64(1_000_000))
if errors.Is(err, context.DeadlineExceeded) {
	log.Println("execution timed out cleanly")
}
```

WasmEdge leaves cancellation checks off by default, including for `NewCompiler(nil)`.
To allow cancellation of compiled code, pass `wasmedge.WithCompilerInterruptible(true)`
when configuring the AOT compiler or the JIT VM. These checks can slow execution.
Cancellation is cooperative. These items can delay a call past its deadline:

- a precompiled module without stop checks
- a host callback that blocks
- native setup

Before the binding frees resources, it waits until the native code completes.

## Examples

The [`./examples`](./examples/README.md) directory contains self-contained examples that you can run:

- [`examples/fibonacci`](./examples/fibonacci/main.go) — Call a WebAssembly function, and get a typed result with a generic method of `Value`
- [`examples/aot_compile`](./examples/aot_compile/main.go) — Compile a module ahead of time (AOT), and run it in `RunModeAOT`
- [`examples/run_modes`](./examples/run_modes/main.go) — Run the same module in the interpreter, JIT, and lazy JIT run modes
- [`examples/host_func`](./examples/host_func/main.go) — Write host functions as Go closures, and get their Go `error` back through the guest code
- [`examples/linear_memory`](./examples/linear_memory/main.go) — Write bytes to WebAssembly linear memory, change them in place with guest code, and read them back
- [`examples/externref`](./examples/externref/main.go) — Pass opaque Go structs through WebAssembly as `externref` values
- [`examples/wasi`](./examples/wasi/main.go) — Give WASI command-line arguments and environment variables to a module, and capture its output through a pipe
- [`examples/threads`](./examples/threads/main.go) — Do atomic operations on a shared WebAssembly memory from more than one goroutine
- [`examples/async_cancel`](./examples/async_cancel/main.go) — Stop a long call with `context.WithTimeout`, or with a cost limit

To run an example, use this command in the root directory of the repository:

```bash
go run ./examples/fibonacci
```

## Key Design Highlights

- **Deterministic `io.Closer` and a GC Safety Net**: Each owned resource has a `Close() error` method. You can call it more than one time, and from more than one goroutine. If the program does not close a resource, `runtime.AddCleanup` frees it. A borrowed handle keeps its Go owner alive. Examples are the results of `VM.ActiveModule`, `Module.FindMemory`, and `ASTModule.Imports`.
- **Type-Safe `Value` and Go 1.27 Generic Methods**: The binding does not use untyped `interface{}` conversions or `reflect.SliceHeader`. Instead, it uses the immutable `Value` struct and these generic methods: `(Value).Get[T]()`, `(*Memory).ReadVal[T]()`, `(*Memory).WriteVal[T]()`, `(*Global).GetVal[T]()`, and `(*Global).SetVal[T]()`.
- **Structured Errors**: Native WasmEdge errors map to `*wasmedge.Error`, which works with `errors.Is`, for example `errors.Is(err, wasmedge.ErrFuncNotFound)`. The binding catches a Go error or a panic in a `HostFunc` callback. Then it returns the error through the WebAssembly stack frames to the caller. In `RunModeJIT`, `RunModeLazyJIT`, and `RunModeAOT`, a nil dereference in Go code while compiled guest code runs still ends the process.
- **Structured Logging (`log/slog`)**: To send the native WasmEdge logs to a standard Go `slog.Logger`, use `wasmedge.SetSlogLogger`.

## Build and Test with Bazel

The `MODULE.bazel` file has a hermetic Bzlmod configuration. Bazel itself downloads Go `1.27.4` and the WasmEdge `0.19.0` C SDK for your platform. To run all tests, use this command:

```bash
bazel test //...
```
