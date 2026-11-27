package main

import (
	"errors"
	"fmt"
	"log"

	"github.com/second-state/WasmEdge-go/examples/internal/wasmfixtures"
	"github.com/second-state/WasmEdge-go/wasmedge"
)

var errAmountNegative = errors.New("amount must be non-negative")

func main() {
	wasmedge.SetLogOff()

	var auditedTotals []int32
	hostMod, err := wasmedge.NewModule("env")
	if err != nil {
		log.Fatal(err)
	}
	defer hostMod.Close()

	rateType, err := wasmedge.NewFunctionType(nil, []wasmedge.ValType{wasmedge.ValTypeI32()})
	if err != nil {
		log.Fatal(err)
	}
	defer rateType.Close()

	rateFn, err := wasmedge.NewFunction(rateType, func(_ *wasmedge.CallFrame, _ []wasmedge.Value) ([]wasmedge.Value, error) {
		return []wasmedge.Value{wasmedge.I32(500)}, nil // 5.00% = 500 bps
	}, 0)
	if err != nil {
		log.Fatal(err)
	}
	if err := hostMod.AddFunction("tax_rate_bps", rateFn); err != nil {
		log.Fatal(err)
	}

	auditType, err := wasmedge.NewFunctionType([]wasmedge.ValType{wasmedge.ValTypeI32()}, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer auditType.Close()

	auditFn, err := wasmedge.NewFunction(auditType, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		total := args[0].MustGet[int32]()
		if total < 0 {
			return nil, errAmountNegative
		}
		auditedTotals = append(auditedTotals, total)
		return nil, nil
	}, 0)
	if err != nil {
		log.Fatal(err)
	}
	if err := hostMod.AddFunction("record_audit", auditFn); err != nil {
		log.Fatal(err)
	}

	vm, err := wasmedge.NewVM()
	if err != nil {
		log.Fatal(err)
	}
	defer vm.Close()

	if err := vm.RegisterModule(hostMod); err != nil {
		log.Fatal(err)
	}

	rets, err := vm.RunBytes(wasmfixtures.HostTaxCalculator(), "compute_total", wasmedge.I32(2000))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("compute_total(2000) = %d (audited=%v)\n", rets[0].MustGet[int32](), auditedTotals)

	// Show that a Go host error returns to the Go caller through the guest
	// code.
	_, err = vm.Execute("compute_total", wasmedge.I32(-100))
	if errors.Is(err, errAmountNegative) {
		fmt.Println("caught expected Go host error:", errAmountNegative)
	}
}
