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

	if err := vm.LoadBytes(wasmfixtures.LinearMemoryXOR()); err != nil {
		log.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		log.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		log.Fatal(err)
	}

	active, err := vm.ActiveModule()
	if err != nil {
		log.Fatal(err)
	}
	mem, err := active.FindMemory("memory")
	if err != nil {
		log.Fatal(err)
	}

	const (
		bufOffset = 256
		xorKey    = 0x5A
	)
	original := []byte("Hello, WasmEdge 0.18.1 Linear Memory!")
	if err := mem.Set(bufOffset, original); err != nil {
		log.Fatal(err)
	}

	// Encrypt in place inside WebAssembly linear memory.
	if _, err := vm.Execute("xor_inplace",
		wasmedge.I32(bufOffset),
		wasmedge.I32(int32(len(original))),
		wasmedge.I32(xorKey),
	); err != nil {
		log.Fatal(err)
	}
	cipher, err := mem.Get(bufOffset, uint64(len(original)))
	if err != nil {
		log.Fatal(err)
	}

	// Decrypt in place with the same XOR key.
	if _, err := vm.Execute("xor_inplace",
		wasmedge.I32(bufOffset),
		wasmedge.I32(int32(len(original))),
		wasmedge.I32(xorKey),
	); err != nil {
		log.Fatal(err)
	}
	restored, err := mem.Get(bufOffset, uint64(len(original)))
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("cipher[0..4]=%x restored=%q\n", cipher[:4], string(restored))
}
