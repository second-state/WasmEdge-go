package wasmedge

// #include "shims.h"
import "C"
import (
	"fmt"
	"math"
	"strings"
	"unsafe"
)

// goStringPtrAndLen returns a C char pointer and a uint32 length for s. The
// caller can pass them directly as arguments to a C shim function in a
// single cgo call. The caller MUST call runtime.KeepAlive(s) after the cgo
// call returns.
func goStringPtrAndLen(s string) (*C.char, C.uint32_t, error) {
	if uint64(len(s)) > math.MaxUint32 {
		return nil, 0, fmt.Errorf("%w: string exceeds uint32 max length", ErrInvalidArgument)
	}
	if len(s) == 0 {
		return nil, 0, nil
	}
	return (*C.char)(unsafe.Pointer(unsafe.StringData(s))), C.uint32_t(len(s)), nil
}

// goBytesPtrAndLen returns a C uint8_t pointer and a uint32 length for b. The
// caller can pass them directly as arguments to a C shim function in a
// single cgo call. The caller MUST call runtime.KeepAlive(b) after the cgo
// call returns.
func goBytesPtrAndLen(b []byte) (*C.uint8_t, C.uint32_t, error) {
	if uint64(len(b)) > math.MaxUint32 {
		return nil, 0, fmt.Errorf("%w: byte slice exceeds uint32 max length", ErrInvalidArgument)
	}
	if len(b) == 0 {
		return nil, 0, nil
	}
	return (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(b))), C.uint32_t(len(b)), nil
}

func fromWasmEdgeString(str C.WasmEdge_String) string {
	return goStringN(str.Buf, str.Length)
}

// goStringN copies the n bytes at buf. C.GoStringN takes the length as a C
// int, which is negative for 2^31 bytes or more. With a negative length,
// C.GoStringN throws a fatal out-of-memory error.
func goStringN(buf *C.char, n C.uint32_t) string {
	if n == 0 || buf == nil {
		return ""
	}
	return string(unsafe.Slice((*byte)(unsafe.Pointer(buf)), int(n)))
}

func newCheckedCString(s string, field string) (*C.char, error) {
	if strings.IndexByte(s, 0) >= 0 {
		return nil, fmt.Errorf("%w: %s contains NUL byte", ErrInvalidArgument, field)
	}
	return C.CString(s), nil
}

type cStringArray struct {
	ptrs []*C.char
}

func newCStringArray(strs []string, field string) (*cStringArray, error) {
	if uint64(len(strs)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: %s slice exceeds uint32 max length", ErrInvalidArgument, field)
	}
	if len(strs) == 0 {
		return &cStringArray{}, nil
	}
	ptrs := make([]*C.char, 0, len(strs))
	for i, s := range strs {
		if strings.IndexByte(s, 0) >= 0 {
			for _, p := range ptrs {
				C.free(unsafe.Pointer(p))
			}
			return nil, fmt.Errorf("%w: %s[%d] contains NUL byte", ErrInvalidArgument, field, i)
		}
		ptrs = append(ptrs, C.CString(s))
	}
	return &cStringArray{ptrs: ptrs}, nil
}

func (a *cStringArray) ptr() **C.char {
	if a == nil || len(a.ptrs) == 0 {
		return nil
	}
	return unsafe.SliceData(a.ptrs)
}

func (a *cStringArray) len() C.uint32_t {
	if a == nil {
		return 0
	}
	return C.uint32_t(len(a.ptrs))
}

func (a *cStringArray) free() {
	if a == nil {
		return
	}
	for _, p := range a.ptrs {
		C.free(unsafe.Pointer(p))
	}
	a.ptrs = nil
}
