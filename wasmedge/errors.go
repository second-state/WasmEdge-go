package wasmedge

// #include "shims.h"
import "C"
import (
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
)

// ErrTerminate is the error that a [HostFunc] can return to terminate
// WebAssembly execution cleanly, without a runtime trap. It corresponds to
// WasmEdge_Result_Terminate.
var ErrTerminate = errors.New("wasmedge: execution terminated")

// ErrCategory identifies the category of a WasmEdge result code.
type ErrCategory uint8

const (
	ErrCategoryWASM      ErrCategory = ErrCategory(C.WasmEdge_ErrCategory_WASM)
	ErrCategoryUserLevel ErrCategory = ErrCategory(C.WasmEdge_ErrCategory_UserLevelError)
)

func (c ErrCategory) String() string {
	switch c {
	case ErrCategoryWASM:
		return "wasm"
	case ErrCategoryUserLevel:
		return "user"
	default:
		return fmt.Sprintf("ErrCategory(%d)", uint8(c))
	}
}

// ErrCode represents a 24-bit WasmEdge error code within ErrCategoryWASM.
// ErrCode implements error, so callers can use errors.Is to match runtime
// errors directly with an ErrCode constant, for example
// errors.Is(err, wasmedge.ErrFuncNotFound).
type ErrCode uint32

const (
	ErrCodeSuccess          ErrCode = ErrCode(C.WasmEdge_ErrCode_Success)
	ErrCodeTerminated       ErrCode = ErrCode(C.WasmEdge_ErrCode_Terminated)
	ErrRuntimeError         ErrCode = ErrCode(C.WasmEdge_ErrCode_RuntimeError)
	ErrCostLimitExceeded    ErrCode = ErrCode(C.WasmEdge_ErrCode_CostLimitExceeded)
	ErrWrongVMWorkflow      ErrCode = ErrCode(C.WasmEdge_ErrCode_WrongVMWorkflow)
	ErrFuncNotFound         ErrCode = ErrCode(C.WasmEdge_ErrCode_FuncNotFound)
	ErrAOTDisabled          ErrCode = ErrCode(C.WasmEdge_ErrCode_AOTDisabled)
	ErrInterrupted          ErrCode = ErrCode(C.WasmEdge_ErrCode_Interrupted)
	ErrNotValidated         ErrCode = ErrCode(C.WasmEdge_ErrCode_NotValidated)
	ErrNonNullRequired      ErrCode = ErrCode(C.WasmEdge_ErrCode_NonNullRequired)
	ErrSetValueToConst      ErrCode = ErrCode(C.WasmEdge_ErrCode_SetValueToConst)
	ErrSetValueErrorType    ErrCode = ErrCode(C.WasmEdge_ErrCode_SetValueErrorType)
	ErrUserDefError         ErrCode = ErrCode(C.WasmEdge_ErrCode_UserDefError)
	ErrInvalidAOTConfigure  ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidAOTConfigure)
	ErrAOTNotImpl           ErrCode = ErrCode(C.WasmEdge_ErrCode_AOTNotImpl)
	ErrLazyCompilationError ErrCode = ErrCode(C.WasmEdge_ErrCode_LazyCompilationError)

	// Load phase errors.
	ErrIllegalPath             ErrCode = ErrCode(C.WasmEdge_ErrCode_IllegalPath)
	ErrReadError               ErrCode = ErrCode(C.WasmEdge_ErrCode_ReadError)
	ErrUnexpectedEnd           ErrCode = ErrCode(C.WasmEdge_ErrCode_UnexpectedEnd)
	ErrMalformedMagic          ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedMagic)
	ErrMalformedVersion        ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedVersion)
	ErrMalformedSection        ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedSection)
	ErrSectionSizeMismatch     ErrCode = ErrCode(C.WasmEdge_ErrCode_SectionSizeMismatch)
	ErrLengthOutOfBounds       ErrCode = ErrCode(C.WasmEdge_ErrCode_LengthOutOfBounds)
	ErrJunkSection             ErrCode = ErrCode(C.WasmEdge_ErrCode_JunkSection)
	ErrIncompatibleFuncCode    ErrCode = ErrCode(C.WasmEdge_ErrCode_IncompatibleFuncCode)
	ErrIncompatibleDataCount   ErrCode = ErrCode(C.WasmEdge_ErrCode_IncompatibleDataCount)
	ErrDataCountRequired       ErrCode = ErrCode(C.WasmEdge_ErrCode_DataCountRequired)
	ErrMalformedImportKind     ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedImportKind)
	ErrMalformedExportKind     ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedExportKind)
	ErrExpectedZeroByte        ErrCode = ErrCode(C.WasmEdge_ErrCode_ExpectedZeroByte)
	ErrInvalidMut              ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidMut)
	ErrTooManyLocals           ErrCode = ErrCode(C.WasmEdge_ErrCode_TooManyLocals)
	ErrMalformedValType        ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedValType)
	ErrMalformedElemType       ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedElemType)
	ErrMalformedRefType        ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedRefType)
	ErrMalformedUTF8           ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedUTF8)
	ErrIntegerTooLarge         ErrCode = ErrCode(C.WasmEdge_ErrCode_IntegerTooLarge)
	ErrIntegerTooLong          ErrCode = ErrCode(C.WasmEdge_ErrCode_IntegerTooLong)
	ErrIllegalOpCode           ErrCode = ErrCode(C.WasmEdge_ErrCode_IllegalOpCode)
	ErrENDCodeExpected         ErrCode = ErrCode(C.WasmEdge_ErrCode_ENDCodeExpected)
	ErrIllegalGrammar          ErrCode = ErrCode(C.WasmEdge_ErrCode_IllegalGrammar)
	ErrIntrinsicsTableNotFound ErrCode = ErrCode(C.WasmEdge_ErrCode_IntrinsicsTableNotFound)
	ErrMalformedTable          ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedTable)
	ErrMalformedMemoryOpFlags  ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedMemoryOpFlags)
	ErrMalformedLimitFlags     ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedLimitFlags)
	ErrMalformedCatchFlags     ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedCatchFlags)
	ErrMalformedCastFlags      ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedCastFlags)

	// Validation phase errors.
	ErrInvalidAlignment           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidAlignment)
	ErrAlignmentTooLarge          ErrCode = ErrCode(C.WasmEdge_ErrCode_AlignmentTooLarge)
	ErrTypeCheckFailed            ErrCode = ErrCode(C.WasmEdge_ErrCode_TypeCheckFailed)
	ErrInvalidLabelIdx            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidLabelIdx)
	ErrInvalidLocalIdx            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidLocalIdx)
	ErrInvalidFieldIdx            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidFieldIdx)
	ErrInvalidFuncTypeIdx         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidFuncTypeIdx)
	ErrInvalidFuncIdx             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidFuncIdx)
	ErrInvalidTableIdx            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTableIdx)
	ErrInvalidMemoryIdx           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidMemoryIdx)
	ErrInvalidGlobalIdx           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidGlobalIdx)
	ErrInvalidTagIdx              ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTagIdx)
	ErrInvalidElemIdx             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidElemIdx)
	ErrInvalidDataIdx             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidDataIdx)
	ErrInvalidRefIdx              ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidRefIdx)
	ErrConstExprRequired          ErrCode = ErrCode(C.WasmEdge_ErrCode_ConstExprRequired)
	ErrDupExportName              ErrCode = ErrCode(C.WasmEdge_ErrCode_DupExportName)
	ErrImmutableGlobal            ErrCode = ErrCode(C.WasmEdge_ErrCode_ImmutableGlobal)
	ErrImmutableField             ErrCode = ErrCode(C.WasmEdge_ErrCode_ImmutableField)
	ErrImmutableArray             ErrCode = ErrCode(C.WasmEdge_ErrCode_ImmutableArray)
	ErrInvalidResultArity         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidResultArity)
	ErrMultiTables                ErrCode = ErrCode(C.WasmEdge_ErrCode_MultiTables)
	ErrMultiMemories              ErrCode = ErrCode(C.WasmEdge_ErrCode_MultiMemories)
	ErrInvalidLimit               ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidLimit)
	ErrInvalidMemPages            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidMemPages)
	ErrInvalidStartFunc           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidStartFunc)
	ErrInvalidLaneIdx             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidLaneIdx)
	ErrSharedMemoryNoMax          ErrCode = ErrCode(C.WasmEdge_ErrCode_SharedMemoryNoMax)
	ErrInvalidMemPages64          ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidMemPages64)
	ErrInvalidTableSize64         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTableSize64)
	ErrInvalidOffset              ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidOffset)
	ErrInvalidUninitLocal         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidUninitLocal)
	ErrInvalidNotDefaultableField ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidNotDefaultableField)
	ErrInvalidNotDefaultableArray ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidNotDefaultableArray)
	ErrInvalidPackedField         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidPackedField)
	ErrInvalidPackedArray         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidPackedArray)
	ErrInvalidUnpackedField       ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidUnpackedField)
	ErrInvalidUnpackedArray       ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidUnpackedArray)
	ErrInvalidBrRefType           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidBrRefType)
	ErrArrayTypesMismatch         ErrCode = ErrCode(C.WasmEdge_ErrCode_ArrayTypesMismatch)
	ErrArrayTypesNumtypeRequired  ErrCode = ErrCode(C.WasmEdge_ErrCode_ArrayTypesNumtypeRequired)
	ErrInvalidSubType             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidSubType)
	ErrMultipleSuperTypes         ErrCode = ErrCode(C.WasmEdge_ErrCode_MultipleSuperTypes)
	ErrInvalidTagResultType       ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTagResultType)

	// Instantiation phase errors.
	ErrModuleNameConflict     ErrCode = ErrCode(C.WasmEdge_ErrCode_ModuleNameConflict)
	ErrIncompatibleImportType ErrCode = ErrCode(C.WasmEdge_ErrCode_IncompatibleImportType)
	ErrUnknownImport          ErrCode = ErrCode(C.WasmEdge_ErrCode_UnknownImport)
	ErrDataSegDoesNotFit      ErrCode = ErrCode(C.WasmEdge_ErrCode_DataSegDoesNotFit)
	ErrElemSegDoesNotFit      ErrCode = ErrCode(C.WasmEdge_ErrCode_ElemSegDoesNotFit)

	// Execution phase errors.
	ErrWrongInstanceAddress     ErrCode = ErrCode(C.WasmEdge_ErrCode_WrongInstanceAddress)
	ErrWrongInstanceIndex       ErrCode = ErrCode(C.WasmEdge_ErrCode_WrongInstanceIndex)
	ErrInstrTypeMismatch        ErrCode = ErrCode(C.WasmEdge_ErrCode_InstrTypeMismatch)
	ErrFuncSigMismatch          ErrCode = ErrCode(C.WasmEdge_ErrCode_FuncSigMismatch)
	ErrDivideByZero             ErrCode = ErrCode(C.WasmEdge_ErrCode_DivideByZero)
	ErrIntegerOverflow          ErrCode = ErrCode(C.WasmEdge_ErrCode_IntegerOverflow)
	ErrInvalidConvToInt         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidConvToInt)
	ErrTableOutOfBounds         ErrCode = ErrCode(C.WasmEdge_ErrCode_TableOutOfBounds)
	ErrMemoryOutOfBounds        ErrCode = ErrCode(C.WasmEdge_ErrCode_MemoryOutOfBounds)
	ErrArrayOutOfBounds         ErrCode = ErrCode(C.WasmEdge_ErrCode_ArrayOutOfBounds)
	ErrUnreachable              ErrCode = ErrCode(C.WasmEdge_ErrCode_Unreachable)
	ErrUninitializedElement     ErrCode = ErrCode(C.WasmEdge_ErrCode_UninitializedElement)
	ErrUndefinedElement         ErrCode = ErrCode(C.WasmEdge_ErrCode_UndefinedElement)
	ErrIndirectCallTypeMismatch ErrCode = ErrCode(C.WasmEdge_ErrCode_IndirectCallTypeMismatch)
	ErrHostFuncError            ErrCode = ErrCode(C.WasmEdge_ErrCode_HostFuncError)
	ErrRefTypeMismatch          ErrCode = ErrCode(C.WasmEdge_ErrCode_RefTypeMismatch)
	ErrUnalignedAtomicAccess    ErrCode = ErrCode(C.WasmEdge_ErrCode_UnalignedAtomicAccess)
	ErrExpectSharedMemory       ErrCode = ErrCode(C.WasmEdge_ErrCode_ExpectSharedMemory)
	ErrCastNullToNonNull        ErrCode = ErrCode(C.WasmEdge_ErrCode_CastNullToNonNull)
	ErrAccessNullFunc           ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullFunc)
	ErrAccessNullStruct         ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullStruct)
	ErrAccessNullArray          ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullArray)
	ErrAccessNullI31            ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullI31)
	ErrAccessNullException      ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullException)
	ErrCastFailed               ErrCode = ErrCode(C.WasmEdge_ErrCode_CastFailed)
	ErrUncaughtException        ErrCode = ErrCode(C.WasmEdge_ErrCode_UncaughtException)
	ErrPendingException         ErrCode = ErrCode(C.WasmEdge_ErrCode_PendingException)
	ErrCallStackExhausted       ErrCode = ErrCode(C.WasmEdge_ErrCode_CallStackExhausted)
	ErrComponentTrap            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTrap)

	// Load phase errors of the component model.
	ErrMalformedSort                   ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedSort)
	ErrMalformedAliasTarget            ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedAliasTarget)
	ErrMalformedCoreInstance           ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedCoreInstance)
	ErrMalformedInstance               ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedInstance)
	ErrMalformedDefType                ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedDefType)
	ErrMalformedModuleType             ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedModuleType)
	ErrMalformedRecordType             ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedRecordType)
	ErrMalformedVariantType            ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedVariantType)
	ErrMalformedTupleType              ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedTupleType)
	ErrMalformedFlagsType              ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedFlagsType)
	ErrMalformedCanonical              ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedCanonical)
	ErrUnknownCanonicalOption          ErrCode = ErrCode(C.WasmEdge_ErrCode_UnknownCanonicalOption)
	ErrMalformedName                   ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedName)
	ErrComponentNotImplLoader          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotImplLoader)
	ErrComponentNestLevelExceeded      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNestLevelExceeded)
	ErrNonZeroReservedByte             ErrCode = ErrCode(C.WasmEdge_ErrCode_NonZeroReservedByte)
	ErrComponentImplementsDuplicate    ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImplementsDuplicate)
	ErrComponentVersionSuffixDuplicate ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVersionSuffixDuplicate)
	ErrComponentExternalIdDuplicate    ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExternalIdDuplicate)

	// Validation phase errors of the component model.
	ErrArgTypeMismatch                   ErrCode = ErrCode(C.WasmEdge_ErrCode_ArgTypeMismatch)
	ErrInvalidIndex                      ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidIndex)
	ErrInvalidTypeReference              ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTypeReference)
	ErrComponentNotImplValidator         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotImplValidator)
	ErrComponentInvalidName              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidName)
	ErrNotADefinedType                   ErrCode = ErrCode(C.WasmEdge_ErrCode_NotADefinedType)
	ErrDefTypeIndexOutOfBounds           ErrCode = ErrCode(C.WasmEdge_ErrCode_DefTypeIndexOutOfBounds)
	ErrNameCannotBeEmpty                 ErrCode = ErrCode(C.WasmEdge_ErrCode_NameCannotBeEmpty)
	ErrCannotHaveMoreThan32Flags         ErrCode = ErrCode(C.WasmEdge_ErrCode_CannotHaveMoreThan32Flags)
	ErrRecordFieldNameConflicts          ErrCode = ErrCode(C.WasmEdge_ErrCode_RecordFieldNameConflicts)
	ErrVariantCaseNameConflicts          ErrCode = ErrCode(C.WasmEdge_ErrCode_VariantCaseNameConflicts)
	ErrFlagNameConflicts                 ErrCode = ErrCode(C.WasmEdge_ErrCode_FlagNameConflicts)
	ErrEnumTagNameConflicts              ErrCode = ErrCode(C.WasmEdge_ErrCode_EnumTagNameConflicts)
	ErrVariantMustHaveCase               ErrCode = ErrCode(C.WasmEdge_ErrCode_VariantMustHaveCase)
	ErrExportAscriptionIncompatible      ErrCode = ErrCode(C.WasmEdge_ErrCode_ExportAscriptionIncompatible)
	ErrInstanceMissingExpectedExport     ErrCode = ErrCode(C.WasmEdge_ErrCode_InstanceMissingExpectedExport)
	ErrInvalidExportName                 ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidExportName)
	ErrInvalidExternName                 ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidExternName)
	ErrUnknownCoreTag                    ErrCode = ErrCode(C.WasmEdge_ErrCode_UnknownCoreTag)
	ErrComponentNameNotKebab             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameNotKebab)
	ErrComponentPackageNameNotLowercase  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentPackageNameNotLowercase)
	ErrComponentUnknownExport            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownExport)
	ErrComponentMemoryIndexTypeMismatch  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMemoryIndexTypeMismatch)
	ErrComponentTableLimitsMismatch      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTableLimitsMismatch)
	ErrComponentValueAlreadyConsumed     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentValueAlreadyConsumed)
	ErrComponentValueNotConsumed         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentValueNotConsumed)
	ErrNameUnexpectedCharacter           ErrCode = ErrCode(C.WasmEdge_ErrCode_NameUnexpectedCharacter)
	ErrNameUnexpectedEnd                 ErrCode = ErrCode(C.WasmEdge_ErrCode_NameUnexpectedEnd)
	ErrNameEmptyString                   ErrCode = ErrCode(C.WasmEdge_ErrCode_NameEmptyString)
	ErrNameEmptyIdentifierSegment        ErrCode = ErrCode(C.WasmEdge_ErrCode_NameEmptyIdentifierSegment)
	ErrNameExpectedSlashAfterPackage     ErrCode = ErrCode(C.WasmEdge_ErrCode_NameExpectedSlashAfterPackage)
	ErrNameTrailingCharacters            ErrCode = ErrCode(C.WasmEdge_ErrCode_NameTrailingCharacters)
	ErrNameExpectedOpenAngle             ErrCode = ErrCode(C.WasmEdge_ErrCode_NameExpectedOpenAngle)
	ErrNameExpectedCloseAngle            ErrCode = ErrCode(C.WasmEdge_ErrCode_NameExpectedCloseAngle)
	ErrNameExpectedOpenBrace             ErrCode = ErrCode(C.WasmEdge_ErrCode_NameExpectedOpenBrace)
	ErrNameExpectedVersionRangeOp        ErrCode = ErrCode(C.WasmEdge_ErrCode_NameExpectedVersionRangeOp)
	ErrNameNotValidSemver                ErrCode = ErrCode(C.WasmEdge_ErrCode_NameNotValidSemver)
	ErrNameExpectedIntegrity             ErrCode = ErrCode(C.WasmEdge_ErrCode_NameExpectedIntegrity)
	ErrNameFailedToFindCloseAngle        ErrCode = ErrCode(C.WasmEdge_ErrCode_NameFailedToFindCloseAngle)
	ErrNameUrlContainsOpenAngle          ErrCode = ErrCode(C.WasmEdge_ErrCode_NameUrlContainsOpenAngle)
	ErrNameIntegrityEmpty                ErrCode = ErrCode(C.WasmEdge_ErrCode_NameIntegrityEmpty)
	ErrNameExpectedDashAfterHash         ErrCode = ErrCode(C.WasmEdge_ErrCode_NameExpectedDashAfterHash)
	ErrNameInvalidBase64                 ErrCode = ErrCode(C.WasmEdge_ErrCode_NameInvalidBase64)
	ErrNameUnknownHashAlgorithm          ErrCode = ErrCode(C.WasmEdge_ErrCode_NameUnknownHashAlgorithm)
	ErrNameFailedToFindDot               ErrCode = ErrCode(C.WasmEdge_ErrCode_NameFailedToFindDot)
	ErrComponentDuplicateImportName      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDuplicateImportName)
	ErrComponentNameConflict             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameConflict)
	ErrComponentDeclImportNameConflict   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDeclImportNameConflict)
	ErrComponentDeclExportNameConflict   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDeclExportNameConflict)
	ErrComponentUnknownFunctionType      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownFunctionType)
	ErrComponentUnknownInstanceType      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownInstanceType)
	ErrComponentNotFunctionType          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotFunctionType)
	ErrComponentNotModuleType            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotModuleType)
	ErrComponentNotInstanceType          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotInstanceType)
	ErrComponentNotResourceType          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotResourceType)
	ErrComponentNotLocalResource         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotLocalResource)
	ErrComponentExpectedDefinedType      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedDefinedType)
	ErrComponentExpectedResource         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedResource)
	ErrComponentExpectedComponent        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedComponent)
	ErrComponentFunctionIndexOutOfBounds ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFunctionIndexOutOfBounds)
	ErrComponentMemoryIndexOutOfBounds   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMemoryIndexOutOfBounds)
	ErrComponentInstanceIndexOutOfBounds ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInstanceIndexOutOfBounds)
	ErrComponentModuleIndexOutOfBounds   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentModuleIndexOutOfBounds)
	ErrComponentUnknownModule            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownModule)
	ErrComponentUnknownComponent         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownComponent)
	ErrCanonEncodingConflict             ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonEncodingConflict)
	ErrCanonMemoryRequired               ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonMemoryRequired)
	ErrCanonMemoryDuplicated             ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonMemoryDuplicated)
	ErrCanonReallocRequired              ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonReallocRequired)
	ErrCanonReallocDuplicated            ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonReallocDuplicated)
	ErrCanonReallocSignature             ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonReallocSignature)
	ErrCanonPostReturnOnLower            ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonPostReturnOnLower)
	ErrCanonPostReturnDuplicated         ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonPostReturnDuplicated)
	ErrCanonPostReturnSignature          ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonPostReturnSignature)
	ErrCanonLoweredParamsMismatch        ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonLoweredParamsMismatch)
	ErrCanonLoweredResultsMismatch       ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonLoweredResultsMismatch)
	ErrComponentInvalidOuterAliasCount   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidOuterAliasCount)
	ErrComponentAliasResourceLeak        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAliasResourceLeak)
	ErrComponentMissingImport            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMissingImport)
	ErrComponentMissingExpectedImport    ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMissingExpectedImport)
	ErrComponentMissingModuleArg         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMissingModuleArg)
	ErrComponentDuplicateModuleArg       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDuplicateModuleArg)
	ErrComponentDuplicateArg             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDuplicateArg)
	ErrComponentMemoryLimitsMismatch     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMemoryLimitsMismatch)
	ErrComponentMemorySharedMismatch     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMemorySharedMismatch)
	ErrComponentPrimitiveMismatch        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentPrimitiveMismatch)
	ErrComponentEnumMismatch             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentEnumMismatch)
	ErrComponentResourceMismatch         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentResourceMismatch)
	ErrComponentExpectedFunc             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedFunc)
	ErrComponentExpectedFuncParen        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedFuncParen)
	ErrComponentExpectedGlobal           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedGlobal)
	ErrComponentExpectedResult           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedResult)
	ErrComponentExpectedNoOkType         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedNoOkType)
	ErrComponentExpectedNoErrType        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedNoErrType)
	ErrComponentIsNotFunc                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentIsNotFunc)
	ErrComponentResourceOutsideComponent ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentResourceOutsideComponent)
	ErrComponentResourceRepI32           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentResourceRepI32)
	ErrComponentDtorSignature            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDtorSignature)
	ErrAnnotatedMethodSelf               ErrCode = ErrCode(C.WasmEdge_ErrCode_AnnotatedMethodSelf)
	ErrAnnotatedMethodBorrow             ErrCode = ErrCode(C.WasmEdge_ErrCode_AnnotatedMethodBorrow)
	ErrAnnotatedMethodArgs               ErrCode = ErrCode(C.WasmEdge_ErrCode_AnnotatedMethodArgs)
	ErrAnnotatedCtorReturn               ErrCode = ErrCode(C.WasmEdge_ErrCode_AnnotatedCtorReturn)
	ErrAnnotatedCtorReturnOne            ErrCode = ErrCode(C.WasmEdge_ErrCode_AnnotatedCtorReturnOne)
	ErrAnnotatedFuncResourceName         ErrCode = ErrCode(C.WasmEdge_ErrCode_AnnotatedFuncResourceName)
	ErrAnnotatedStaticUnknown            ErrCode = ErrCode(C.WasmEdge_ErrCode_AnnotatedStaticUnknown)
	ErrComponentResourceNotNamed         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentResourceNotNamed)
	ErrComponentFuncNotValidExport       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFuncNotValidExport)
	ErrComponentFuncNotValidImport       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFuncNotValidImport)
	ErrComponentTypeNotValidExport       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeNotValidExport)
	ErrComponentTypeNotValidImport       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeNotValidImport)
	ErrComponentInstanceNotValidExport   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInstanceNotValidExport)
	ErrComponentInstanceNotValidImport   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInstanceNotValidImport)
	ErrComponentTypeSizeLimit            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeSizeLimit)
	ErrComponentTypeNestingDepth         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeNestingDepth)
	ErrComponentImplementsInterface      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImplementsInterface)
	ErrComponentImplementsName           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImplementsName)
	ErrComponentImplementsInstance       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImplementsInstance)
	ErrComponentImplementsPlain          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImplementsPlain)
	ErrComponentExpectedOwn              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedOwn)
	ErrComponentExpectedBorrow           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedBorrow)
	ErrRecordMustHaveField               ErrCode = ErrCode(C.WasmEdge_ErrCode_RecordMustHaveField)
	ErrEnumMustHaveVariant               ErrCode = ErrCode(C.WasmEdge_ErrCode_EnumMustHaveVariant)
	ErrFlagsMustHaveEntry                ErrCode = ErrCode(C.WasmEdge_ErrCode_FlagsMustHaveEntry)
	ErrTupleMustHaveType                 ErrCode = ErrCode(C.WasmEdge_ErrCode_TupleMustHaveType)
	ErrFuncResultContainsBorrow          ErrCode = ErrCode(C.WasmEdge_ErrCode_FuncResultContainsBorrow)
	ErrFuncParamNameConflict             ErrCode = ErrCode(C.WasmEdge_ErrCode_FuncParamNameConflict)
	ErrComponentStreamCharInvalid        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamCharInvalid)
	ErrCanonAsyncRequiresAsyncType       ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonAsyncRequiresAsyncType)
	ErrComponentTypeIndexOutOfBounds     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeIndexOutOfBounds)
	ErrComponentExportNotAModule         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExportNotAModule)
	ErrComponentImportNameConflict       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImportNameConflict)
	ErrComponentExportNameConflict       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExportNameConflict)
	ErrRecordFieldNameEmpty              ErrCode = ErrCode(C.WasmEdge_ErrCode_RecordFieldNameEmpty)
	ErrVariantCaseNameEmpty              ErrCode = ErrCode(C.WasmEdge_ErrCode_VariantCaseNameEmpty)
	ErrFlagNameEmpty                     ErrCode = ErrCode(C.WasmEdge_ErrCode_FlagNameEmpty)
	ErrEnumTagNameEmpty                  ErrCode = ErrCode(C.WasmEdge_ErrCode_EnumTagNameEmpty)
	ErrFuncParamNameEmpty                ErrCode = ErrCode(C.WasmEdge_ErrCode_FuncParamNameEmpty)
	ErrComponentFixedListTooLarge        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFixedListTooLarge)
	ErrComponentContextSlotOutOfBounds   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentContextSlotOutOfBounds)
	ErrComponentMapKeyType               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMapKeyType)
	ErrComponentMalformedValue           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedValue)
	ErrCanonCallbackOnLower              ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonCallbackOnLower)
	ErrCanonCallbackDuplicated           ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonCallbackDuplicated)
	ErrCanonAsyncDuplicated              ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonAsyncDuplicated)
	ErrCanonCallbackRequiresAsync        ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonCallbackRequiresAsync)
	ErrCanonPostReturnWithAsync          ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonPostReturnWithAsync)
	ErrCanonReallocOnBuiltin             ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonReallocOnBuiltin)
	ErrCanonAsyncOnBuiltin               ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonAsyncOnBuiltin)
	ErrComponentContextTypeInvalid       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentContextTypeInvalid)
	ErrComponentContextTypeMismatch      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentContextTypeMismatch)
	ErrComponentStreamFutureBorrow       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamFutureBorrow)
	ErrComponentVersionSuffixInvalid     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVersionSuffixInvalid)
	ErrCanonOptionOnBuiltin              ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonOptionOnBuiltin)
	ErrCanonCallbackSignature            ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonCallbackSignature)
	ErrComponentValueSizeTooLarge        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentValueSizeTooLarge)
	ErrComponentStreamTypeRequired       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamTypeRequired)
	ErrComponentFutureTypeRequired       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureTypeRequired)

	// Instantiation phase errors of the component model.
	ErrInvalidCoreSort             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidCoreSort)
	ErrInvalidCanonOption          ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidCanonOption)
	ErrCoreInvalidExport           ErrCode = ErrCode(C.WasmEdge_ErrCode_CoreInvalidExport)
	ErrResourceDropArgument        ErrCode = ErrCode(C.WasmEdge_ErrCode_ResourceDropArgument)
	ErrComponentNotImplInstantiate ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotImplInstantiate)
)

// Error returns the message that WasmEdge gives c, or "error code" and the
// number of a code that it does not name.
func (c ErrCode) Error() string {
	res := C.WasmEdge_ResultGen(C.WasmEdge_ErrCategory_WASM, C.uint32_t(c))
	if msg := C.GoString(C.WasmEdge_ResultGetMessage(res)); msg != "" {
		return msg
	}
	return fmt.Sprintf("error code %#x", uint32(c))
}

func (c ErrCode) String() string {
	return c.Error()
}

// Error represents a failure that the WasmEdge runtime returns, or that a Go
// host function returns when WebAssembly calls it.
type Error struct {
	raw   uint32
	cause error
}

// NewUserError creates an [*Error] in [ErrCategoryUserLevel] with a 24-bit
// user-defined error code and an optional cause. It ignores the bits of code
// above the low 24.
func NewUserError(code uint32, cause error) *Error {
	res := C.WasmEdge_ResultGen(C.WasmEdge_ErrCategory_UserLevelError, C.uint32_t(code&0xFFFFFF))
	return &Error{
		raw:   uint32(res.Code),
		cause: cause,
	}
}

func (e *Error) cResult() C.WasmEdge_Result {
	return C.WasmEdge_Result{Code: C.uint32_t(e.raw)}
}

// success reports whether e has the success code. The zero Error has this
// code. A host function that returns such an Error still fails.
func (e *Error) success() bool {
	return e.Category() == ErrCategoryWASM && e.Code() == ErrCodeSuccess
}

// Category returns the WasmEdge error category.
func (e *Error) Category() ErrCategory {
	if e == nil {
		return ErrCategoryWASM
	}
	return ErrCategory(C.WasmEdge_ResultGetCategory(e.cResult()))
}

// Code returns the 24-bit error code within Category(). The ErrCode constants
// name codes of [ErrCategoryWASM]. For an [ErrCategoryUserLevel] error, Code
// returns the code that the caller gave to [NewUserError]. This code can equal
// an unrelated constant. For this reason, check Category first, or match WASM
// errors with [errors.Is].
func (e *Error) Code() ErrCode {
	if e == nil {
		return ErrCodeSuccess
	}
	return ErrCode(C.WasmEdge_ResultGetCode(e.cResult()))
}

// Message returns the native WasmEdge error message as a string.
func (e *Error) Message() string {
	if e == nil {
		return ""
	}
	return C.GoString(C.WasmEdge_ResultGetMessage(e.cResult()))
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	msg := e.Message()
	if e.cause != nil {
		return fmt.Sprintf("wasmedge: %s: %v", msg, e.cause)
	}
	if e.Category() == ErrCategoryUserLevel {
		return fmt.Sprintf("wasmedge: %s (code=%#x)", msg, uint32(e.Code()))
	}
	return fmt.Sprintf("wasmedge: %s (code=%#x)", msg, uint32(e.Code()))
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// Is enables errors.Is(err, wasmedge.ErrFuncNotFound). This method also
// matches another *Error with the same Category and Code.
func (e *Error) Is(target error) bool {
	if e == nil {
		return target == nil
	}
	switch t := target.(type) {
	case ErrCode:
		return e.Category() == ErrCategoryWASM && e.Code() == t
	case *Error:
		if t == nil {
			return false
		}
		return e.Category() == t.Category() && e.Code() == t.Code()
	default:
		return false
	}
}

// hostErrBridgeFlag is the high bit of a 24-bit user error code. This bit
// identifies a bridged Go error.
const hostErrBridgeFlag = 1 << 23

// hostErrors belongs to one native executor. Calls that overlap reserve
// distinct codes until the binding decodes their results. The last caller
// also releases the errors that native code handled and did not return to
// Go.
type hostErrors struct {
	mu      sync.Mutex
	calls   int
	next    uint32
	pending map[uint32]stashedHostError
}

func (h *hostErrors) begin() {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
}

func (h *hostErrors) end() {
	h.mu.Lock()
	if h.calls--; h.calls == 0 {
		h.pending = nil
	}
	h.mu.Unlock()
}

// stashedHostError is the Go error of a host function and the result code
// that its caller reports. The binding resolves the code on the callback
// thread, where hostErrorToResult recovers panics of the error's own
// methods.
type stashedHostError struct {
	cause error
	raw   uint32
}

// reportedHostErrorCode returns the code of an [*Error] or [ErrCode] that err
// wraps. If err wraps no such error, or one with the success code, it returns
// the code of [ErrHostFuncError].
func reportedHostErrorCode(err error) uint32 {
	var we *Error
	if errors.As(err, &we) && we != nil && !we.success() {
		return we.raw
	}
	code := ErrHostFuncError
	if errors.As(err, &code) && code == 0 {
		code = ErrHostFuncError
	}
	return uint32(C.WasmEdge_ResultGen(C.WasmEdge_ErrCategory_WASM, C.uint32_t(code)).Code)
}

func stashHostError(err error, executor *C.WasmEdge_ExecutorContext) C.WasmEdge_Result {
	// Resolve the code before you take a lock, because this runs methods of
	// err.
	stashed := stashedHostError{cause: err, raw: reportedHostErrorCode(err)}
	state := lookupExecutor(executor)
	if state == nil {
		return C.WasmEdge_Result{Code: C.uint32_t(stashed.raw)}
	}
	h := &state.hostErrors
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) == hostErrBridgeFlag {
		// Every possible bridge code is still in use. Do not return a user
		// code here, because it can claim the error of another caller.
		return C.WasmEdge_Result{Code: C.WasmEdge_ErrCode_HostFuncError}
	}
	if h.pending == nil {
		h.pending = make(map[uint32]stashedHostError)
	}
	for {
		h.next = (h.next + 1) & (hostErrBridgeFlag - 1)
		code := hostErrBridgeFlag | h.next
		if _, live := h.pending[code]; !live {
			h.pending[code] = stashed
			return C.WasmEdge_ResultGen(C.WasmEdge_ErrCategory_UserLevelError, C.uint32_t(code))
		}
	}
}

// codeError returns the [*Error] that native WasmEdge reports for code.
func codeError(code ErrCode) error {
	return checkResult(C.WasmEdge_ResultGen(C.WasmEdge_ErrCategory_WASM, C.uint32_t(code)))
}

func checkResult(res C.WasmEdge_Result) error {
	return checkExecution(res, nil)
}

// checkGuestResult returns ErrTerminate for a result with the Terminated
// code. Thus the caller can distinguish two cases from an ordinary successful
// result: an exit without return values, and a start function that
// terminates.
func checkGuestResult(res C.WasmEdge_Result, executor *C.WasmEdge_ExecutorContext) error {
	if terminated(res) {
		return ErrTerminate
	}
	return checkExecution(res, executor)
}

func terminated(res C.WasmEdge_Result) bool {
	return res.Code == C.WasmEdge_ErrCode_Terminated
}

// checkExecution decodes bridged host errors before the call releases its
// executor.
func checkExecution(res C.WasmEdge_Result, executor *C.WasmEdge_ExecutorContext) error {
	if C.WasmEdge_ResultOK(res) {
		return nil
	}
	cat := ErrCategory(C.WasmEdge_ResultGetCategory(res))
	code24 := uint32(C.WasmEdge_ResultGetCode(res))
	if executor != nil && cat == ErrCategoryUserLevel && code24&hostErrBridgeFlag != 0 {
		if state := lookupExecutor(executor); state != nil {
			h := &state.hostErrors
			h.mu.Lock()
			stashed, ok := h.pending[code24]
			delete(h.pending, code24)
			h.mu.Unlock()
			if ok {
				return &Error{raw: stashed.raw, cause: stashed.cause}
			}
		}
	}
	return &Error{raw: uint32(res.Code)}
}

func hostErrorToResult(err error, executor *C.WasmEdge_ExecutorContext) (res C.WasmEdge_Result) {
	if err == nil {
		return C.WasmEdge_Result{Code: 0}
	}
	// Classification runs the error's own Is and As methods on the callback
	// thread. A caller checks the result elsewhere, such as on a goroutine of
	// the binding, where a panic ends the process.
	defer func() {
		if r := recover(); r != nil {
			res = stashHostError(&HostPanicError{Value: r, Stack: debug.Stack()}, executor)
		}
	}()
	if errors.Is(err, ErrTerminate) {
		return C.WasmEdge_Result{Code: 1}
	}
	if we, ok := err.(*Error); ok && we != nil && we.cause == nil && !we.success() &&
		(we.Category() != ErrCategoryUserLevel || uint32(we.Code())&hostErrBridgeFlag == 0) {
		return we.cResult()
	}
	return stashHostError(err, executor)
}
