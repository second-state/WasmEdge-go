package main

import (
	"fmt"
	"log"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

func main() {
	wasmedge.SetLogOff()
	cfg, err := wasmedge.NewConfig(
		wasmedge.WithWASI(),
		wasmedge.WithProposals(wasmedge.ProposalSIMD, wasmedge.ProposalReferenceTypes),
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

	fmt.Printf("WasmEdge %s initialized successfully\n", wasmedge.Version())
}
