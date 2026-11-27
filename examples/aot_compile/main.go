package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/second-state/WasmEdge-go/examples/internal/wasmfixtures"
	"github.com/second-state/WasmEdge-go/wasmedge"
)

func main() {
	wasmedge.SetLogOff()

	tmpDir, err := os.MkdirTemp("", "wasmedge-aot-*")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	outPath := filepath.Join(tmpDir, "fibonacci_aot.wasm")

	cfg, err := wasmedge.NewConfig(
		wasmedge.WithCompilerOutputFormat(wasmedge.CompilerOutputWasm),
		wasmedge.WithCompilerOptLevel(wasmedge.CompilerOptO2),
		wasmedge.WithRunMode(wasmedge.RunModeAOT),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer cfg.Close()

	compiler, err := wasmedge.NewCompiler(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer compiler.Close()

	if err := compiler.CompileBytes(wasmfixtures.Fibonacci(), outPath); err != nil {
		log.Fatal(err)
	}

	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		log.Fatal(err)
	}
	defer vm.Close()

	rets, err := vm.RunFile(outPath, "fib", wasmedge.I32(25))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("AOT fib(25) = %d\n", rets[0].MustGet[int32]())
}
