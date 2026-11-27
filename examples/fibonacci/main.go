package main

import (
	"fmt"
	"log"

	"github.com/second-state/WasmEdge-go/examples/internal/wasmfixtures"
	"github.com/second-state/WasmEdge-go/wasmedge"
)

func main() {
	wasmedge.SetLogOff()

	vm, err := wasmedge.NewVM()
	if err != nil {
		log.Fatal(err)
	}
	defer vm.Close()

	if err := vm.LoadBytes(wasmfixtures.Fibonacci()); err != nil {
		log.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		log.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		log.Fatal(err)
	}

	for _, n := range []int32{0, 1, 5, 10, 20} {
		rets, err := vm.Execute("fib", wasmedge.I32(n))
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("fib(%d) = %d\n", n, rets[0].MustGet[int32]())
	}
}
