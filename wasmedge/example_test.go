package wasmedge_test

import (
	"context"
	"fmt"
	"time"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

func ExampleVM_RunBytes() {
	wasmedge.SetLogOff()

	vm, err := wasmedge.NewVM()
	if err != nil {
		panic(err)
	}
	defer vm.Close()

	rets, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(20), wasmedge.I32(22))
	if err != nil {
		panic(err)
	}
	fmt.Println(rets[0].MustGet[int32]())
	// Output: 42
}

func ExampleNewModule_hostFunction() {
	wasmedge.SetLogOff()

	hostMod, err := wasmedge.NewModule("env")
	if err != nil {
		panic(err)
	}
	defer hostMod.Close()

	ft, err := wasmedge.NewFunctionType(
		[]wasmedge.ValType{wasmedge.ValTypeI32(), wasmedge.ValTypeI32()},
		[]wasmedge.ValType{wasmedge.ValTypeI32()},
	)
	if err != nil {
		panic(err)
	}
	defer ft.Close()

	fn, err := wasmedge.NewFunction(ft, func(_ *wasmedge.CallFrame, args []wasmedge.Value) ([]wasmedge.Value, error) {
		sum := args[0].MustGet[int32]() + args[1].MustGet[int32]()
		return []wasmedge.Value{wasmedge.I32(sum * 2)}, nil
	}, 0)
	if err != nil {
		panic(err)
	}
	if err := hostMod.AddFunction("host_op", fn); err != nil {
		panic(err)
	}

	vm, err := wasmedge.NewVM()
	if err != nil {
		panic(err)
	}
	defer vm.Close()

	if err := vm.RegisterModule(hostMod); err != nil {
		panic(err)
	}
	rets, err := vm.RunBytes(wasmHostBridgeModule(), "call_host", wasmedge.I32(10), wasmedge.I32(11))
	if err != nil {
		panic(err)
	}
	fmt.Println(rets[0].MustGet[int32]())
	// Output: 42
}

func ExampleVM_ExecuteContext() {
	wasmedge.SetLogOff()

	vm, err := wasmedge.NewVM()
	if err != nil {
		panic(err)
	}
	defer vm.Close()

	if err := vm.LoadBytes(wasmMathModule()); err != nil {
		panic(err)
	}
	if err := vm.Validate(); err != nil {
		panic(err)
	}
	if err := vm.Instantiate(); err != nil {
		panic(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rets, err := vm.ExecuteContext(ctx, "spin", wasmedge.I64(100))
	if err != nil {
		panic(err)
	}
	fmt.Println(rets[0].MustGet[int64]())
	// Output: 0
}
