package wasmedge

// #include "shims.h"
import "C"
import (
	"encoding/binary"
	"fmt"
	"strconv"
)

// ValType describes a WebAssembly value type. Examples are i32, i64, f32,
// f64, v128, funcref, externref, and the GC and typed reference types. ValType
// is an immutable, comparable value struct that owns no heap memory.
type ValType struct {
	raw [8]byte
}

func valTypeFromC(ct C.WasmEdge_ValType) ValType {
	var vt ValType
	for i := range vt.raw {
		vt.raw[i] = uint8(ct.Data[i])
	}
	return vt
}

func (vt ValType) toC() C.WasmEdge_ValType {
	var ct C.WasmEdge_ValType
	for i := range vt.raw {
		ct.Data[i] = C.uint8_t(vt.raw[i])
	}
	return ct
}

func ValTypeI32() ValType       { return valTypeFromC(C.WasmEdge_ValTypeGenI32()) }
func ValTypeI64() ValType       { return valTypeFromC(C.WasmEdge_ValTypeGenI64()) }
func ValTypeF32() ValType       { return valTypeFromC(C.WasmEdge_ValTypeGenF32()) }
func ValTypeF64() ValType       { return valTypeFromC(C.WasmEdge_ValTypeGenF64()) }
func ValTypeV128() ValType      { return valTypeFromC(C.WasmEdge_ValTypeGenV128()) }
func ValTypeFuncRef() ValType   { return valTypeFromC(C.WasmEdge_ValTypeGenFuncRef()) }
func ValTypeExternRef() ValType { return valTypeFromC(C.WasmEdge_ValTypeGenExternRef()) }

func (vt ValType) Equal(other ValType) bool {
	return bool(C.WasmEdge_ValTypeIsEqual(vt.toC(), other.toC()))
}

func (vt ValType) IsI32() bool  { return bool(C.WasmEdge_ValTypeIsI32(vt.toC())) }
func (vt ValType) IsI64() bool  { return bool(C.WasmEdge_ValTypeIsI64(vt.toC())) }
func (vt ValType) IsF32() bool  { return bool(C.WasmEdge_ValTypeIsF32(vt.toC())) }
func (vt ValType) IsF64() bool  { return bool(C.WasmEdge_ValTypeIsF64(vt.toC())) }
func (vt ValType) IsV128() bool { return bool(C.WasmEdge_ValTypeIsV128(vt.toC())) }

// IsFuncRef reports whether vt is a reference type whose heap type is the
// abstract func or nofunc type. A concrete type index can name a function,
// struct, or array type. The C API cannot tell which, so IsFuncRef reports
// false for such a reference type.
func (vt ValType) IsFuncRef() bool { return vt.hierarchy() == funcRefs }

func (vt ValType) IsExternRef() bool { return bool(C.WasmEdge_ValTypeIsExternRef(vt.toC())) }
func (vt ValType) IsRef() bool       { return bool(C.WasmEdge_ValTypeIsRef(vt.toC())) }
func (vt ValType) IsRefNull() bool   { return bool(C.WasmEdge_ValTypeIsRefNull(vt.toC())) }

func (vt ValType) String() string {
	switch {
	case vt.IsI32():
		return "i32"
	case vt.IsI64():
		return "i64"
	case vt.IsF32():
		return "f32"
	case vt.IsF64():
		return "f64"
	case vt.IsV128():
		return "v128"
	case vt.IsRef():
		return vt.refString()
	default:
		return fmt.Sprintf("valtype(%x)", vt.raw)
	}
}

// heapNames names the abstract heap types, and the shorthand of a nullable
// reference to each, in the text format.
var heapNames = map[byte][2]string{
	heapFunc:     {"func", "funcref"},
	heapExtern:   {"extern", "externref"},
	heapAny:      {"any", "anyref"},
	heapEq:       {"eq", "eqref"},
	heapI31:      {"i31", "i31ref"},
	heapStruct:   {"struct", "structref"},
	heapArray:    {"array", "arrayref"},
	heapNone:     {"none", "nullref"},
	heapNoFunc:   {"nofunc", "nullfuncref"},
	heapNoExtern: {"noextern", "nullexternref"},
	heapExn:      {"exn", "exnref"},
	heapNoExn:    {"noexn", "nullexnref"},
}

// refString writes the reference type vt as the text format does. For
// example, it writes funcref, (ref func), or (ref null 3) for a type index.
func (vt ValType) refString() string {
	null := ""
	if vt.IsRefNull() {
		null = "null "
	}
	if vt.raw[3] == heapTypeIndex {
		// Native code stores the index after the heap type code in the
		// byte order of the host.
		return "(ref " + null + strconv.FormatUint(uint64(binary.NativeEndian.Uint32(vt.raw[4:])), 10) + ")"
	}
	names, ok := heapNames[vt.raw[3]]
	switch {
	case !ok:
		return fmt.Sprintf("(ref %sheaptype(%#x))", null, vt.raw[3])
	case null != "":
		return names[1]
	}
	return "(ref " + names[0] + ")"
}

// These constants are the heap type codes of WasmEdge 0.19.0. The C API
// exposes a value type only as raw bytes. Byte 2 holds the type code, and
// byte 3 holds the heap type.
const (
	heapTypeIndex = 0x00
	heapNoExn     = 0x74
	heapNoFunc    = 0x73
	heapNoExtern  = 0x72
	heapNone      = 0x71
	heapFunc      = 0x70
	heapExtern    = 0x6f
	heapAny       = 0x6e
	heapEq        = 0x6d
	heapI31       = 0x6c
	heapStruct    = 0x6b
	heapArray     = 0x6a
	heapExn       = 0x69
)

type refHierarchy uint8

const (
	notRef refHierarchy = iota
	funcRefs
	externRefs
	anyRefs
	exnRefs
	// indexedRefs is the hierarchy of a reference to a type index. A type
	// index can name a function, struct, or array type. Only the module that
	// defines the index can tell which.
	indexedRefs
)

func (vt ValType) hierarchy() refHierarchy {
	if !vt.IsRef() {
		return notRef
	}
	switch vt.raw[3] {
	case heapFunc, heapNoFunc:
		return funcRefs
	case heapExtern, heapNoExtern:
		return externRefs
	case heapAny, heapEq, heapI31, heapStruct, heapArray, heapNone:
		return anyRefs
	case heapExn, heapNoExn:
		return exnRefs
	default:
		return indexedRefs
	}
}

// canBe reports whether a reference of hierarchy h can have a type of
// hierarchy other. A type index names a function, struct, or array type, and
// the C API cannot tell which. Thus it can be a type of the hierarchy of each
// of these types.
func (h refHierarchy) canBe(other refHierarchy) bool {
	return h == other ||
		(h == indexedRefs && (other == funcRefs || other == anyRefs)) ||
		(other == indexedRefs && (h == funcRefs || h == anyRefs))
}

// heapAccepts reports whether a non-null reference with heap type got is a
// member of heap type want. The caller compares type indices.
func heapAccepts(want, got byte) bool {
	switch want {
	case got:
		return true
	case heapAny:
		return got == heapEq || got == heapI31 || got == heapStruct || got == heapArray
	case heapEq:
		return got == heapI31 || got == heapStruct || got == heapArray
	default:
		return false
	}
}

// checkSlotValue returns an error if a native slot of type want cannot hold
// v. A slot is a table element, a global, or a result of a host function.
// Native code does not check the results of host functions. It copies only the
// 128-bit payload and reinterprets it as the slot type. Thus a mismatch can
// forge a reference.
func checkSlotValue(want ValType, v Value) error {
	got := v.Type()
	null := v.IsNullRef()
	if slotAccepts(want, got, null) {
		return nil
	}
	if null && want.IsRef() && !want.IsRefNull() {
		return fmt.Errorf("%w: %s slot", ErrNonNullRequired, want)
	}
	return fmt.Errorf("%w: want %s, got %s", ErrTypeMismatch, want, got)
}

func slotAccepts(want, got ValType, null bool) bool {
	if !want.IsRef() {
		return got.Equal(want)
	}
	wantH, gotH := want.hierarchy(), got.hierarchy()
	switch {
	case gotH == notRef:
		return false
	case null:
		return want.IsRefNull() && wantH.canBe(gotH)
	case wantH == indexedRefs || gotH == indexedRefs:
		// The same index can name different types in different modules,
		// so require the exact heap type.
		return wantH == gotH && [5]byte(want.raw[3:]) == [5]byte(got.raw[3:])
	default:
		return heapAccepts(want.raw[3], got.raw[3])
	}
}

// Mutability specifies whether a WebAssembly global is immutable (const) or
// mutable (var).
type Mutability uint32

const (
	MutabilityConst Mutability = Mutability(C.WasmEdge_Mutability_Const)
	MutabilityVar   Mutability = Mutability(C.WasmEdge_Mutability_Var)
)

// known reports whether m is MutabilityConst or MutabilityVar. For another
// value, native WasmEdge creates no global type and gives no reason.
func (m Mutability) known() bool { return m == MutabilityConst || m == MutabilityVar }

func (m Mutability) String() string {
	switch m {
	case MutabilityConst:
		return "const"
	case MutabilityVar:
		return "var"
	default:
		return fmt.Sprintf("Mutability(%d)", uint32(m))
	}
}

// ExternalType identifies the kind of an imported or exported WebAssembly item.
type ExternalType uint32

const (
	ExternalFunction ExternalType = ExternalType(C.WasmEdge_ExternalType_Function)
	ExternalTable    ExternalType = ExternalType(C.WasmEdge_ExternalType_Table)
	ExternalMemory   ExternalType = ExternalType(C.WasmEdge_ExternalType_Memory)
	ExternalGlobal   ExternalType = ExternalType(C.WasmEdge_ExternalType_Global)
	ExternalTag      ExternalType = ExternalType(C.WasmEdge_ExternalType_Tag)
)

func (t ExternalType) String() string {
	switch t {
	case ExternalFunction:
		return "function"
	case ExternalTable:
		return "table"
	case ExternalMemory:
		return "memory"
	case ExternalGlobal:
		return "global"
	case ExternalTag:
		return "tag"
	default:
		return fmt.Sprintf("ExternalType(%d)", uint32(t))
	}
}
