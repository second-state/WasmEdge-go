package wasmedge

// #include "shims.h"
import "C"
import "fmt"

// Limits describes the minimum/maximum bounds, shareability, and 32/64-bit
// address space of a WebAssembly [MemoryType] or [TableType].
//
// Limits is a pure Go value type. The binding automatically creates and
// deletes the native WasmEdge_LimitContext allocations when it constructs or
// inspects types.
type Limits struct {
	Min      uint64
	Max      uint64
	HasMax   bool
	Shared   bool
	Memory64 bool
}

// NewLimits returns a 32-bit unbounded Limits with the given minimum size.
func NewLimits(min uint64) Limits {
	return Limits{Min: min}
}

// NewLimitsWithMax returns a 32-bit bounded Limits. It validates that
// max >= min.
func NewLimitsWithMax(min, max uint64) (Limits, error) {
	if max < min {
		return Limits{}, fmt.Errorf("%w: max (%d) < min (%d)", ErrInvalidArgument, max, min)
	}
	return Limits{Min: min, Max: max, HasMax: true}, nil
}

// NewSharedLimits returns a 32-bit shared bounded Limits. WebAssembly shared
// memories require an explicit maximum.
func NewSharedLimits(min, max uint64) (Limits, error) {
	if max < min {
		return Limits{}, fmt.Errorf("%w: max (%d) < min (%d)", ErrInvalidArgument, max, min)
	}
	return Limits{Min: min, Max: max, HasMax: true, Shared: true}, nil
}

// NewLimits64 returns a 64-bit (Memory64) unbounded Limits. [NewMemory] needs
// a maximum for a 64-bit memory. See [NewLimits64WithMax].
func NewLimits64(min uint64) Limits {
	return Limits{Min: min, Memory64: true}
}

// NewLimits64WithMax returns a 64-bit (Memory64) bounded Limits.
func NewLimits64WithMax(min, max uint64, shared bool) (Limits, error) {
	if max < min {
		return Limits{}, fmt.Errorf("%w: max (%d) < min (%d)", ErrInvalidArgument, max, min)
	}
	return Limits{Min: min, Max: max, HasMax: true, Shared: shared, Memory64: true}, nil
}

// Validate checks whether l represents a valid WebAssembly limit configuration.
func (l Limits) Validate() error {
	if l.HasMax && l.Max < l.Min {
		return fmt.Errorf("%w: max (%d) < min (%d)", ErrInvalidArgument, l.Max, l.Min)
	}
	if l.Shared && !l.HasMax {
		return fmt.Errorf("%w: shared limits require HasMax=true", ErrInvalidArgument)
	}
	return nil
}

// Equal reports whether l and other describe identical WebAssembly limits.
// Like WasmEdge_LimitIsEqual, it ignores Max when both have HasMax == false.
func (l Limits) Equal(other Limits) bool {
	if l.Min != other.Min || l.HasMax != other.HasMax || l.Shared != other.Shared || l.Memory64 != other.Memory64 {
		return false
	}
	if l.HasMax && l.Max != other.Max {
		return false
	}
	return true
}

func (l Limits) newCContext() (*C.WasmEdge_LimitContext, error) {
	if err := l.Validate(); err != nil {
		return nil, err
	}
	var ptr *C.WasmEdge_LimitContext
	if l.HasMax {
		ptr = C.WasmEdge_LimitCreateWithMax(
			C.uint64_t(l.Min),
			C.uint64_t(l.Max),
			C.bool(l.Memory64),
			C.bool(l.Shared),
		)
	} else {
		ptr = C.WasmEdge_LimitCreate(C.uint64_t(l.Min), C.bool(l.Memory64))
	}
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	return ptr, nil
}

func limitsFromC(ptr *C.WasmEdge_LimitContext) Limits {
	if ptr == nil {
		return Limits{}
	}
	hasMax := bool(C.WasmEdge_LimitHasMax(ptr))
	var max uint64
	if hasMax {
		max = uint64(C.WasmEdge_LimitGetMax(ptr))
	}
	return Limits{
		Min:      uint64(C.WasmEdge_LimitGetMin(ptr)),
		Max:      max,
		HasMax:   hasMax,
		Shared:   bool(C.WasmEdge_LimitIsShared(ptr)),
		Memory64: bool(C.WasmEdge_LimitIs64Bit(ptr)),
	}
}
