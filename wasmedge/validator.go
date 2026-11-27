package wasmedge

// #include "shims.h"
import "C"
import (
	"fmt"
	"sync"
)

// Validator wraps WasmEdge_ValidatorContext to validate parsed [*ASTModule]
// instances. It is safe for concurrent use. Validations run one at a time.
type Validator struct {
	h cHandle[*C.WasmEdge_ValidatorContext]
	// mu guards the native validator, which keeps per-call state.
	mu sync.Mutex
}

func deleteValidator(ptr *C.WasmEdge_ValidatorContext) {
	C.WasmEdge_ValidatorDelete(ptr)
}

// NewValidator creates an owned [*Validator]. Pass nil for the default
// configuration.
func NewValidator(cfg *Config) (*Validator, error) {
	var cfgPtr *C.WasmEdge_ConfigureContext
	if cfg != nil {
		var err error
		cfgPtr, err = cfg.h.acquireRLock()
		if err != nil {
			return nil, err
		}
		defer cfg.h.releaseRLock()
		cfg.mu.RLock()
		defer cfg.mu.RUnlock()
	}
	ptr := C.WasmEdge_ValidatorCreate(cfgPtr)
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	v := &Validator{}
	v.h.initOwned(v, ptr, deleteValidator, nil)
	return v, nil
}

// Close releases the native WasmEdge_ValidatorContext if v owns it.
func (v *Validator) Close() error {
	if v == nil {
		return nil
	}
	return v.h.closeWith(deleteValidator)
}

// Validate checks an [*ASTModule] against the WebAssembly specification and
// enabled proposals. The validator of a VM also waits for the VM's own
// operations, which validate with it. WasmEdge writes the module in place when
// it validates the module, as [VM.RegisterAST] does. For this reason, Validate
// waits for the other uses of ast, such as an instantiation of ast. In a host
// callback, Validate returns [ErrWrongVMWorkflow] while such a use runs,
// because the caller of the callback can be that use.
func (v *Validator) Validate(ast *ASTModule) error {
	if ast == nil {
		return fmt.Errorf("%w: nil ASTModule", ErrInvalidArgument)
	}
	// Native validation writes the module in place.
	var astPtr *C.WasmEdge_ASTModuleContext
	var releaseAST func()
	if vm, ok := v.h.currentOwner().(*VM); ok {
		vmPtr, err := vm.acquireOperation()
		if err != nil {
			return err
		}
		defer vm.h.releaseRLock()
		var unlock func()
		if astPtr, unlock, releaseAST, err = vm.lockWithModule(vmPtr, ast, true); err != nil {
			return err
		}
		defer releaseAST()
		defer unlock()
	} else {
		var err error
		if astPtr, releaseAST, err = ast.write(); err != nil {
			return err
		}
		defer releaseAST()
		v.mu.Lock()
		defer v.mu.Unlock()
	}
	ptr, err := v.h.acquireRLock()
	if err != nil {
		return err
	}
	defer v.h.releaseRLock()

	if err := checkResult(C.WasmEdge_ValidatorValidate(ptr, astPtr)); err != nil {
		return err
	}
	ast.validated.Store(true)
	return nil
}
