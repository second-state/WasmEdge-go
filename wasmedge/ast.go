package wasmedge

// #include "shims.h"
import "C"
import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

// ErrWrongExternalType reports a request for a type descriptor that does not
// match the external type of an import or export. For example, FunctionType
// returns this error for a memory import or export.
var ErrWrongExternalType = errors.New("wasmedge: external type mismatch")

// ASTModule wraps WasmEdge_ASTModuleContext, which represents a parsed
// WebAssembly AST.
type ASTModule struct {
	h cHandle[*C.WasmEdge_ASTModuleContext]
	// inPlace orders native validation, which writes the module in place,
	// against native code that reads it. To use the module under the gate of
	// an executor, take both with leaseWith.
	inPlace executionGate
	// validated records a successful [Validator.Validate], which resolves
	// the types that tag descriptors refer to.
	validated atomic.Bool
	// storesOnce and stores cache the result of storesReferencesOutside.
	storesOnce sync.Once
	stores     bool
	// aot marks a module that an AOT loader parsed. Such a loader can omit
	// the function bodies from the native AST. For this reason, aotSource
	// keeps the source, if it is available, for serialization.
	aot       bool
	aotSource []byte
}

func deleteASTModule(ptr *C.WasmEdge_ASTModuleContext) {
	C.WasmEdge_ASTModuleDelete(ptr)
}

// storesReferencesOutside reports whether the module of aPtr, which the caller
// leases, can put a reference anywhere other than in itself. It scans the
// binary that native code serializes the module to, once, unless the loader
// scanned the binary that it parsed. A module that does not serialize counts
// as one that can.
func (a *ASTModule) storesReferencesOutside(aPtr *C.WasmEdge_ASTModuleContext) bool {
	a.storesOnce.Do(func() {
		wasm, err := serializeAST(aPtr)
		a.stores = err != nil || storesReferencesOutside(wasm)
	})
	return a.stores
}

// keepAOTSource takes ownership of the original Wasm, which a loader with
// legacyElements parsed. If a native library does not expose it,
// storesReferencesOutside uses its usual scan.
func (a *ASTModule) keepAOTSource(wasm []byte, legacyElements bool) {
	a.aot, a.aotSource = true, wasm
	if wasm != nil {
		a.storesOnce.Do(func() { a.stores = storesReferencesOutsideAs(wasm, legacyElements) })
	}
}

func serializeAST(aPtr *C.WasmEdge_ASTModuleContext) ([]byte, error) {
	loader := C.WasmEdge_LoaderCreate(nil)
	if loader == nil {
		return nil, ErrAllocationFailed
	}
	defer C.WasmEdge_LoaderDelete(loader)
	var cbytes C.WasmEdge_Bytes
	if err := checkResult(C.WasmEdge_LoaderSerializeASTModule(loader, aPtr, &cbytes)); err != nil {
		return nil, err
	}
	defer C.WasmEdge_BytesDelete(cbytes)
	if cbytes.Length == 0 || cbytes.Buf == nil {
		return nil, nil
	}
	return append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(cbytes.Buf)), int(cbytes.Length))...), nil
}

// read leases the module for native code that reads it. The lease waits for
// a validation of the module. A host callback, whose caller can hold the
// module, gets ErrWrongVMWorkflow instead of a wait.
func (a *ASTModule) read() (*C.WasmEdge_ASTModuleContext, func(), error) {
	return a.leaseWith(nil, false, gateLease{})
}

// write leases the module for native code that writes it in place, such as
// validation. The lease waits for the other uses of the module.
func (a *ASTModule) write() (*C.WasmEdge_ASTModuleContext, func(), error) {
	return a.leaseWith(nil, true, gateLease{})
}

// leaseWith leases the module, for native code that writes it in place if
// write is true, and takes gate. See lockTogether. If ctx is not nil, the
// waits end once ctx is done. The returned function ends only the lease of
// the module, and only its first call has an effect. A host callback, which
// cannot wait for gate, passes no gate.
func (a *ASTModule) leaseWith(ctx context.Context, write bool, gate gateLease) (*C.WasmEdge_ASTModuleContext, func(), error) {
	ptr, err := a.h.acquireRLock()
	if err != nil {
		return nil, nil, err
	}
	module := gateLease{gate: &a.inPlace, write: write}
	if !inAnyCallback() {
		err = lockTogether(ctx, module, gate)
	} else if !module.tryLock() {
		err = fmt.Errorf("%w: in a host callback, using an ASTModule that a validation uses", ErrWrongVMWorkflow)
	}
	if err != nil {
		a.h.releaseRLock()
		return nil, nil, err
	}
	return ptr, sync.OnceFunc(func() {
		module.unlock()
		a.h.releaseRLock()
	}), nil
}

func newOwnedASTModule(ptr *C.WasmEdge_ASTModuleContext) *ASTModule {
	ast := &ASTModule{}
	ast.h.initOwned(ast, ptr, deleteASTModule, func() { ast.aotSource = nil })
	return ast
}

// Close releases the native WasmEdge_ASTModuleContext if the ASTModule owns
// it.
func (a *ASTModule) Close() error {
	if a == nil {
		return nil
	}
	return a.h.closeWith(deleteASTModule)
}

// Imports returns all import descriptors that the AST module declares.
func (a *ASTModule) Imports() ([]*ImportType, error) {
	ptr, release, err := a.read()
	if err != nil {
		return nil, err
	}
	defer release()

	n := C.WasmEdge_ASTModuleListImportsLength(ptr)
	if n == 0 {
		return nil, nil
	}
	cimps := make([]*C.WasmEdge_ImportTypeContext, int(n))
	actual := C.WasmEdge_ASTModuleListImports(ptr, unsafe.SliceData(cimps), n)
	cimps = cimps[:int(actual)]

	out := make([]*ImportType, len(cimps))
	for i, cimp := range cimps {
		out[i] = &ImportType{ptr: cimp, ast: a}
	}
	return out, nil
}

// Exports returns all export descriptors that the AST module declares.
func (a *ASTModule) Exports() ([]*ExportType, error) {
	ptr, release, err := a.read()
	if err != nil {
		return nil, err
	}
	defer release()

	n := C.WasmEdge_ASTModuleListExportsLength(ptr)
	if n == 0 {
		return nil, nil
	}
	cexps := make([]*C.WasmEdge_ExportTypeContext, int(n))
	actual := C.WasmEdge_ASTModuleListExports(ptr, unsafe.SliceData(cexps), n)
	cexps = cexps[:int(actual)]

	out := make([]*ExportType, len(cexps))
	for i, cexp := range cexps {
		out[i] = &ExportType{ptr: cexp, ast: a}
	}
	return out, nil
}

// FunctionType wraps WasmEdge_FunctionTypeContext, which describes the value
// types of the parameters and results of a WebAssembly function.
type FunctionType struct {
	h cHandle[*C.WasmEdge_FunctionTypeContext]
}

func deleteFunctionType(ptr *C.WasmEdge_FunctionTypeContext) {
	C.WasmEdge_FunctionTypeDelete(ptr)
}

func newBorrowedFunctionType(ptr *C.WasmEdge_FunctionTypeContext, owner nativeViewOwner) *FunctionType {
	if ptr == nil {
		return nil
	}
	ft := &FunctionType{}
	ft.h.initBorrowed(ptr, owner)
	return ft
}

// NewFunctionType creates an owned [*FunctionType] from parameter and result
// types.
func NewFunctionType(params, results []ValType) (*FunctionType, error) {
	if uint64(len(params)) > math.MaxUint32 || uint64(len(results)) > math.MaxUint32 {
		return nil, fmt.Errorf("%w: signature arity exceeds uint32", ErrInvalidArgument)
	}
	var cparams []C.WasmEdge_ValType
	var pParams *C.WasmEdge_ValType
	if len(params) > 0 {
		cparams = make([]C.WasmEdge_ValType, len(params))
		for i, vt := range params {
			cparams[i] = vt.toC()
		}
		pParams = unsafe.SliceData(cparams)
	}
	var cresults []C.WasmEdge_ValType
	var pResults *C.WasmEdge_ValType
	if len(results) > 0 {
		cresults = make([]C.WasmEdge_ValType, len(results))
		for i, vt := range results {
			cresults[i] = vt.toC()
		}
		pResults = unsafe.SliceData(cresults)
	}

	ptr := C.WasmEdge_FunctionTypeCreate(
		pParams, C.uint32_t(len(params)),
		pResults, C.uint32_t(len(results)),
	)
	runtime.KeepAlive(cparams)
	runtime.KeepAlive(cresults)
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	ft := &FunctionType{}
	ft.h.initOwned(ft, ptr, deleteFunctionType, nil)
	return ft, nil
}

// Close releases the native WasmEdge_FunctionTypeContext if ft owns it.
func (ft *FunctionType) Close() error {
	if ft == nil {
		return nil
	}
	return ft.h.closeWith(deleteFunctionType)
}

// ParamCount returns the number of parameters in the function signature.
func (ft *FunctionType) ParamCount() (int, error) {
	ptr, err := ft.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer ft.h.releaseRLock()
	return int(C.WasmEdge_FunctionTypeGetParametersLength(ptr)), nil
}

// Params returns the parameter value types of the function signature.
func (ft *FunctionType) Params() ([]ValType, error) {
	ptr, err := ft.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer ft.h.releaseRLock()

	n := C.WasmEdge_FunctionTypeGetParametersLength(ptr)
	if n == 0 {
		return nil, nil
	}
	cvals := make([]C.WasmEdge_ValType, int(n))
	actual := C.WasmEdge_FunctionTypeGetParameters(ptr, unsafe.SliceData(cvals), n)
	cvals = cvals[:int(actual)]
	out := make([]ValType, len(cvals))
	for i, cv := range cvals {
		out[i] = valTypeFromC(cv)
	}
	return out, nil
}

// ResultCount returns the number of return values in the function signature.
func (ft *FunctionType) ResultCount() (int, error) {
	ptr, err := ft.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer ft.h.releaseRLock()
	return int(C.WasmEdge_FunctionTypeGetReturnsLength(ptr)), nil
}

// Results returns the return value types of the function signature.
func (ft *FunctionType) Results() ([]ValType, error) {
	ptr, err := ft.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer ft.h.releaseRLock()

	n := C.WasmEdge_FunctionTypeGetReturnsLength(ptr)
	if n == 0 {
		return nil, nil
	}
	cvals := make([]C.WasmEdge_ValType, int(n))
	actual := C.WasmEdge_FunctionTypeGetReturns(ptr, unsafe.SliceData(cvals), n)
	cvals = cvals[:int(actual)]
	out := make([]ValType, len(cvals))
	for i, cv := range cvals {
		out[i] = valTypeFromC(cv)
	}
	return out, nil
}

// TableType wraps WasmEdge_TableTypeContext.
type TableType struct {
	h cHandle[*C.WasmEdge_TableTypeContext]
}

func deleteTableType(ptr *C.WasmEdge_TableTypeContext) {
	C.WasmEdge_TableTypeDelete(ptr)
}

func newBorrowedTableType(ptr *C.WasmEdge_TableTypeContext, owner nativeViewOwner) *TableType {
	if ptr == nil {
		return nil
	}
	tt := &TableType{}
	tt.h.initBorrowed(ptr, owner)
	return tt
}

// NewTableType creates an owned [*TableType] with the given reference element
// type and size [Limits]. WebAssembly has no shared tables, so `limits.Shared`
// must be false. A table with 32-bit limits has at most 2^32-1 elements.
func NewTableType(refType ValType, limits Limits) (*TableType, error) {
	if !refType.IsRef() {
		return nil, fmt.Errorf("%w: table element type %s is not a reference type", ErrInvalidArgument, refType)
	}
	if limits.Shared {
		return nil, fmt.Errorf("%w: table limits cannot be shared", ErrInvalidArgument)
	}
	if !limits.Memory64 && (limits.Min > math.MaxUint32 || (limits.HasMax && limits.Max > math.MaxUint32)) {
		return nil, fmt.Errorf("%w: a table with 32-bit limits has at most %d elements", ErrInvalidArgument, uint64(math.MaxUint32))
	}
	clim, err := limits.newCContext()
	if err != nil {
		return nil, err
	}
	defer C.WasmEdge_LimitDelete(clim)

	ptr := C.WasmEdge_TableTypeCreate(refType.toC(), clim)
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	tt := &TableType{}
	tt.h.initOwned(tt, ptr, deleteTableType, nil)
	return tt, nil
}

// Close releases the native WasmEdge_TableTypeContext if tt owns it.
func (tt *TableType) Close() error {
	if tt == nil {
		return nil
	}
	return tt.h.closeWith(deleteTableType)
}

// RefType returns the reference [ValType] stored in the table.
func (tt *TableType) RefType() (ValType, error) {
	ptr, err := tt.h.acquireRLock()
	if err != nil {
		return ValType{}, err
	}
	defer tt.h.releaseRLock()
	return valTypeFromC(C.WasmEdge_TableTypeGetRefType(ptr)), nil
}

// Limits returns the table size [Limits].
func (tt *TableType) Limits() (Limits, error) {
	ptr, err := tt.h.acquireRLock()
	if err != nil {
		return Limits{}, err
	}
	defer tt.h.releaseRLock()
	return limitsFromC(C.WasmEdge_TableTypeGetLimit(ptr)), nil
}

// MemoryType wraps WasmEdge_MemoryTypeContext.
type MemoryType struct {
	h cHandle[*C.WasmEdge_MemoryTypeContext]
}

func deleteMemoryType(ptr *C.WasmEdge_MemoryTypeContext) {
	C.WasmEdge_MemoryTypeDelete(ptr)
}

func newBorrowedMemoryType(ptr *C.WasmEdge_MemoryTypeContext, owner nativeViewOwner) *MemoryType {
	if ptr == nil {
		return nil
	}
	mt := &MemoryType{}
	mt.h.initBorrowed(ptr, owner)
	return mt
}

// NewMemoryType creates an owned [*MemoryType] with the given page [Limits].
func NewMemoryType(limits Limits) (*MemoryType, error) {
	clim, err := limits.newCContext()
	if err != nil {
		return nil, err
	}
	defer C.WasmEdge_LimitDelete(clim)

	ptr := C.WasmEdge_MemoryTypeCreate(clim)
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	mt := &MemoryType{}
	mt.h.initOwned(mt, ptr, deleteMemoryType, nil)
	return mt, nil
}

// Close releases the native WasmEdge_MemoryTypeContext if mt owns it.
func (mt *MemoryType) Close() error {
	if mt == nil {
		return nil
	}
	return mt.h.closeWith(deleteMemoryType)
}

// Limits returns the memory page [Limits].
func (mt *MemoryType) Limits() (Limits, error) {
	ptr, err := mt.h.acquireRLock()
	if err != nil {
		return Limits{}, err
	}
	defer mt.h.releaseRLock()
	return limitsFromC(C.WasmEdge_MemoryTypeGetLimit(ptr)), nil
}

// GlobalType wraps WasmEdge_GlobalTypeContext.
type GlobalType struct {
	h cHandle[*C.WasmEdge_GlobalTypeContext]
}

func deleteGlobalType(ptr *C.WasmEdge_GlobalTypeContext) {
	C.WasmEdge_GlobalTypeDelete(ptr)
}

func newBorrowedGlobalType(ptr *C.WasmEdge_GlobalTypeContext, owner nativeViewOwner) *GlobalType {
	if ptr == nil {
		return nil
	}
	gt := &GlobalType{}
	gt.h.initBorrowed(ptr, owner)
	return gt
}

// NewGlobalType creates an owned [*GlobalType] with the given value type and
// mutability.
func NewGlobalType(valType ValType, mut Mutability) (*GlobalType, error) {
	if !mut.known() {
		return nil, unknownValue(mut)
	}
	ptr := C.WasmEdge_GlobalTypeCreate(valType.toC(), C.enum_WasmEdge_Mutability(mut))
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	gt := &GlobalType{}
	gt.h.initOwned(gt, ptr, deleteGlobalType, nil)
	return gt, nil
}

// Close releases the native WasmEdge_GlobalTypeContext if gt owns it.
func (gt *GlobalType) Close() error {
	if gt == nil {
		return nil
	}
	return gt.h.closeWith(deleteGlobalType)
}

// ValType returns the global's [ValType].
func (gt *GlobalType) ValType() (ValType, error) {
	ptr, err := gt.h.acquireRLock()
	if err != nil {
		return ValType{}, err
	}
	defer gt.h.releaseRLock()
	return valTypeFromC(C.WasmEdge_GlobalTypeGetValType(ptr)), nil
}

// Mutability returns whether the global is immutable or mutable.
func (gt *GlobalType) Mutability() (Mutability, error) {
	ptr, err := gt.h.acquireRLock()
	if err != nil {
		return MutabilityConst, err
	}
	defer gt.h.releaseRLock()
	return Mutability(C.WasmEdge_GlobalTypeGetMutability(ptr)), nil
}

// TagType wraps a borrowed WasmEdge_TagTypeContext (exception-handling
// proposal).
type TagType struct {
	h cHandle[*C.WasmEdge_TagTypeContext]
	// ast is the unresolved module of an import or export descriptor.
	ast *ASTModule
}

func newBorrowedTagType(ptr *C.WasmEdge_TagTypeContext, owner nativeViewOwner) *TagType {
	if ptr == nil {
		return nil
	}
	tt := &TagType{}
	tt.h.initBorrowed(ptr, owner)
	return tt
}

// FunctionType returns the borrowed [*FunctionType] signature of the tag. For
// a tag of an [*ASTModule] import or export, it returns [ErrNotValidated] until
// [Validator.Validate] succeeds on that module. This is because native code
// reads a type, and only validation makes sure that this type exists.
func (tt *TagType) FunctionType() (*FunctionType, error) {
	ptr, err := tt.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer tt.h.releaseRLock()
	if tt.ast != nil {
		_, release, err := tt.ast.read()
		if err != nil {
			return nil, err
		}
		defer release()
		if !tt.ast.validated.Load() {
			return nil, fmt.Errorf("%w: validate the module before reading tag types", ErrNotValidated)
		}
	}
	ftPtr := C.WasmEdge_TagTypeGetFunctionType(ptr)
	if ftPtr == nil {
		return nil, ErrAllocationFailed
	}
	return newBorrowedFunctionType(ftPtr, tt.h.pinTarget(tt)), nil
}

// ImportType describes an import entry in an [*ASTModule].
type ImportType struct {
	ptr *C.WasmEdge_ImportTypeContext
	ast *ASTModule
}

func (it *ImportType) ExternalType() (ExternalType, error) {
	if it == nil || it.ast == nil {
		return 0, ErrClosed
	}
	_, release, err := it.ast.read()
	if err != nil {
		return 0, err
	}
	defer release()
	return ExternalType(C.WasmEdge_ImportTypeGetExternalType(it.ptr)), nil
}

func (it *ImportType) ModuleName() (string, error) {
	if it == nil || it.ast == nil {
		return "", ErrClosed
	}
	_, release, err := it.ast.read()
	if err != nil {
		return "", err
	}
	defer release()
	return fromWasmEdgeString(C.WasmEdge_ImportTypeGetModuleName(it.ptr)), nil
}

func (it *ImportType) ExternalName() (string, error) {
	if it == nil || it.ast == nil {
		return "", ErrClosed
	}
	_, release, err := it.ast.read()
	if err != nil {
		return "", err
	}
	defer release()
	return fromWasmEdgeString(C.WasmEdge_ImportTypeGetExternalName(it.ptr)), nil
}

func (it *ImportType) FunctionType() (*FunctionType, error) {
	if it == nil || it.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := it.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ImportTypeGetExternalType(it.ptr)) != ExternalFunction {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ImportTypeGetFunctionType(astPtr, it.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	return newBorrowedFunctionType(p, it.ast.h.pinTarget(it.ast)), nil
}

func (it *ImportType) TableType() (*TableType, error) {
	if it == nil || it.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := it.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ImportTypeGetExternalType(it.ptr)) != ExternalTable {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ImportTypeGetTableType(astPtr, it.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	return newBorrowedTableType(p, it.ast.h.pinTarget(it.ast)), nil
}

func (it *ImportType) MemoryType() (*MemoryType, error) {
	if it == nil || it.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := it.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ImportTypeGetExternalType(it.ptr)) != ExternalMemory {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ImportTypeGetMemoryType(astPtr, it.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	return newBorrowedMemoryType(p, it.ast.h.pinTarget(it.ast)), nil
}

func (it *ImportType) GlobalType() (*GlobalType, error) {
	if it == nil || it.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := it.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ImportTypeGetExternalType(it.ptr)) != ExternalGlobal {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ImportTypeGetGlobalType(astPtr, it.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	return newBorrowedGlobalType(p, it.ast.h.pinTarget(it.ast)), nil
}

func (it *ImportType) TagType() (*TagType, error) {
	if it == nil || it.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := it.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ImportTypeGetExternalType(it.ptr)) != ExternalTag {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ImportTypeGetTagType(astPtr, it.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	tt := newBorrowedTagType(p, it.ast.h.pinTarget(it.ast))
	tt.ast = it.ast
	return tt, nil
}

// ExportType describes an export entry in an [*ASTModule].
type ExportType struct {
	ptr *C.WasmEdge_ExportTypeContext
	ast *ASTModule
}

func (et *ExportType) ExternalType() (ExternalType, error) {
	if et == nil || et.ast == nil {
		return 0, ErrClosed
	}
	_, release, err := et.ast.read()
	if err != nil {
		return 0, err
	}
	defer release()
	return ExternalType(C.WasmEdge_ExportTypeGetExternalType(et.ptr)), nil
}

func (et *ExportType) ExternalName() (string, error) {
	if et == nil || et.ast == nil {
		return "", ErrClosed
	}
	_, release, err := et.ast.read()
	if err != nil {
		return "", err
	}
	defer release()
	return fromWasmEdgeString(C.WasmEdge_ExportTypeGetExternalName(et.ptr)), nil
}

func (et *ExportType) FunctionType() (*FunctionType, error) {
	if et == nil || et.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := et.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ExportTypeGetExternalType(et.ptr)) != ExternalFunction {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ExportTypeGetFunctionType(astPtr, et.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	return newBorrowedFunctionType(p, et.ast.h.pinTarget(et.ast)), nil
}

func (et *ExportType) TableType() (*TableType, error) {
	if et == nil || et.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := et.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ExportTypeGetExternalType(et.ptr)) != ExternalTable {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ExportTypeGetTableType(astPtr, et.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	return newBorrowedTableType(p, et.ast.h.pinTarget(et.ast)), nil
}

func (et *ExportType) MemoryType() (*MemoryType, error) {
	if et == nil || et.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := et.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ExportTypeGetExternalType(et.ptr)) != ExternalMemory {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ExportTypeGetMemoryType(astPtr, et.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	return newBorrowedMemoryType(p, et.ast.h.pinTarget(et.ast)), nil
}

func (et *ExportType) GlobalType() (*GlobalType, error) {
	if et == nil || et.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := et.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ExportTypeGetExternalType(et.ptr)) != ExternalGlobal {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ExportTypeGetGlobalType(astPtr, et.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	return newBorrowedGlobalType(p, et.ast.h.pinTarget(et.ast)), nil
}

func (et *ExportType) TagType() (*TagType, error) {
	if et == nil || et.ast == nil {
		return nil, ErrClosed
	}
	astPtr, release, err := et.ast.read()
	if err != nil {
		return nil, err
	}
	defer release()
	if ExternalType(C.WasmEdge_ExportTypeGetExternalType(et.ptr)) != ExternalTag {
		return nil, ErrWrongExternalType
	}
	p := C.WasmEdge_ExportTypeGetTagType(astPtr, et.ptr)
	if p == nil {
		return nil, ErrWrongExternalType
	}
	tt := newBorrowedTagType(p, et.ast.h.pinTarget(et.ast))
	tt.ast = et.ast
	return tt, nil
}
