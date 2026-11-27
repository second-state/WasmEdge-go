package main

import (
	"fmt"
	"log"

	"github.com/second-state/WasmEdge-go/examples/internal/wasmfixtures"
	"github.com/second-state/WasmEdge-go/wasmedge"
)

type Account struct {
	Owner   string
	Balance int64
}

func main() {
	wasmedge.SetLogOff()

	cfg, err := wasmedge.NewConfig(
		wasmedge.WithProposals(wasmedge.ProposalReferenceTypes),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer cfg.Close()

	hostMod, err := wasmedge.NewModule("env")
	if err != nil {
		log.Fatal(err)
	}
	defer hostMod.Close()

	sig, err := wasmedge.NewFunctionType(
		[]wasmedge.ValType{wasmedge.ValTypeExternRef(), wasmedge.ValTypeI64()},
		[]wasmedge.ValType{wasmedge.ValTypeI64()},
	)
	if err != nil {
		log.Fatal(err)
	}
	defer sig.Close()

	depositFn, err := wasmedge.NewFunction(sig, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		obj, ok, err := args[0].ExternRef()
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("expected non-null Account externref")
		}
		acct := obj.(*Account)
		acct.Balance += args[1].MustGet[int64]()
		return []wasmedge.Value{wasmedge.I64(acct.Balance)}, nil
	}, 0)
	if err != nil {
		log.Fatal(err)
	}
	if err := hostMod.AddFunction("deposit", depositFn); err != nil {
		log.Fatal(err)
	}

	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		log.Fatal(err)
	}
	defer vm.Close()

	if err := vm.RegisterModule(hostMod); err != nil {
		log.Fatal(err)
	}

	acct := &Account{Owner: "Alice", Balance: 1000}
	ref := wasmedge.NewExternRef(acct)
	defer ref.Close()

	refVal, err := wasmedge.ExternRefVal(ref)
	if err != nil {
		log.Fatal(err)
	}

	rets, err := vm.RunBytes(
		wasmfixtures.ExternRefPipeline(),
		"apply_bonus",
		refVal,
		wasmedge.I64(500),
		wasmedge.I64(75),
	)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("owner=%s wasm_return=%d struct_balance=%d\n", acct.Owner, rets[0].MustGet[int64](), acct.Balance)
}
