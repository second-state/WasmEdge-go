package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"runtime"
	"strings"

	"github.com/second-state/WasmEdge-go/examples/internal/wasmfixtures"
	"github.com/second-state/WasmEdge-go/wasmedge"
)

func main() {
	wasmedge.SetLogOff()

	cfg := wasmedge.WASIConfig{
		Args: []string{"greeter.wasm", "--mode=demo", "--verbose"},
		Envs: []string{"WASMEDGE_ENV=production"},
	}
	var rPipe, wPipe *os.File
	// On Windows, an os.File holds a Win32 HANDLE, but StdoutFd expects
	// a C runtime file descriptor.
	if runtime.GOOS != "windows" {
		var err error
		rPipe, wPipe, err = os.Pipe()
		if err != nil {
			log.Fatal(err)
		}
		defer rPipe.Close()
		defer wPipe.Close()
		fd := int32(wPipe.Fd())
		cfg.StdoutFd = &fd
	}

	wasiMod, err := wasmedge.NewWASIModule(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer wasiMod.Close()

	vm, err := wasmedge.NewVM()
	if err != nil {
		log.Fatal(err)
	}
	defer vm.Close()

	if err := vm.RegisterModule(wasiMod); err != nil {
		log.Fatal(err)
	}
	if err := vm.LoadBytes(wasmfixtures.WASIGreeter()); err != nil {
		log.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		log.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		log.Fatal(err)
	}

	rets, err := vm.Execute("argc")
	if err != nil {
		log.Fatal(err)
	}
	argc := rets[0].MustGet[int32]()

	if _, err := vm.Execute("_start"); err != nil {
		log.Fatal(err)
	}
	exitCode, err := wasiMod.WASIExitCode()
	if err != nil {
		log.Fatal(err)
	}
	// The WASI module writes to the descriptor of the pipe until the module
	// closes. The module does not close the descriptor.
	if err := vm.Close(); err != nil {
		log.Fatal(err)
	}
	if err := wasiMod.Close(); err != nil {
		log.Fatal(err)
	}

	if wPipe != nil {
		_ = wPipe.Close()
		captured, err := io.ReadAll(rPipe)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("argc=%d exit=%d stdout=%q\n", argc, exitCode, strings.TrimSpace(string(captured)))
	} else {
		fmt.Printf("argc=%d exit=%d\n", argc, exitCode)
	}
}
