//go:build windows

package wasmedge

import (
	"errors"
	"fmt"
)

// EnableFaultRouting is unsupported on Windows. On Windows, WasmEdge handles
// the faults of compiled code with a vectored exception handler instead of
// signal handlers. EnableFaultRouting returns an error that matches
// [errors.ErrUnsupported].
func EnableFaultRouting() error {
	return fmt.Errorf("%w: fault routing on Windows", errors.ErrUnsupported)
}
