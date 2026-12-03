package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/second-state/WasmEdge-go/examples/internal/wasmfixtures"
	"github.com/second-state/WasmEdge-go/wasmedge"
)

func main() {
	wasmedge.SetLogOff()

	cfg, err := wasmedge.NewConfig(
		wasmedge.WithInstructionCounting(true),
		wasmedge.WithCostMeasuring(true),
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

	if err := vm.LoadBytes(wasmfixtures.SpinLoop()); err != nil {
		log.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		log.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		log.Fatal(err)
	}

	// 1. Stop a long call with the standard Go context.WithTimeout.
	// AsyncExecute starts the call immediately, so the deadline interrupts
	// it, even if the deadline passes before the call runs.
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	call, err := vm.AsyncExecute("spin", wasmedge.I64(1_000_000_000_000))
	if err != nil {
		log.Fatal(err)
	}
	_, err = call.WaitContext(ctx)
	call.Close()
	fmt.Printf("context_timeout: deadline_exceeded=%v interrupted=%v\n",
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, wasmedge.ErrInterrupted),
	)

	// 2. Stop a long call with the cost metering of the VM statistics. The
	// cost limit stops the call at the same point in every run.
	stat, err := vm.Statistics()
	if err != nil {
		log.Fatal(err)
	}
	if err := stat.Clear(); err != nil {
		log.Fatal(err)
	}
	costTable := make([]uint64, 512)
	for i := range costTable {
		costTable[i] = 1
	}
	if err := stat.SetCostTable(costTable); err != nil {
		log.Fatal(err)
	}
	if err := stat.SetCostLimit(500); err != nil {
		log.Fatal(err)
	}

	_, err = vm.Execute("spin", wasmedge.I64(100_000))
	fmt.Printf("cost_limit: cost_exceeded=%v\n", errors.Is(err, wasmedge.ErrCostLimitExceeded))
}
