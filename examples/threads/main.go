package main

import (
	"fmt"
	"log"
	"sync"

	"github.com/second-state/WasmEdge-go/examples/internal/wasmfixtures"
	"github.com/second-state/WasmEdge-go/wasmedge"
)

func main() {
	wasmedge.SetLogOff()

	cfg, err := wasmedge.NewConfig(
		wasmedge.WithProposals(wasmedge.ProposalThreads, wasmedge.ProposalBulkMemoryOperations),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer cfg.Close()

	// Create a shared linear memory. The host module "env" exports it.
	sharedLimits, err := wasmedge.NewSharedLimits(1, 2)
	if err != nil {
		log.Fatal(err)
	}
	memType, err := wasmedge.NewMemoryType(sharedLimits)
	if err != nil {
		log.Fatal(err)
	}
	defer memType.Close()

	sharedMem, err := wasmedge.NewMemory(memType)
	if err != nil {
		log.Fatal(err)
	}

	envMod, err := wasmedge.NewModule("env")
	if err != nil {
		log.Fatal(err)
	}
	defer envMod.Close()
	if err := envMod.AddMemory("memory", sharedMem); err != nil {
		log.Fatal(err)
	}

	store, err := wasmedge.NewStore()
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	initExec, err := wasmedge.NewExecutor(wasmedge.WithExecutorConfig(cfg))
	if err != nil {
		log.Fatal(err)
	}
	defer initExec.Close()
	if err := initExec.RegisterImport(store, envMod); err != nil {
		log.Fatal(err)
	}

	loader, err := wasmedge.NewLoader(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer loader.Close()
	validator, err := wasmedge.NewValidator(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer validator.Close()

	ast, err := loader.ParseBytes(wasmfixtures.SharedAtomicCounter())
	if err != nil {
		log.Fatal(err)
	}
	defer ast.Close()
	if err := validator.Validate(ast); err != nil {
		log.Fatal(err)
	}

	const (
		workers    = 4
		iterations = 2500
	)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			exec, err := wasmedge.NewExecutor(wasmedge.WithExecutorConfig(cfg))
			if err != nil {
				log.Panic(err)
			}
			defer exec.Close()

			inst, err := exec.Instantiate(store, ast)
			if err != nil {
				log.Panic(err)
			}
			defer inst.Close()

			fn, err := inst.FindFunction("atomic_add_n")
			if err != nil {
				log.Panic(err)
			}
			if _, err := exec.Invoke(fn, wasmedge.I32(0), wasmedge.I32(iterations), wasmedge.I32(1)); err != nil {
				log.Panic(err)
			}
		}()
	}
	wg.Wait()

	memView, err := envMod.FindMemory("memory")
	if err != nil {
		log.Fatal(err)
	}
	finalSum, err := memView.ReadVal[int32](0)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("workers=%d iterations_each=%d atomic_total=%d\n", workers, iterations, finalSum)
}
