package wasmedge

import (
	"encoding/binary"
	"fmt"
	"math"
)

// Scalar constrains Go scalar and SIMD types that map 1-to-1 to non-reference
// WebAssembly [Value] representations.
type Scalar interface {
	int32 | uint32 | int64 | uint64 | float32 | float64 | V128
}

// FixedWidth constrains fixed-size numeric and vector types that the binding
// can encode to and decode from WebAssembly linear [Memory] in little-endian
// order.
type FixedWidth interface {
	int8 | uint8 | int16 | uint16 | int32 | uint32 | int64 | uint64 | float32 | float64 | V128
}

// Val constructs a [Value] from any [Scalar] value.
func Val[T Scalar](val T) Value {
	switch x := any(val).(type) {
	case int32:
		return I32(x)
	case uint32:
		return U32(x)
	case int64:
		return I64(x)
	case uint64:
		return U64(x)
	case float32:
		return F32(x)
	case float64:
		return F64(x)
	case V128:
		return V128Val(x)
	default:
		panic(fmt.Sprintf("unreachable Scalar type %T", val))
	}
}

// Get extracts a typed [Scalar] value from v, or returns [ErrTypeMismatch]
// if v holds a different WebAssembly type. It is a Go 1.27 generic method.
func (v Value) Get[T Scalar]() (T, error) {
	var zero T
	switch any(zero).(type) {
	case int32:
		x, err := v.I32()
		return any(x).(T), err
	case uint32:
		x, err := v.U32()
		return any(x).(T), err
	case int64:
		x, err := v.I64()
		return any(x).(T), err
	case uint64:
		x, err := v.U64()
		return any(x).(T), err
	case float32:
		x, err := v.F32()
		return any(x).(T), err
	case float64:
		x, err := v.F64()
		return any(x).(T), err
	case V128:
		x, err := v.V128()
		return any(x).(T), err
	default:
		return zero, ErrTypeMismatch
	}
}

// MustGet extracts a typed [Scalar] value from v or panics if the type does
// not match.
func (v Value) MustGet[T Scalar]() T {
	val, err := v.Get[T]()
	if err != nil {
		panic(err)
	}
	return val
}

// GetVal reads and decodes a typed [Scalar] from g. It is a Go 1.27 generic
// method.
func (g *Global) GetVal[T Scalar]() (T, error) {
	var zero T
	v, err := g.Get()
	if err != nil {
		return zero, err
	}
	return v.Get[T]()
}

// SetVal encodes and stores a typed [Scalar] into g. It is a Go 1.27 generic
// method.
func (g *Global) SetVal[T Scalar](val T) error {
	return g.Set(Val(val))
}

func fixedWidthByteSize[T FixedWidth]() uint64 {
	var zero T
	switch any(zero).(type) {
	case int8, uint8:
		return 1
	case int16, uint16:
		return 2
	case int32, uint32, float32:
		return 4
	case int64, uint64, float64:
		return 8
	case V128:
		return 16
	default:
		panic("unreachable FixedWidth type")
	}
}

// ReadVal reads a little-endian [FixedWidth] value at byte offset from linear
// memory. It is a Go 1.27 generic method.
func (m *Memory) ReadVal[T FixedWidth](offset uint64) (T, error) {
	var zero T
	sz := fixedWidthByteSize[T]()
	buf, err := m.Get(offset, sz)
	if err != nil {
		return zero, err
	}
	switch any(zero).(type) {
	case int8:
		return any(int8(buf[0])).(T), nil
	case uint8:
		return any(buf[0]).(T), nil
	case int16:
		return any(int16(binary.LittleEndian.Uint16(buf))).(T), nil
	case uint16:
		return any(binary.LittleEndian.Uint16(buf)).(T), nil
	case int32:
		return any(int32(binary.LittleEndian.Uint32(buf))).(T), nil
	case uint32:
		return any(binary.LittleEndian.Uint32(buf)).(T), nil
	case int64:
		return any(int64(binary.LittleEndian.Uint64(buf))).(T), nil
	case uint64:
		return any(binary.LittleEndian.Uint64(buf)).(T), nil
	case float32:
		return any(math.Float32frombits(binary.LittleEndian.Uint32(buf))).(T), nil
	case float64:
		return any(math.Float64frombits(binary.LittleEndian.Uint64(buf))).(T), nil
	case V128:
		var v V128
		copy(v[:], buf)
		return any(v).(T), nil
	default:
		return zero, ErrTypeMismatch
	}
}

// WriteVal writes a little-endian [FixedWidth] value at byte offset into
// linear memory. It is a Go 1.27 generic method.
func (m *Memory) WriteVal[T FixedWidth](offset uint64, val T) error {
	var buf [16]byte
	var slice []byte
	switch x := any(val).(type) {
	case int8:
		buf[0] = byte(x)
		slice = buf[:1]
	case uint8:
		buf[0] = x
		slice = buf[:1]
	case int16:
		binary.LittleEndian.PutUint16(buf[:2], uint16(x))
		slice = buf[:2]
	case uint16:
		binary.LittleEndian.PutUint16(buf[:2], x)
		slice = buf[:2]
	case int32:
		binary.LittleEndian.PutUint32(buf[:4], uint32(x))
		slice = buf[:4]
	case uint32:
		binary.LittleEndian.PutUint32(buf[:4], x)
		slice = buf[:4]
	case int64:
		binary.LittleEndian.PutUint64(buf[:8], uint64(x))
		slice = buf[:8]
	case uint64:
		binary.LittleEndian.PutUint64(buf[:8], x)
		slice = buf[:8]
	case float32:
		binary.LittleEndian.PutUint32(buf[:4], math.Float32bits(x))
		slice = buf[:4]
	case float64:
		binary.LittleEndian.PutUint64(buf[:8], math.Float64bits(x))
		slice = buf[:8]
	case V128:
		slice = x[:]
	default:
		return ErrTypeMismatch
	}
	return m.Set(offset, slice)
}
