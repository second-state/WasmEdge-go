// Command run_modes runs the same module in each run mode that compiles or
// interprets the module in the process that runs it. These run modes are the
// interpreter and the JIT and lazy JIT compilers. The aot_compile example
// shows ahead-of-time compilation.
package main

import (
	"fmt"
	"log"

	"github.com/second-state/WasmEdge-go/examples/internal/wasmfixtures"
	"github.com/second-state/WasmEdge-go/wasmedge"
)

func main() {
	wasmedge.SetLogOff()

	for _, mode := range []wasmedge.RunMode{wasmedge.RunModeInterpreter, wasmedge.RunModeJIT, wasmedge.RunModeLazyJIT} {
		if err := run(mode); err != nil {
			log.Fatalf("%s: %v", mode, err)
		}
	}
}

func run(mode wasmedge.RunMode) error {
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(mode))
	if err != nil {
		return err
	}
	defer cfg.Close()

	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		return err
	}
	defer vm.Close()

	rets, err := vm.RunBytes(wasmfixtures.Fibonacci(), "fib", wasmedge.I32(25))
	if err != nil {
		return err
	}
	fmt.Printf("%s fib(25) = %d\n", mode, rets[0].MustGet[int32]())
	return nil
}
