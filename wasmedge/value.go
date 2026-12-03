package wasmedge

// #include "shims.h"
import "C"
import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
)

// ErrTypeMismatch reports an attempt to extract a typed value from a [Value]
// whose [ValType] does not match the requested Go type.
var ErrTypeMismatch = errors.New("wasmedge: value type mismatch")

// V128 represents a 128-bit SIMD vector value in little-endian lane layout.
type V128 [16]byte

// NewV128 constructs a V128 from its upper 64 bits (high) and lower 64 bits
// (low).
func NewV128(high, low uint64) V128 {
	var v V128
	binary.LittleEndian.PutUint64(v[:8], low)
	binary.LittleEndian.PutUint64(v[8:], high)
	return v
}

// Uint64Parts returns the (high, low) 64-bit halves of the 128-bit vector.
func (v V128) Uint64Parts() (high, low uint64) {
	low = binary.LittleEndian.Uint64(v[:8])
	high = binary.LittleEndian.Uint64(v[8:])
	return high, low
}

// ExternRef pins an arbitrary Go value, so that a caller can pass it into
// WebAssembly as a non-null `externref`. The caller does not violate Go's cgo
// pointer rules when it passes the value.
//
// Callers must keep the ExternRef open while WebAssembly code, tables, or
// globals can dereference it. Callers must call Close when they no longer need
// the ExternRef.
type ExternRef struct {
	id     uintptr
	closed atomic.Bool
}

var (
	externRefMu sync.RWMutex
	// externRefNext numbers the ExternRefs. It never reuses a number, because
	// a reference to a closed ExternRef must not reach a newer one.
	externRefNext uintptr
	externRefMap  = make(map[uintptr]any)
)

// externRefIDs marks the ids of ExternRefs. Guest code can make an externref
// of any of its own references with extern.convert_any. The payload of such
// an externref is the address of the object, or the value of an i31 with bit
// 31 set. When a call returns such a reference, native code drops its mark.
// For this reason, a Go id must not equal such a payload.
//
// No address of a 64-bit process has the bits of externRefIDs set. On x86-64,
// user space addresses have bit 63 clear. This is also true with linear
// address masking. On arm64, user space addresses have bits 52 to 55 clear.
// This is also true with a tag in their top byte.
const externRefIDs = 0xfff0_0000_0000_0000

// NewExternRef registers val in the Go externref table and returns an owned
// [*ExternRef]. Even if val is nil, the new ExternRef represents a non-null
// WebAssembly reference whose Go payload is nil. Use [NullExternRef] to
// construct a WebAssembly `ref.null extern`.
func NewExternRef(val any) *ExternRef {
	externRefMu.Lock()
	externRefNext++
	id := externRefIDs | externRefNext
	externRefMap[id] = val
	externRefMu.Unlock()
	return &ExternRef{id: id}
}

// Get returns the Go value and true if the reference is valid and open. It
// returns (nil, false) if the reference is null or closed.
func (r *ExternRef) Get() (any, bool) {
	if r == nil || r.id == 0 || r.closed.Load() {
		return nil, false
	}
	externRefMu.RLock()
	val, ok := externRefMap[r.id]
	externRefMu.RUnlock()
	return val, ok
}

// Close unregisters the Go value from the externref table. It is safe to call
// Close multiple times.
func (r *ExternRef) Close() error {
	if r == nil || r.id == 0 {
		return nil
	}
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	externRefMu.Lock()
	delete(externRefMap, r.id)
	externRefMu.Unlock()
	return nil
}

func resolveExternRefValue(id uintptr) (any, bool) {
	if id == 0 {
		return nil, false
	}
	externRefMu.RLock()
	val, ok := externRefMap[id]
	externRefMu.RUnlock()
	return val, ok
}

// Value represents a typed WebAssembly runtime value. Value is a lightweight,
// immutable Go struct that is safe to copy by value.
type Value struct {
	raw      C.WasmEdge_Value
	function *Function
	// origin is the lifetime of the module that a reference to a guest object
	// came from, if the binding knows it. The field owner is the Go value
	// whose collection deletes that module and the object with it.
	origin *nativeLifetime
	owner  any
}

func (v Value) toC() C.WasmEdge_Value {
	return v.raw
}

// I32 creates an `i32` Value.
func I32(val int32) Value {
	return Value{raw: C.WasmEdge_ValueGenI32(C.int32_t(val))}
}

// U32 creates an `i32` Value from an unsigned 32-bit integer.
func U32(val uint32) Value {
	return Value{raw: C.WasmEdge_ValueGenI32(C.int32_t(val))}
}

// I64 creates an `i64` Value.
func I64(val int64) Value {
	return Value{raw: C.WasmEdge_ValueGenI64(C.int64_t(val))}
}

// U64 creates an `i64` Value from an unsigned 64-bit integer.
func U64(val uint64) Value {
	return Value{raw: C.WasmEdge_ValueGenI64(C.int64_t(val))}
}

// F32 creates an `f32` Value.
func F32(val float32) Value {
	return Value{raw: C.WasmEdge_ValueGenF32(C.float(val))}
}

// F64 creates an `f64` Value.
func F64(val float64) Value {
	return Value{raw: C.WasmEdge_ValueGenF64(C.double(val))}
}

// V128Val creates a `v128` SIMD Value.
func V128Val(val V128) Value {
	high, low := val.Uint64Parts()
	return Value{raw: C.wasmedgego_ValueGenV128(C.uint64_t(low), C.uint64_t(high))}
}

// NullFuncRef creates a null `funcref` Value (`ref.null func`).
func NullFuncRef() Value {
	return nullRef(C.WasmEdge_ValueGenFuncRef(nil), heapNoFunc)
}

// refNullCode and refCode are the type codes of a nullable and a non-nullable
// reference, in byte 2 of a ValType.
const (
	refNullCode = 0x63
	refCode     = 0x64
)

// nullRef gives the null v the bottom heap type of its hierarchy, as ref.null
// types a guest null. The payload of a reference starts with the type that
// ref.test and ref.cast check. The C API puts the top type there.
func nullRef(v C.WasmEdge_Value, bottom byte) Value {
	*(*[16]byte)(unsafe.Pointer(&v.Value)) = [16]byte{2: refNullCode, 3: bottom}
	return Value{raw: v}
}

// bottomNull returns a null of the nullable reference type vt, as guest code
// makes one with ref.null. The payload has the bottom type of the hierarchy
// of vt, which the type tests of guest code expect. A concrete type index
// counts as a function type, as it does in native containers.
func bottomNull(vt ValType) Value {
	var bottom byte = heapNoFunc
	switch vt.hierarchy() {
	case externRefs:
		bottom = heapNoExtern
	case anyRefs:
		bottom = heapNone
	case exnRefs:
		bottom = heapNoExn
	}
	return nullRef(C.WasmEdge_Value{Type: vt.toC()}, bottom)
}

// FuncRefVal creates a `funcref` Value that refers to fn, or a null funcref if
// fn is nil.
func FuncRefVal(fn *Function) (Value, error) {
	if fn == nil {
		return NullFuncRef(), nil
	}
	ptr, err := fn.h.acquireRLock()
	if err != nil {
		return Value{}, err
	}
	defer fn.h.releaseRLock()
	return Value{raw: C.WasmEdge_ValueGenFuncRef(ptr), function: fn}, nil
}

// NullExternRef creates a null `externref` Value (`ref.null extern`).
func NullExternRef() Value {
	return nullRef(C.wasmedgego_ValueGenExternRef(0), heapNoExtern)
}

// ExternRefVal creates an `externref` Value from ref, or a null externref if
// ref is nil.
func ExternRefVal(ref *ExternRef) (Value, error) {
	if ref == nil || ref.id == 0 { // nil, or a zero ExternRef
		return NullExternRef(), nil
	}
	if ref.closed.Load() {
		return Value{}, ErrClosed
	}
	v := C.wasmedgego_ValueGenExternRef(C.uintptr_t(ref.id))
	// The type tests of guest code check the type in the payload. This type
	// is the type of the reference itself, which is non-nullable because the
	// reference is not null. The C API gives the payload the nullable type
	// of the value.
	(*[16]byte)(unsafe.Pointer(&v.Value))[2] = refCode
	return Value{raw: v}, nil
}

// Type returns the WebAssembly [ValType] of v.
func (v Value) Type() ValType {
	return valTypeFromC(v.raw.Type)
}

// IsNullRef reports whether v is a null reference (`ref.null`). It is false
// for numeric and vector values.
func (v Value) IsNullRef() bool {
	// The native check reads only the pointer half of the 128-bit payload.
	return v.Type().IsRef() && bool(C.WasmEdge_ValueIsNullRef(v.raw))
}

// I32 extracts an `i32` value or returns [ErrTypeMismatch].
func (v Value) I32() (int32, error) {
	if !C.WasmEdge_ValTypeIsI32(v.raw.Type) {
		return 0, fmt.Errorf("%w: got %s, want i32", ErrTypeMismatch, v.Type())
	}
	return int32(C.WasmEdge_ValueGetI32(v.raw)), nil
}

// U32 extracts an `i32` value as uint32 or returns [ErrTypeMismatch].
func (v Value) U32() (uint32, error) {
	x, err := v.I32()
	return uint32(x), err
}

// I64 extracts an `i64` value or returns [ErrTypeMismatch].
func (v Value) I64() (int64, error) {
	if !C.WasmEdge_ValTypeIsI64(v.raw.Type) {
		return 0, fmt.Errorf("%w: got %s, want i64", ErrTypeMismatch, v.Type())
	}
	return int64(C.WasmEdge_ValueGetI64(v.raw)), nil
}

// U64 extracts an `i64` value as uint64 or returns [ErrTypeMismatch].
func (v Value) U64() (uint64, error) {
	x, err := v.I64()
	return uint64(x), err
}

// F32 extracts an `f32` value or returns [ErrTypeMismatch].
func (v Value) F32() (float32, error) {
	if !C.WasmEdge_ValTypeIsF32(v.raw.Type) {
		return 0, fmt.Errorf("%w: got %s, want f32", ErrTypeMismatch, v.Type())
	}
	return float32(C.WasmEdge_ValueGetF32(v.raw)), nil
}

// F64 extracts an `f64` value or returns [ErrTypeMismatch].
func (v Value) F64() (float64, error) {
	if !C.WasmEdge_ValTypeIsF64(v.raw.Type) {
		return 0, fmt.Errorf("%w: got %s, want f64", ErrTypeMismatch, v.Type())
	}
	return float64(C.WasmEdge_ValueGetF64(v.raw)), nil
}

// V128 extracts a `v128` value or returns [ErrTypeMismatch].
func (v Value) V128() (V128, error) {
	if !C.WasmEdge_ValTypeIsV128(v.raw.Type) {
		return V128{}, fmt.Errorf("%w: got %s, want v128", ErrTypeMismatch, v.Type())
	}
	var low, high C.uint64_t
	C.wasmedgego_ValueGetV128(v.raw, &low, &high)
	return NewV128(uint64(high), uint64(low)), nil
}

// FuncRef extracts a borrowed [*Function] from a `funcref` Value. If the
// reference is null, it returns (nil, nil). The reference carries its native
// lifetime.
func (v Value) FuncRef() (*Function, error) {
	if !v.Type().IsFuncRef() {
		return nil, fmt.Errorf("%w: got %s, want funcref", ErrTypeMismatch, v.Type())
	}
	if C.WasmEdge_ValueIsNullRef(v.raw) {
		return nil, nil
	}
	if v.function == nil {
		return nil, fmt.Errorf("%w: function reference has no native owner", ErrWrongVMWorkflow)
	}
	ptr, err := v.function.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer v.function.h.releaseRLock()
	fn := newBorrowedFunction(ptr, v.function.pinTarget())
	fn.fromValue = v.function.fromValue
	return fn, nil
}

// ExternRef extracts the Go value of an `externref` Value. ExternRef returns:
//   - (nil, false, nil) if the externref is null (`ref.null extern`)
//   - (nil, false, ErrClosed) if the non-null externref is closed
//   - (nil, false, ErrClosed) if Go did not register the non-null externref,
//     for example if guest code made it with extern.convert_any
//   - (val, true, nil) on success
func (v Value) ExternRef() (any, bool, error) {
	if !C.WasmEdge_ValTypeIsExternRef(v.raw.Type) {
		return nil, false, fmt.Errorf("%w: got %s, want externref", ErrTypeMismatch, v.Type())
	}
	if C.WasmEdge_ValueIsNullRef(v.raw) {
		return nil, false, nil
	}
	// The payload of an externref that guest code made from one of its own
	// references is no Go id.
	if v.externalized() {
		return nil, false, ErrClosed
	}
	id := uintptr(C.wasmedgego_ValueGetExternRef(v.raw))
	if id == 0 {
		return nil, false, nil
	}
	val, ok := resolveExternRefValue(id)
	if !ok {
		return nil, false, ErrClosed
	}
	return val, true, nil
}

func (v Value) String() string {
	vt := v.Type()
	switch {
	case vt.IsI32():
		x, _ := v.I32()
		return fmt.Sprintf("i32(%d)", x)
	case vt.IsI64():
		x, _ := v.I64()
		return fmt.Sprintf("i64(%d)", x)
	case vt.IsF32():
		x, _ := v.F32()
		return fmt.Sprintf("f32(%g)", x)
	case vt.IsF64():
		x, _ := v.F64()
		return fmt.Sprintf("f64(%g)", x)
	case vt.IsV128():
		hi, lo := func() (uint64, uint64) { x, _ := v.V128(); return x.Uint64Parts() }()
		return fmt.Sprintf("v128(0x%016x_%016x)", hi, lo)
	case vt.IsFuncRef():
		if v.IsNullRef() {
			return "funcref(null)"
		}
		return "funcref"
	case vt.IsExternRef():
		if v.IsNullRef() {
			return "externref(null)"
		}
		return "externref"
	default:
		return vt.String()
	}
}

func (v Value) validate() error {
	if v.Type() == (ValType{}) {
		return fmt.Errorf("%w: uninitialized WebAssembly value", ErrInvalidArgument)
	}
	return nil
}

// functionSlots tracks references in an owned, standalone table or global.
// A table keeps its growth initializer, even after writes replace every slot.
// The indices below size without a write refer to that initializer.
type functionSlots struct {
	mu          sync.Mutex
	initializer storedFunction
	size        uint64
	writes      map[uint64]storedFunction
}

type storedFunction struct {
	fn      *Function
	release func()
}

func (ref storedFunction) drop() {
	if ref.release != nil {
		ref.release()
	}
}

// holdStoredFunction takes an ownership lease before native code stores v.
// The C API cannot track the copies that a guest makes, so only standalone
// containers and standalone Go functions can participate.
func (v Value) holdStoredFunction(slots *functionSlots) (storedFunction, error) {
	if v.guestObject() {
		return storedFunction{}, fmt.Errorf("%w: storing a non-null reference to a guest object", ErrWrongVMWorkflow)
	}
	if v.functionPointer() == nil {
		return storedFunction{}, nil
	}
	if slots == nil || v.function == nil {
		return storedFunction{}, fmt.Errorf("%w: non-null funcref storage requires a standalone table or global", ErrWrongVMWorkflow)
	}
	if _, err := v.function.h.acquireRLock(); err != nil {
		return storedFunction{}, err
	}
	defer v.function.h.releaseRLock()
	fn, ok := v.function.pinTarget().owner.(*Function)
	if !ok {
		return storedFunction{}, fmt.Errorf("%w: storing a funcref requires a standalone Go function", ErrWrongVMWorkflow)
	}
	release, err := v.function.h.retain(fn)
	if err != nil {
		return storedFunction{}, err
	}
	return storedFunction{fn: fn, release: release}, nil
}

func (s *functionSlots) lock() func() {
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	return s.mu.Unlock
}

// set and owner run while the caller holds the slot mutex. The native access
// runs under the same mutex.
func (s *functionSlots) set(index uint64, ref storedFunction) {
	if s == nil {
		return
	}
	s.writes[index].drop()
	if ref.fn == nil && s.initializer.fn == nil {
		delete(s.writes, index)
		return
	}
	if s.writes == nil {
		s.writes = make(map[uint64]storedFunction)
	}
	s.writes[index] = ref
}

func (s *functionSlots) owner(index uint64) *Function {
	if s == nil {
		return nil
	}
	if ref, ok := s.writes[index]; ok {
		return ref.fn
	}
	if index < s.size {
		return s.initializer.fn
	}
	return nil
}

func (s *functionSlots) hasReferences() bool {
	return s.initializer.fn != nil || len(s.writes) != 0
}

// clear runs after the binding deletes the native container and all leases end.
func (s *functionSlots) clear() {
	s.initializer.drop()
	for _, ref := range s.writes {
		ref.drop()
	}
	s.initializer = storedFunction{}
	s.writes = nil
}

func storedValue(raw C.WasmEdge_Value, fn *Function, pin nativeViewOwner) Value {
	v := Value{raw: raw}
	if ptr := v.functionPointer(); ptr != nil && pin.life != nil {
		if fn == nil {
			fn = newValueFunction(ptr, pin)
		}
		v.function = fn
	}
	// A table or global that a module imported from another one can type its
	// references with type indices of that other module.
	if v.guestObject() && v.Type().hierarchy() != indexedRefs {
		v.origin, v.owner = pin.life, pin.owner
	}
	return v
}

func (v Value) functionPointer() *C.WasmEdge_FunctionInstanceContext {
	if !v.Type().IsFuncRef() || v.IsNullRef() {
		return nil
	}
	return (*C.WasmEdge_FunctionInstanceContext)(C.WasmEdge_ValueGetFuncRef(v.raw))
}

// guestObject reports whether v is a non-null reference to a guest object
// that is not a function. Examples are a GC struct or array, or an exception.
// It also reports true for an externref that guest code made from such an
// object with extern.convert_any. The module that created the object owns it.
// A reference to a concrete type index counts too, because the index can name
// a struct or array type. An i31 is not an object, because WasmEdge keeps its
// value in the reference.
func (v Value) guestObject() bool {
	switch v.Type().hierarchy() {
	case anyRefs, exnRefs, indexedRefs:
		return !v.IsNullRef() && !v.i31()
	case externRefs:
		return v.externalized() && !v.i31()
	default:
		return false
	}
}

// i31 reports whether the payload of v holds an i31. Its type in v can be a
// supertype, such as anyref for a callback argument or the element of a
// table, or externref.
func (v Value) i31() bool {
	return (*[16]byte)(unsafe.Pointer(&v.raw.Value))[3] == heapI31
}

// payloadExternalized is the index of the flag that extern.convert_any sets
// in the payload of a reference. The payload starts with the type that native
// code checks, in the layout of a ValType.
const payloadExternalized = 1

// objectPointer returns the second half of the payload of a reference, which
// points to its target. Native code gives a reference that a call returns an
// abstract type, which changes the first half.
func (v Value) objectPointer() uint64 {
	return (*[2]uint64)(unsafe.Pointer(&v.raw.Value))[1]
}

// sameObject reports whether v and other refer to the same guest object, both
// as externrefs or both as references of the object's own hierarchy. The
// types in their payloads can differ, because native code gives a reference
// that a call returns an abstract type.
func (v Value) sameObject(other Value) bool {
	return v.objectPointer() == other.objectPointer() && v.Type().IsExternRef() == other.Type().IsExternRef()
}

// externalized reports whether v is a non-null externref that guest code made
// from one of its own references with extern.convert_any. The payload keeps
// the original type with the flag set. A host externref that a guest converted
// with any.convert_extern and back has the flag too. But native code types it
// as anyref, which no guest object has.
func (v Value) externalized() bool {
	if !v.Type().IsExternRef() || v.IsNullRef() {
		return false
	}
	payload := (*[16]byte)(unsafe.Pointer(&v.raw.Value))
	return payload[payloadExternalized] != 0 && payload[3] != heapAny
}

func valuesToC(vals []Value) ([]C.WasmEdge_Value, error) {
	if len(vals) == 0 {
		return nil, nil
	}
	out := make([]C.WasmEdge_Value, len(vals))
	for i, v := range vals {
		if err := v.validate(); err != nil {
			return nil, fmt.Errorf("argument %d: %w", i, err)
		}
		out[i] = v.raw
	}
	return out, nil
}

// fitArgsToParams gives each reference argument in cparams that fits its
// parameter the type of the parameter. Native WasmEdge checks that the
// parameter type matches the argument type, which is the reverse of subtyping.
// If the arguments keep their own types, native WasmEdge rejects a non-null
// funcref result for a funcref parameter. It also accepts a structref for a
// parameter of a concrete struct type, even if the object does not have that
// type. For a guest function, strict therefore makes fitArgsToParams reject a
// non-null reference if the binding cannot tell whether it fits.
func fitArgsToParams(cparams []C.WasmEdge_Value, ftPtr *C.WasmEdge_FunctionTypeContext, strict bool) error {
	if ftPtr == nil || len(cparams) == 0 {
		return nil
	}
	n := C.WasmEdge_FunctionTypeGetParametersLength(ftPtr)
	if int(n) != len(cparams) {
		return nil // Native code reports the mismatch.
	}
	types := make([]C.WasmEdge_ValType, int(n))
	n = C.WasmEdge_FunctionTypeGetParameters(ftPtr, unsafe.SliceData(types), n)
	for i, ct := range types[:int(n)] {
		want, arg := valTypeFromC(ct), Value{raw: cparams[i]}
		got, null := arg.Type(), arg.IsNullRef()
		switch {
		case null && want.IsRef() && !want.IsRefNull():
			// Native code checks whether the type of the argument is
			// nullable, instead of the type of the parameter.
			return fmt.Errorf("%w: argument %d for a %s parameter", ErrNonNullRequired, i, want)
		case !want.IsRef() || got.Equal(want):
		case null && want.hierarchy() == indexedRefs:
			// Native code checks whether the null fits the type that the
			// index names, which can be a struct type.
		case slotAccepts(want, got, null):
			cparams[i].Type = ct
		case strict && got.IsRef() && !null:
			return fmt.Errorf("%w: guest argument %d: want %s, got %s", ErrTypeMismatch, i, want, got)
		}
	}
	return nil
}

// referenceOrigin reports whether v is a non-null funcref or a reference to a
// guest object. It also returns the lifetime of the module that v came from,
// if the binding knows it.
func (v Value) referenceOrigin() (origin *nativeLifetime, ref bool) {
	if v.functionPointer() != nil {
		if v.function == nil {
			return nil, true
		}
		// The view never changes after the binding sets it, unlike the owner.
		return v.function.h.view, true
	}
	return v.origin, v.guestObject()
}

// checkGuestArgs checks the references in params for a call of a guest
// function of the module that callee guards. A nil callee stands for a module
// that a run instantiates.
//
// Native guest code can retain references after the call. The C API cannot
// report whether the guest code did so, and it cannot keep the target of a
// reference alive. A reference that came from the called module is safe,
// because its target stays alive while the module is alive. The exceptions
// are the cases that the package documentation lists as unchecked.
func checkGuestArgs(params []Value, callee *nativeLifetime) error {
	for i, val := range params {
		origin, ref := val.referenceOrigin()
		switch {
		case !ref || (origin != nil && origin == callee):
		case origin == nil:
			return fmt.Errorf("%w: guest argument %d is a non-null reference that the binding cannot trace to the called module", ErrInvalidArgument, i)
		case origin.isClosed():
			return fmt.Errorf("%w: guest argument %d comes from a module that is no longer open", ErrClosed, i)
		default:
			return fmt.Errorf("%w: guest argument %d is a non-null reference from outside the called module", ErrInvalidArgument, i)
		}
	}
	return nil
}

// standaloneHost reports whether f is a standalone Go host function. Such a
// function can retain native arguments in guest storage only through the
// checked APIs of the binding. The caller holds a lease on f.
func (f *Function) standaloneHost() bool {
	_, host := f.pinTarget().owner.(*Function)
	return host
}

func (f *Function) checkInvocationArgs(params []Value, ePtr *C.WasmEdge_ExecutorContext) error {
	switch {
	case f.standaloneHost():
		return checkHostArgs(params, ePtr)
	case f.fromValue:
		// The value that f came from shows only that its module or callback
		// can reach the function. It does not show that the function belongs
		// to that module or callback.
		for i, val := range params {
			if _, ref := val.referenceOrigin(); ref {
				return fmt.Errorf("%w: guest argument %d is a non-null reference, and the binding cannot tell which module the called function, taken from a reference value, belongs to", ErrInvalidArgument, i)
			}
		}
		return nil
	}
	return checkGuestArgs(params, f.pinTarget().life)
}

// checkHostArgs checks the references in params for a call of a standalone
// host function through the executor of ePtr. Native code uses the module of
// a guest object to resolve the type of the object when the call returns it.
// For this reason, pinFunctionValues keeps that module open for the call.
func checkHostArgs(params []Value, ePtr *C.WasmEdge_ExecutorContext) error {
	for i, val := range params {
		switch {
		case val.functionPointer() != nil:
			if err := checkIsolatedFunctionArg(i, val, ePtr); err != nil {
				return err
			}
		case !val.guestObject():
		case val.origin == nil:
			return fmt.Errorf("%w: argument %d is a guest object that the binding cannot trace to its module", ErrInvalidArgument, i)
		case val.origin.isClosed():
			return fmt.Errorf("%w: argument %d comes from a module that is no longer open", ErrClosed, i)
		}
	}
	return nil
}

// checkIsolatedFunctionArg refuses a function of a VM that keeps its modules
// to itself as an argument of a standalone host function. The host function
// can call it through any executor. A call on the executor of the VM can pass
// such a function. A call in a callback of a call of the VM, whose gate the
// caller holds, can also pass it.
func checkIsolatedFunctionArg(i int, val Value, ePtr *C.WasmEdge_ExecutorContext) error {
	if val.function == nil {
		return nil
	}
	vm, ok := val.function.h.currentOwner().(*VM)
	if !ok || !vm.isolated {
		return nil
	}
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil // The lease of the function reports the closed VM.
	}
	defer vm.h.releaseRLock()
	owner := C.WasmEdge_VMGetExecutorContext(ptr)
	if owner == ePtr || bool(C.wasmedgego_InExecutorCallback(owner)) {
		return nil
	}
	return errIsolated(fmt.Sprintf("passing a function of such a VM as argument %d of a host function through another executor", i))
}

// pinFunctionValues leases the functions of the funcrefs in vals, and the
// modules of the guest objects, for a call. It keeps the owners of those
// modules reachable until the caller calls the returned release. If not, the
// collection of an owner deletes its module and does not wait for the leases.
func pinFunctionValues(vals []Value, alreadyPinned *Function) (func(), error) {
	var pinned []*Function
	var origins []*nativeLifetime
	var owners []any
	release := func() {
		for _, fn := range pinned {
			fn.h.releaseRLock()
		}
		for _, origin := range origins {
			origin.release()
		}
		runtime.KeepAlive(owners)
	}
	for _, val := range vals {
		if origin := val.origin; origin != nil && val.guestObject() && !slices.Contains(origins, origin) {
			if err := origin.tryAcquire(); err != nil {
				release()
				return nil, err
			}
			origins = append(origins, origin)
			owners = append(owners, val.owner)
		}
		fn := val.function
		if fn == nil || fn == alreadyPinned || slices.Contains(pinned, fn) {
			continue
		}
		if _, err := fn.h.acquireRLock(); err != nil {
			release()
			return nil, err
		}
		pinned = append(pinned, fn)
	}
	return release, nil
}

func invocationValues(cvals []C.WasmEdge_Value, params []Value, pin nativeViewOwner) []Value {
	if len(cvals) == 0 {
		return nil
	}
	out := make([]Value, len(cvals))
	for i, cv := range cvals {
		out[i] = Value{raw: cv}
		if out[i].guestObject() {
			out[i].origin, out[i].owner = pin.life, pin.owner
			// A host function returns only objects that it received, which
			// keep the module that they came from.
			for _, param := range params {
				if param.guestObject() && param.objectPointer() == out[i].objectPointer() {
					out[i].origin, out[i].owner = param.origin, param.owner
					break
				}
			}
		}
		ptr := out[i].functionPointer()
		if ptr == nil {
			continue
		}
		for _, param := range params {
			if param.function != nil && param.functionPointer() == ptr {
				out[i].function = param.function
				break
			}
		}
		if out[i].function == nil && pin.life != nil {
			out[i].function = newValueFunction(ptr, pin)
		}
	}
	return out
}
