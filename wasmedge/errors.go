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
	ErrCodeSuccess              ErrCode = ErrCode(C.WasmEdge_ErrCode_Success)
	ErrCodeTerminated           ErrCode = ErrCode(C.WasmEdge_ErrCode_Terminated)
	ErrRuntimeError             ErrCode = ErrCode(C.WasmEdge_ErrCode_RuntimeError)
	ErrWrongVMWorkflow          ErrCode = ErrCode(C.WasmEdge_ErrCode_WrongVMWorkflow)
	ErrFuncNotFound             ErrCode = ErrCode(C.WasmEdge_ErrCode_FuncNotFound)
	ErrNotValidated             ErrCode = ErrCode(C.WasmEdge_ErrCode_NotValidated)
	ErrNonNullRequired          ErrCode = ErrCode(C.WasmEdge_ErrCode_NonNullRequired)
	ErrSetValueToConst          ErrCode = ErrCode(C.WasmEdge_ErrCode_SetValueToConst)
	ErrSetValueTypeMismatch     ErrCode = ErrCode(C.WasmEdge_ErrCode_SetValueTypeMismatch)
	ErrUserDefinedError         ErrCode = ErrCode(C.WasmEdge_ErrCode_UserDefinedError)
	ErrCostLimitExceeded        ErrCode = ErrCode(C.WasmEdge_ErrCode_CostLimitExceeded)
	ErrInterrupted              ErrCode = ErrCode(C.WasmEdge_ErrCode_Interrupted)
	ErrAOTDisabled              ErrCode = ErrCode(C.WasmEdge_ErrCode_AOTDisabled)
	ErrInvalidAOTConfigure      ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidAOTConfigure)
	ErrAOTNotImpl               ErrCode = ErrCode(C.WasmEdge_ErrCode_AOTNotImpl)
	ErrLazyCompilationError     ErrCode = ErrCode(C.WasmEdge_ErrCode_LazyCompilationError)
	ErrCoredumpMalformed        ErrCode = ErrCode(C.WasmEdge_ErrCode_CoredumpMalformed)
	ErrCoredumpMismatch         ErrCode = ErrCode(C.WasmEdge_ErrCode_CoredumpMismatch)
	ErrCoredumpUnsupported      ErrCode = ErrCode(C.WasmEdge_ErrCode_CoredumpUnsupported)
	ErrCoredumpAllocationFailed ErrCode = ErrCode(C.WasmEdge_ErrCode_CoredumpAllocationFailed)

	// Load phase.
	ErrIllegalPath            ErrCode = ErrCode(C.WasmEdge_ErrCode_IllegalPath)
	ErrReadError              ErrCode = ErrCode(C.WasmEdge_ErrCode_ReadError)
	ErrUnexpectedEnd          ErrCode = ErrCode(C.WasmEdge_ErrCode_UnexpectedEnd)
	ErrMalformedMagic         ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedMagic)
	ErrMalformedVersion       ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedVersion)
	ErrMalformedSection       ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedSection)
	ErrSectionSizeMismatch    ErrCode = ErrCode(C.WasmEdge_ErrCode_SectionSizeMismatch)
	ErrJunkSection            ErrCode = ErrCode(C.WasmEdge_ErrCode_JunkSection)
	ErrIncompatibleFuncCode   ErrCode = ErrCode(C.WasmEdge_ErrCode_IncompatibleFuncCode)
	ErrIncompatibleDataCount  ErrCode = ErrCode(C.WasmEdge_ErrCode_IncompatibleDataCount)
	ErrDataCountRequired      ErrCode = ErrCode(C.WasmEdge_ErrCode_DataCountRequired)
	ErrIntegerTooLarge        ErrCode = ErrCode(C.WasmEdge_ErrCode_IntegerTooLarge)
	ErrIntegerTooLong         ErrCode = ErrCode(C.WasmEdge_ErrCode_IntegerTooLong)
	ErrLengthOutOfBounds      ErrCode = ErrCode(C.WasmEdge_ErrCode_LengthOutOfBounds)
	ErrMalformedUTF8          ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedUTF8)
	ErrZeroByteExpected       ErrCode = ErrCode(C.WasmEdge_ErrCode_ZeroByteExpected)
	ErrMalformedValType       ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedValType)
	ErrMalformedRefType       ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedRefType)
	ErrMalformedElemType      ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedElemType)
	ErrMalformedMutability    ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedMutability)
	ErrMalformedLimitFlags    ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedLimitFlags)
	ErrMalformedTable         ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedTable)
	ErrMalformedImportKind    ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedImportKind)
	ErrMalformedExportKind    ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedExportKind)
	ErrTooManyLocals          ErrCode = ErrCode(C.WasmEdge_ErrCode_TooManyLocals)
	ErrIllegalOpCode          ErrCode = ErrCode(C.WasmEdge_ErrCode_IllegalOpCode)
	ErrEndOpCodeExpected      ErrCode = ErrCode(C.WasmEdge_ErrCode_EndOpCodeExpected)
	ErrMalformedMemoryOpFlags ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedMemoryOpFlags)
	ErrMalformedCatchFlags    ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedCatchFlags)
	ErrMalformedCastFlags     ErrCode = ErrCode(C.WasmEdge_ErrCode_MalformedCastFlags)
	ErrIllegalGrammar         ErrCode = ErrCode(C.WasmEdge_ErrCode_IllegalGrammar)

	// Text format load phase.
	ErrWatIllegalCharacter    ErrCode = ErrCode(C.WasmEdge_ErrCode_WatIllegalCharacter)
	ErrWatIllegalControlChar  ErrCode = ErrCode(C.WasmEdge_ErrCode_WatIllegalControlChar)
	ErrWatIllegalEscape       ErrCode = ErrCode(C.WasmEdge_ErrCode_WatIllegalEscape)
	ErrWatMalformedCodepoint  ErrCode = ErrCode(C.WasmEdge_ErrCode_WatMalformedCodepoint)
	ErrWatUnexpectedToken     ErrCode = ErrCode(C.WasmEdge_ErrCode_WatUnexpectedToken)
	ErrWatUnknownOperator     ErrCode = ErrCode(C.WasmEdge_ErrCode_WatUnknownOperator)
	ErrWatUnexpectedEnd       ErrCode = ErrCode(C.WasmEdge_ErrCode_WatUnexpectedEnd)
	ErrWatUnclosedString      ErrCode = ErrCode(C.WasmEdge_ErrCode_WatUnclosedString)
	ErrWatUnclosedComment     ErrCode = ErrCode(C.WasmEdge_ErrCode_WatUnclosedComment)
	ErrWatUnclosedAnnotation  ErrCode = ErrCode(C.WasmEdge_ErrCode_WatUnclosedAnnotation)
	ErrWatEmptyAnnotationId   ErrCode = ErrCode(C.WasmEdge_ErrCode_WatEmptyAnnotationId)
	ErrWatEmptyIdentifier     ErrCode = ErrCode(C.WasmEdge_ErrCode_WatEmptyIdentifier)
	ErrWatMalformedNumber     ErrCode = ErrCode(C.WasmEdge_ErrCode_WatMalformedNumber)
	ErrWatConstantOutOfRange  ErrCode = ErrCode(C.WasmEdge_ErrCode_WatConstantOutOfRange)
	ErrWatI32ConstOutOfRange  ErrCode = ErrCode(C.WasmEdge_ErrCode_WatI32ConstOutOfRange)
	ErrWatI32Constant         ErrCode = ErrCode(C.WasmEdge_ErrCode_WatI32Constant)
	ErrWatI8ConstOutOfRange   ErrCode = ErrCode(C.WasmEdge_ErrCode_WatI8ConstOutOfRange)
	ErrWatAlignmentPow2       ErrCode = ErrCode(C.WasmEdge_ErrCode_WatAlignmentPow2)
	ErrWatWrongLaneIndexCount ErrCode = ErrCode(C.WasmEdge_ErrCode_WatWrongLaneIndexCount)
	ErrWatWrongLaneCount      ErrCode = ErrCode(C.WasmEdge_ErrCode_WatWrongLaneCount)
	ErrWatDuplicateId         ErrCode = ErrCode(C.WasmEdge_ErrCode_WatDuplicateId)
	ErrWatDuplicateFunc       ErrCode = ErrCode(C.WasmEdge_ErrCode_WatDuplicateFunc)
	ErrWatDuplicateTable      ErrCode = ErrCode(C.WasmEdge_ErrCode_WatDuplicateTable)
	ErrWatDuplicateMemory     ErrCode = ErrCode(C.WasmEdge_ErrCode_WatDuplicateMemory)
	ErrWatDuplicateGlobal     ErrCode = ErrCode(C.WasmEdge_ErrCode_WatDuplicateGlobal)
	ErrWatDuplicateElem       ErrCode = ErrCode(C.WasmEdge_ErrCode_WatDuplicateElem)
	ErrWatDuplicateData       ErrCode = ErrCode(C.WasmEdge_ErrCode_WatDuplicateData)
	ErrWatDuplicateLocal      ErrCode = ErrCode(C.WasmEdge_ErrCode_WatDuplicateLocal)
	ErrWatDuplicateField      ErrCode = ErrCode(C.WasmEdge_ErrCode_WatDuplicateField)
	ErrWatUnknownId           ErrCode = ErrCode(C.WasmEdge_ErrCode_WatUnknownId)
	ErrWatUnknownLabel        ErrCode = ErrCode(C.WasmEdge_ErrCode_WatUnknownLabel)
	ErrWatUnknownType         ErrCode = ErrCode(C.WasmEdge_ErrCode_WatUnknownType)
	ErrWatImportAfterFunc     ErrCode = ErrCode(C.WasmEdge_ErrCode_WatImportAfterFunc)
	ErrWatImportAfterTable    ErrCode = ErrCode(C.WasmEdge_ErrCode_WatImportAfterTable)
	ErrWatImportAfterMemory   ErrCode = ErrCode(C.WasmEdge_ErrCode_WatImportAfterMemory)
	ErrWatImportAfterGlobal   ErrCode = ErrCode(C.WasmEdge_ErrCode_WatImportAfterGlobal)
	ErrWatImportAfterTag      ErrCode = ErrCode(C.WasmEdge_ErrCode_WatImportAfterTag)
	ErrWatMultipleStart       ErrCode = ErrCode(C.WasmEdge_ErrCode_WatMultipleStart)
	ErrWatResultBeforeParam   ErrCode = ErrCode(C.WasmEdge_ErrCode_WatResultBeforeParam)
	ErrWatMismatchingLabel    ErrCode = ErrCode(C.WasmEdge_ErrCode_WatMismatchingLabel)
	ErrWatInlineFuncType      ErrCode = ErrCode(C.WasmEdge_ErrCode_WatInlineFuncType)

	// Component model load phase.
	ErrComponentNestLevelExceeded      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNestLevelExceeded)
	ErrComponentMalformedSort          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedSort)
	ErrComponentMalformedAliasTarget   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedAliasTarget)
	ErrComponentMalformedCoreInstance  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedCoreInstance)
	ErrComponentMalformedInstance      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedInstance)
	ErrComponentMalformedDefinedType   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedDefinedType)
	ErrComponentMalformedVariantType   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedVariantType)
	ErrComponentMalformedCanonical     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedCanonical)
	ErrComponentUnknownCanonOption     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownCanonOption)
	ErrComponentNonZeroReservedByte    ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNonZeroReservedByte)
	ErrComponentMalformedName          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedName)
	ErrComponentDuplicateImplements    ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDuplicateImplements)
	ErrComponentDuplicateVersionSuffix ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDuplicateVersionSuffix)
	ErrComponentDuplicateExternalId    ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDuplicateExternalId)
	ErrComponentNotImplLoader          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotImplLoader)

	// Validation phase.
	ErrCodeTypeMismatch           ErrCode = ErrCode(C.WasmEdge_ErrCode_TypeMismatch)
	ErrInvalidResultArity         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidResultArity)
	ErrInvalidSubType             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidSubType)
	ErrInvalidForwardTypeUse      ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidForwardTypeUse)
	ErrMultipleSuperTypes         ErrCode = ErrCode(C.WasmEdge_ErrCode_MultipleSuperTypes)
	ErrInvalidTagResultType       ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTagResultType)
	ErrInvalidTypeIdx             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTypeIdx)
	ErrInvalidFuncIdx             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidFuncIdx)
	ErrInvalidTableIdx            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTableIdx)
	ErrInvalidMemoryIdx           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidMemoryIdx)
	ErrInvalidGlobalIdx           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidGlobalIdx)
	ErrInvalidTagIdx              ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTagIdx)
	ErrInvalidElemIdx             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidElemIdx)
	ErrInvalidDataIdx             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidDataIdx)
	ErrInvalidLocalIdx            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidLocalIdx)
	ErrInvalidLabelIdx            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidLabelIdx)
	ErrInvalidFieldIdx            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidFieldIdx)
	ErrInvalidRefIdx              ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidRefIdx)
	ErrInvalidLimit               ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidLimit)
	ErrInvalidMemPages            ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidMemPages)
	ErrInvalidMemPages64          ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidMemPages64)
	ErrInvalidTableSize64         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidTableSize64)
	ErrSharedMemoryNoMax          ErrCode = ErrCode(C.WasmEdge_ErrCode_SharedMemoryNoMax)
	ErrMultiTables                ErrCode = ErrCode(C.WasmEdge_ErrCode_MultiTables)
	ErrMultiMemories              ErrCode = ErrCode(C.WasmEdge_ErrCode_MultiMemories)
	ErrTooManyTables              ErrCode = ErrCode(C.WasmEdge_ErrCode_TooManyTables)
	ErrTooManyMemories            ErrCode = ErrCode(C.WasmEdge_ErrCode_TooManyMemories)
	ErrConstExprRequired          ErrCode = ErrCode(C.WasmEdge_ErrCode_ConstExprRequired)
	ErrDuplicateExportName        ErrCode = ErrCode(C.WasmEdge_ErrCode_DuplicateExportName)
	ErrInvalidStartFunc           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidStartFunc)
	ErrInvalidAlignment           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidAlignment)
	ErrAlignmentTooLarge          ErrCode = ErrCode(C.WasmEdge_ErrCode_AlignmentTooLarge)
	ErrInvalidOffset              ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidOffset)
	ErrInvalidLaneIdx             ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidLaneIdx)
	ErrImmutableGlobal            ErrCode = ErrCode(C.WasmEdge_ErrCode_ImmutableGlobal)
	ErrInvalidUninitLocal         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidUninitLocal)
	ErrInvalidBrRefType           ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidBrRefType)
	ErrImmutableField             ErrCode = ErrCode(C.WasmEdge_ErrCode_ImmutableField)
	ErrImmutableArray             ErrCode = ErrCode(C.WasmEdge_ErrCode_ImmutableArray)
	ErrInvalidNotDefaultableField ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidNotDefaultableField)
	ErrInvalidNotDefaultableArray ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidNotDefaultableArray)
	ErrInvalidPackedField         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidPackedField)
	ErrInvalidPackedArray         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidPackedArray)
	ErrInvalidUnpackedField       ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidUnpackedField)
	ErrInvalidUnpackedArray       ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidUnpackedArray)
	ErrArrayTypesMismatch         ErrCode = ErrCode(C.WasmEdge_ErrCode_ArrayTypesMismatch)
	ErrArrayTypesNumtypeRequired  ErrCode = ErrCode(C.WasmEdge_ErrCode_ArrayTypesNumtypeRequired)

	// Component model validation phase.
	ErrComponentInvalidIndex                  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidIndex)
	ErrComponentIndexOutOfBounds              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentIndexOutOfBounds)
	ErrComponentTypeIndexOutOfBounds          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeIndexOutOfBounds)
	ErrComponentFunctionIndexOutOfBounds      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFunctionIndexOutOfBounds)
	ErrComponentMemoryIndexOutOfBounds        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMemoryIndexOutOfBounds)
	ErrComponentInstanceIndexOutOfBounds      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInstanceIndexOutOfBounds)
	ErrComponentModuleIndexOutOfBounds        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentModuleIndexOutOfBounds)
	ErrComponentInvalidTypeReference          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidTypeReference)
	ErrComponentUnknownCoreTag                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownCoreTag)
	ErrComponentUnknownExport                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownExport)
	ErrComponentUnknownFunctionType           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownFunctionType)
	ErrComponentUnknownInstanceType           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownInstanceType)
	ErrComponentUnknownModule                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownModule)
	ErrComponentUnknownComponent              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownComponent)
	ErrComponentNotDefinedType                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotDefinedType)
	ErrComponentNotFunctionType               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotFunctionType)
	ErrComponentNotModuleType                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotModuleType)
	ErrComponentNotInstanceType               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotInstanceType)
	ErrComponentNotResourceType               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotResourceType)
	ErrComponentNotLocalResource              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotLocalResource)
	ErrComponentExportNotModule               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExportNotModule)
	ErrComponentInvalidExternName             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidExternName)
	ErrComponentInvalidName                   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidName)
	ErrComponentNameUnexpectedCharacter       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameUnexpectedCharacter)
	ErrComponentNameUnexpectedEnd             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameUnexpectedEnd)
	ErrComponentNameEmptyString               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameEmptyString)
	ErrComponentNameEmptyIdentifierSegment    ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameEmptyIdentifierSegment)
	ErrComponentNameExpectedSlashAfterPackage ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameExpectedSlashAfterPackage)
	ErrComponentNameTrailingCharacters        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameTrailingCharacters)
	ErrComponentNameFailedToFindDot           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameFailedToFindDot)
	ErrComponentNameNotKebab                  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNameNotKebab)
	ErrComponentPackageNameNotLowercase       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentPackageNameNotLowercase)
	ErrComponentVersionSuffixNotCanonical     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVersionSuffixNotCanonical)
	ErrComponentVersionSuffixInstance         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVersionSuffixInstance)
	ErrComponentVersionSuffixEmpty            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVersionSuffixEmpty)
	ErrComponentVersionSuffixName             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVersionSuffixName)
	ErrComponentVersionSuffixNoVersion        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVersionSuffixNoVersion)
	ErrComponentImplementsInterface           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImplementsInterface)
	ErrComponentImplementsName                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImplementsName)
	ErrComponentImplementsInstance            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImplementsInstance)
	ErrComponentImplementsPlain               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImplementsPlain)
	ErrComponentDuplicateImportName           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDuplicateImportName)
	ErrComponentImportNameConflict            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentImportNameConflict)
	ErrComponentExportNameConflict            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExportNameConflict)
	ErrComponentDeclImportNameConflict        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDeclImportNameConflict)
	ErrComponentDeclExportNameConflict        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDeclExportNameConflict)
	ErrComponentRecordFieldNameEmpty          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentRecordFieldNameEmpty)
	ErrComponentVariantCaseNameEmpty          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVariantCaseNameEmpty)
	ErrComponentFlagNameEmpty                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFlagNameEmpty)
	ErrComponentEnumTagNameEmpty              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentEnumTagNameEmpty)
	ErrComponentFuncParamNameEmpty            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFuncParamNameEmpty)
	ErrComponentRecordFieldNameConflict       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentRecordFieldNameConflict)
	ErrComponentVariantCaseNameConflict       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVariantCaseNameConflict)
	ErrComponentFlagNameConflict              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFlagNameConflict)
	ErrComponentEnumTagNameConflict           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentEnumTagNameConflict)
	ErrComponentFuncParamNameConflict         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFuncParamNameConflict)
	ErrComponentRecordMustHaveField           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentRecordMustHaveField)
	ErrComponentVariantMustHaveCase           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentVariantMustHaveCase)
	ErrComponentEnumMustHaveVariant           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentEnumMustHaveVariant)
	ErrComponentFlagsMustHaveEntry            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFlagsMustHaveEntry)
	ErrComponentTupleMustHaveType             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTupleMustHaveType)
	ErrComponentCannotHaveMoreThan32Flags     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentCannotHaveMoreThan32Flags)
	ErrComponentFixedListTooLarge             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFixedListTooLarge)
	ErrComponentInvalidMapKeyType             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidMapKeyType)
	ErrComponentMapValueContainsHandle        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMapValueContainsHandle)
	ErrComponentStreamCharInvalid             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamCharInvalid)
	ErrComponentStreamFutureContainsBorrow    ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamFutureContainsBorrow)
	ErrComponentFuncResultContainsBorrow      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFuncResultContainsBorrow)
	ErrComponentValueSizeTooLarge             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentValueSizeTooLarge)
	ErrComponentTypeSizeLimit                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeSizeLimit)
	ErrComponentTypeNestingDepth              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeNestingDepth)
	ErrComponentTypeMismatch                  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeMismatch)
	ErrComponentExportAscriptionIncompatible  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExportAscriptionIncompatible)
	ErrComponentMissingExpectedExport         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMissingExpectedExport)
	ErrComponentMissingImport                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMissingImport)
	ErrComponentMissingExpectedImport         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMissingExpectedImport)
	ErrComponentMissingModuleArg              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMissingModuleArg)
	ErrComponentDuplicateModuleArg            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDuplicateModuleArg)
	ErrComponentDuplicateArg                  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDuplicateArg)
	ErrComponentMemoryIndexTypeMismatch       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMemoryIndexTypeMismatch)
	ErrComponentMemoryLimitsMismatch          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMemoryLimitsMismatch)
	ErrComponentMemorySharedMismatch          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMemorySharedMismatch)
	ErrComponentTableLimitsMismatch           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTableLimitsMismatch)
	ErrComponentPrimitiveMismatch             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentPrimitiveMismatch)
	ErrComponentEnumMismatch                  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentEnumMismatch)
	ErrComponentResourceMismatch              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentResourceMismatch)
	ErrComponentExpectedDefinedType           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedDefinedType)
	ErrComponentExpectedResource              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedResource)
	ErrComponentExpectedComponent             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedComponent)
	ErrComponentExpectedFunc                  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedFunc)
	ErrComponentExpectedFuncParen             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedFuncParen)
	ErrComponentExpectedGlobal                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedGlobal)
	ErrComponentExpectedResult                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedResult)
	ErrComponentExpectedNoOkType              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedNoOkType)
	ErrComponentExpectedNoErrType             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedNoErrType)
	ErrComponentExpectedOwn                   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedOwn)
	ErrComponentExpectedBorrow                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentExpectedBorrow)
	ErrComponentInvalidOuterAliasCount        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidOuterAliasCount)
	ErrComponentAliasResourceLeak             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAliasResourceLeak)
	ErrComponentFuncNotValidExport            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFuncNotValidExport)
	ErrComponentFuncNotValidImport            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFuncNotValidImport)
	ErrComponentTypeNotValidExport            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeNotValidExport)
	ErrComponentTypeNotValidImport            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTypeNotValidImport)
	ErrComponentInstanceNotValidExport        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInstanceNotValidExport)
	ErrComponentInstanceNotValidImport        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInstanceNotValidImport)
	ErrComponentMalformedValue                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentMalformedValue)
	ErrComponentValueContainsHandle           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentValueContainsHandle)
	ErrComponentValueAlreadyConsumed          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentValueAlreadyConsumed)
	ErrComponentValueNotConsumed              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentValueNotConsumed)
	ErrCanonEncodingConflict                  ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonEncodingConflict)
	ErrCanonMemoryRequired                    ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonMemoryRequired)
	ErrCanonMemoryDuplicated                  ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonMemoryDuplicated)
	ErrCanonReallocRequired                   ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonReallocRequired)
	ErrCanonReallocDuplicated                 ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonReallocDuplicated)
	ErrCanonReallocSignature                  ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonReallocSignature)
	ErrCanonPostReturnOnLower                 ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonPostReturnOnLower)
	ErrCanonPostReturnDuplicated              ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonPostReturnDuplicated)
	ErrCanonPostReturnSignature               ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonPostReturnSignature)
	ErrCanonPostReturnWithAsync               ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonPostReturnWithAsync)
	ErrCanonCallbackOnLower                   ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonCallbackOnLower)
	ErrCanonCallbackDuplicated                ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonCallbackDuplicated)
	ErrCanonCallbackRequiresAsync             ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonCallbackRequiresAsync)
	ErrCanonCallbackSignature                 ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonCallbackSignature)
	ErrCanonAsyncDuplicated                   ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonAsyncDuplicated)
	ErrCanonAsyncRequiresAsyncType            ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonAsyncRequiresAsyncType)
	ErrCanonLoweredParamsMismatch             ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonLoweredParamsMismatch)
	ErrCanonLoweredResultsMismatch            ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonLoweredResultsMismatch)
	ErrCanonOptionOnBuiltin                   ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonOptionOnBuiltin)
	ErrCanonReallocOnBuiltin                  ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonReallocOnBuiltin)
	ErrCanonAsyncOnBuiltin                    ErrCode = ErrCode(C.WasmEdge_ErrCode_CanonAsyncOnBuiltin)
	ErrComponentContextTypeInvalid            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentContextTypeInvalid)
	ErrComponentContextTypeMismatch           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentContextTypeMismatch)
	ErrComponentContextSlotOutOfBounds        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentContextSlotOutOfBounds)
	ErrComponentStreamTypeRequired            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamTypeRequired)
	ErrComponentFutureTypeRequired            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureTypeRequired)
	ErrComponentTaskReturnContainsBorrow      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTaskReturnContainsBorrow)
	ErrComponentThreadTableType               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentThreadTableType)
	ErrComponentResourceOutsideComponent      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentResourceOutsideComponent)
	ErrComponentDtorSignature                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentDtorSignature)
	ErrComponentResourceNotNamed              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentResourceNotNamed)
	ErrComponentAnnotatedNotFunc              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAnnotatedNotFunc)
	ErrComponentAnnotatedMethodSelf           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAnnotatedMethodSelf)
	ErrComponentAnnotatedMethodBorrow         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAnnotatedMethodBorrow)
	ErrComponentAnnotatedMethodArgs           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAnnotatedMethodArgs)
	ErrComponentAnnotatedCtorReturn           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAnnotatedCtorReturn)
	ErrComponentAnnotatedCtorReturnOne        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAnnotatedCtorReturnOne)
	ErrComponentAnnotatedFuncResourceName     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAnnotatedFuncResourceName)
	ErrComponentAnnotatedStaticUnknown        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAnnotatedStaticUnknown)
	ErrComponentNotImplValidator              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotImplValidator)

	// Instantiation phase.
	ErrModuleNameConflict     ErrCode = ErrCode(C.WasmEdge_ErrCode_ModuleNameConflict)
	ErrIncompatibleImportType ErrCode = ErrCode(C.WasmEdge_ErrCode_IncompatibleImportType)
	ErrUnknownImport          ErrCode = ErrCode(C.WasmEdge_ErrCode_UnknownImport)
	ErrDataSegDoesNotFit      ErrCode = ErrCode(C.WasmEdge_ErrCode_DataSegDoesNotFit)
	ErrElemSegDoesNotFit      ErrCode = ErrCode(C.WasmEdge_ErrCode_ElemSegDoesNotFit)

	// Component model instantiation phase.
	ErrComponentRegistrationConflict   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentRegistrationConflict)
	ErrComponentIncompatibleImportType ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentIncompatibleImportType)
	ErrComponentUnknownImport          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownImport)
	ErrComponentUnexpectedType         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnexpectedType)
	ErrComponentInvalidCanonOption     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidCanonOption)
	ErrComponentNotImplInstantiate     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentNotImplInstantiate)

	// Execution phase.
	ErrWrongInstanceAddress     ErrCode = ErrCode(C.WasmEdge_ErrCode_WrongInstanceAddress)
	ErrWrongInstanceIndex       ErrCode = ErrCode(C.WasmEdge_ErrCode_WrongInstanceIndex)
	ErrFuncSigMismatch          ErrCode = ErrCode(C.WasmEdge_ErrCode_FuncSigMismatch)
	ErrDivideByZero             ErrCode = ErrCode(C.WasmEdge_ErrCode_DivideByZero)
	ErrIntegerOverflow          ErrCode = ErrCode(C.WasmEdge_ErrCode_IntegerOverflow)
	ErrInvalidConvToInt         ErrCode = ErrCode(C.WasmEdge_ErrCode_InvalidConvToInt)
	ErrTableOutOfBounds         ErrCode = ErrCode(C.WasmEdge_ErrCode_TableOutOfBounds)
	ErrMemoryOutOfBounds        ErrCode = ErrCode(C.WasmEdge_ErrCode_MemoryOutOfBounds)
	ErrArrayOutOfBounds         ErrCode = ErrCode(C.WasmEdge_ErrCode_ArrayOutOfBounds)
	ErrUnreachable              ErrCode = ErrCode(C.WasmEdge_ErrCode_Unreachable)
	ErrCallStackExhausted       ErrCode = ErrCode(C.WasmEdge_ErrCode_CallStackExhausted)
	ErrUninitializedElement     ErrCode = ErrCode(C.WasmEdge_ErrCode_UninitializedElement)
	ErrUndefinedElement         ErrCode = ErrCode(C.WasmEdge_ErrCode_UndefinedElement)
	ErrIndirectCallTypeMismatch ErrCode = ErrCode(C.WasmEdge_ErrCode_IndirectCallTypeMismatch)
	ErrRefTypeMismatch          ErrCode = ErrCode(C.WasmEdge_ErrCode_RefTypeMismatch)
	ErrCastNullToNonNull        ErrCode = ErrCode(C.WasmEdge_ErrCode_CastNullToNonNull)
	ErrAccessNullFunc           ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullFunc)
	ErrAccessNullStruct         ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullStruct)
	ErrAccessNullArray          ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullArray)
	ErrAccessNullI31            ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullI31)
	ErrAccessNullException      ErrCode = ErrCode(C.WasmEdge_ErrCode_AccessNullException)
	ErrCastFailed               ErrCode = ErrCode(C.WasmEdge_ErrCode_CastFailed)
	ErrUnalignedAtomicAccess    ErrCode = ErrCode(C.WasmEdge_ErrCode_UnalignedAtomicAccess)
	ErrSharedMemoryExpected     ErrCode = ErrCode(C.WasmEdge_ErrCode_SharedMemoryExpected)
	ErrUncaughtException        ErrCode = ErrCode(C.WasmEdge_ErrCode_UncaughtException)
	ErrPendingException         ErrCode = ErrCode(C.WasmEdge_ErrCode_PendingException)
	ErrHostFuncError            ErrCode = ErrCode(C.WasmEdge_ErrCode_HostFuncError)
	ErrCodeAllocationFailed     ErrCode = ErrCode(C.WasmEdge_ErrCode_AllocationFailed)

	// Component model execution phase.
	ErrComponentTrap                          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTrap)
	ErrComponentCannotEnter                   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentCannotEnter)
	ErrComponentCannotLeave                   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentCannotLeave)
	ErrComponentInvalidChar                   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidChar)
	ErrComponentInvalidDiscriminant           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidDiscriminant)
	ErrComponentUnalignedPointer              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnalignedPointer)
	ErrComponentReallocOutOfBounds            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentReallocOutOfBounds)
	ErrComponentStringContentOutOfBounds      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStringContentOutOfBounds)
	ErrComponentStringPointerOutOfBounds      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStringPointerOutOfBounds)
	ErrComponentInvalidUTF8                   ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidUTF8)
	ErrComponentIncompleteUTF8                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentIncompleteUTF8)
	ErrComponentInvalidUTF16                  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidUTF16)
	ErrComponentUnknownHandle                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnknownHandle)
	ErrComponentWrongHandleType               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentWrongHandleType)
	ErrComponentResourceBorrowed              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentResourceBorrowed)
	ErrComponentBorrowsRemain                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentBorrowsRemain)
	ErrComponentCannotBlockSync               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentCannotBlockSync)
	ErrComponentAsyncDeadlock                 ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAsyncDeadlock)
	ErrComponentAsyncAborted                  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentAsyncAborted)
	ErrComponentUnsupportedCallbackCode       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentUnsupportedCallbackCode)
	ErrComponentBackpressureOverflow          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentBackpressureOverflow)
	ErrComponentInvalidTaskReturn             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentInvalidTaskReturn)
	ErrComponentTaskResolvedTwice             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTaskResolvedTwice)
	ErrComponentTaskNotCancelled              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentTaskNotCancelled)
	ErrComponentSubtaskNotResolved            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentSubtaskNotResolved)
	ErrComponentSubtaskCancelTerminal         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentSubtaskCancelTerminal)
	ErrComponentWaitableSetNotEmpty           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentWaitableSetNotEmpty)
	ErrComponentWaitableInSetSyncUse          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentWaitableInSetSyncUse)
	ErrComponentCopyBusy                      ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentCopyBusy)
	ErrComponentIntraCopy                     ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentIntraCopy)
	ErrComponentStreamCountTooLarge           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamCountTooLarge)
	ErrComponentStreamReadAfterDrop           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamReadAfterDrop)
	ErrComponentStreamWriteAfterDrop          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamWriteAfterDrop)
	ErrComponentFutureReadAfterSuccess        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureReadAfterSuccess)
	ErrComponentFutureWriteAfterSuccess       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureWriteAfterSuccess)
	ErrComponentFutureWriteAfterSuccessOrDrop ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureWriteAfterSuccessOrDrop)
	ErrComponentCancelReadNotPending          ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentCancelReadNotPending)
	ErrComponentCancelWriteNotPending         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentCancelWriteNotPending)
	ErrComponentStreamDropBusy                ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamDropBusy)
	ErrComponentFutureWriteEndNoValue         ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureWriteEndNoValue)
	ErrComponentStreamRemoveBusy              ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamRemoveBusy)
	ErrComponentStreamLiftInSet               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamLiftInSet)
	ErrComponentFutureLiftInSet               ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureLiftInSet)
	ErrComponentStreamLiftAfterDrop           ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamLiftAfterDrop)
	ErrComponentFutureLiftAfterSuccess        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureLiftAfterSuccess)
	ErrComponentStreamForwardBusy             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamForwardBusy)
	ErrComponentFutureForwardBusy             ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureForwardBusy)
	ErrComponentStreamForwardInSet            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamForwardInSet)
	ErrComponentFutureForwardInSet            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureForwardInSet)
	ErrComponentStreamForwardAfterWriterDrop  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamForwardAfterWriterDrop)
	ErrComponentStreamForwardAfterReaderDrop  ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentStreamForwardAfterReaderDrop)
	ErrComponentFutureForwardAfterDone        ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentFutureForwardAfterDone)
	ErrComponentThreadNotSuspended            ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentThreadNotSuspended)
	ErrComponentThreadStartTypeMismatch       ErrCode = ErrCode(C.WasmEdge_ErrCode_ComponentThreadStartTypeMismatch)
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
