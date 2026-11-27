package wasmedge

// #include "shims.h"
import "C"
import (
	"fmt"
	"sync"
)

// Standard identifies a WebAssembly specification baseline preset.
type Standard uint32

const (
	StandardWasm1 Standard = Standard(C.WasmEdge_Standard_WASM_1)
	StandardWasm2 Standard = Standard(C.WasmEdge_Standard_WASM_2)
	StandardWasm3 Standard = Standard(C.WasmEdge_Standard_WASM_3)
)

func (s Standard) String() string {
	switch s {
	case StandardWasm1:
		return "wasm-1.0"
	case StandardWasm2:
		return "wasm-2.0"
	case StandardWasm3:
		return "wasm-3.0"
	default:
		return fmt.Sprintf("Standard(%d)", uint32(s))
	}
}

// Proposal identifies a WebAssembly feature proposal in WasmEdge 0.19.0.
type Proposal uint32

const (
	ProposalImportExportMutGlobals       Proposal = Proposal(C.WasmEdge_Proposal_ImportExportMutGlobals)
	ProposalNonTrapFloatToIntConversions Proposal = Proposal(C.WasmEdge_Proposal_NonTrapFloatToIntConversions)
	ProposalSignExtensionOperators       Proposal = Proposal(C.WasmEdge_Proposal_SignExtensionOperators)
	ProposalMultiValue                   Proposal = Proposal(C.WasmEdge_Proposal_MultiValue)
	ProposalBulkMemoryOperations         Proposal = Proposal(C.WasmEdge_Proposal_BulkMemoryOperations)
	ProposalReferenceTypes               Proposal = Proposal(C.WasmEdge_Proposal_ReferenceTypes)
	ProposalSIMD                         Proposal = Proposal(C.WasmEdge_Proposal_SIMD)
	ProposalTailCall                     Proposal = Proposal(C.WasmEdge_Proposal_TailCall)
	ProposalExtendedConst                Proposal = Proposal(C.WasmEdge_Proposal_ExtendedConst)
	ProposalFunctionReferences           Proposal = Proposal(C.WasmEdge_Proposal_FunctionReferences)
	ProposalGC                           Proposal = Proposal(C.WasmEdge_Proposal_GC)
	ProposalMultiMemories                Proposal = Proposal(C.WasmEdge_Proposal_MultiMemories)
	ProposalRelaxSIMD                    Proposal = Proposal(C.WasmEdge_Proposal_RelaxSIMD)
	ProposalAnnotations                  Proposal = Proposal(C.WasmEdge_Proposal_Annotations)
	ProposalExceptionHandling            Proposal = Proposal(C.WasmEdge_Proposal_ExceptionHandling)
	ProposalMemory64                     Proposal = Proposal(C.WasmEdge_Proposal_Memory64)
	ProposalThreads                      Proposal = Proposal(C.WasmEdge_Proposal_Threads)
	ProposalComponent                    Proposal = Proposal(C.WasmEdge_Proposal_Component)
)

func (p Proposal) String() string {
	switch p {
	case ProposalImportExportMutGlobals:
		return "import-export-mut-globals"
	case ProposalNonTrapFloatToIntConversions:
		return "nontrapping-float-to-int-conversions"
	case ProposalSignExtensionOperators:
		return "sign-extension-ops"
	case ProposalMultiValue:
		return "multi-value"
	case ProposalBulkMemoryOperations:
		return "bulk-memory-operations"
	case ProposalReferenceTypes:
		return "reference-types"
	case ProposalSIMD:
		return "simd"
	case ProposalTailCall:
		return "tail-call"
	case ProposalExtendedConst:
		return "extended-const"
	case ProposalFunctionReferences:
		return "function-references"
	case ProposalGC:
		return "gc"
	case ProposalMultiMemories:
		return "multi-memories"
	case ProposalRelaxSIMD:
		return "relaxed-simd"
	case ProposalAnnotations:
		return "annotations"
	case ProposalExceptionHandling:
		return "exception-handling"
	case ProposalMemory64:
		return "memory64"
	case ProposalThreads:
		return "threads"
	case ProposalComponent:
		return "component-model"
	default:
		return fmt.Sprintf("Proposal(%d)", uint32(p))
	}
}

// HostRegistration identifies a built-in host module pre-registration.
type HostRegistration uint32

const (
	HostRegistrationWASI HostRegistration = HostRegistration(C.WasmEdge_HostRegistration_Wasi)
)

func (h HostRegistration) String() string {
	switch h {
	case HostRegistrationWASI:
		return "wasi"
	default:
		return fmt.Sprintf("HostRegistration(%d)", uint32(h))
	}
}

// RunMode selects the execution engine in WasmEdge 0.19.0. Only [RunModeAOT]
// loads a native AOT library, which [CompilerOutputNative] makes. In the other
// modes, the load of such a library fails with [ErrMalformedMagic].
//
// In [RunModeJIT], a VM compiles the modules that it instantiates. This is also
// true for the modules that [VM.RegisterFile], [VM.RegisterBytes], and
// [VM.RegisterAST] register. A deadline or a cancellation stops the compiled
// code only with [WithCompilerInterruptible]. A standalone [Executor] does not
// compile modules. See [Executor.Instantiate].
//
// In [RunModeLazyJIT], WasmEdge compiles a function when a call first needs
// it. WasmEdge then frees the instructions of the function, which the
// interpreter can still run for another call. For this reason, the calls of a
// VM's functions run one at a time. This is also true for the calls through an
// [Executor]. A host callback of such a call cannot run guest code through the
// Executor of its [CallFrame]. That Executor returns [ErrWrongVMWorkflow].
//
// Guest code can pass functions to the modules that share functions, tables,
// globals, or tags with it. Because of this, a VM in RunModeLazyJIT keeps its
// modules to itself:
//   - It needs its own store, which no other VM or [Executor] can use.
//   - It registers only its own modules, and host modules without tables or
//     reference globals.
//   - Other stores and VMs cannot register its modules.
//
// Other code calls the functions of such a VM only through [Executor.Invoke].
// A standalone host function gets them as arguments only through the VM's own
// Executor. The operations that share the modules or functions of such a VM
// return [ErrWrongVMWorkflow].
//
// While compiled code runs in [RunModeJIT], [RunModeLazyJIT], or [RunModeAOT],
// WasmEdge handles SIGSEGV, SIGBUS, and SIGFPE for the whole process. During
// that time, a nil dereference in Go code ends the process instead of a panic,
// and a deferred recover cannot prevent this. This is also true for a nil
// dereference in a host function. Go handles these signals again when no guest
// code runs. Go detects other runtime errors, such as an integer division by
// zero, without these signals, so they still panic.
//
// WasmEdge 0.19.0 can also restore the default action of these signals while
// another thread still runs compiled code. As a result, if several goroutines
// run compiled code, a trap can end the process.
type RunMode uint32

const (
	RunModeInterpreter RunMode = RunMode(C.WasmEdge_RunMode_Interpreter)
	RunModeJIT         RunMode = RunMode(C.WasmEdge_RunMode_JIT)
	RunModeAOT         RunMode = RunMode(C.WasmEdge_RunMode_AOT)
	RunModeLazyJIT     RunMode = RunMode(C.WasmEdge_RunMode_LazyJIT)
)

func (m RunMode) String() string {
	switch m {
	case RunModeInterpreter:
		return "interpreter"
	case RunModeJIT:
		return "jit"
	case RunModeAOT:
		return "aot"
	case RunModeLazyJIT:
		return "lazy-jit"
	default:
		return fmt.Sprintf("RunMode(%d)", uint32(m))
	}
}

// CompilerOptLevel specifies the optimization level of the WasmEdge AOT
// compiler.
type CompilerOptLevel uint32

const (
	CompilerOptO0 CompilerOptLevel = CompilerOptLevel(C.WasmEdge_CompilerOptimizationLevel_O0)
	CompilerOptO1 CompilerOptLevel = CompilerOptLevel(C.WasmEdge_CompilerOptimizationLevel_O1)
	CompilerOptO2 CompilerOptLevel = CompilerOptLevel(C.WasmEdge_CompilerOptimizationLevel_O2)
	CompilerOptO3 CompilerOptLevel = CompilerOptLevel(C.WasmEdge_CompilerOptimizationLevel_O3)
	CompilerOptOs CompilerOptLevel = CompilerOptLevel(C.WasmEdge_CompilerOptimizationLevel_Os)
	CompilerOptOz CompilerOptLevel = CompilerOptLevel(C.WasmEdge_CompilerOptimizationLevel_Oz)
)

func (l CompilerOptLevel) String() string {
	switch l {
	case CompilerOptO0:
		return "O0"
	case CompilerOptO1:
		return "O1"
	case CompilerOptO2:
		return "O2"
	case CompilerOptO3:
		return "O3"
	case CompilerOptOs:
		return "Os"
	case CompilerOptOz:
		return "Oz"
	default:
		return fmt.Sprintf("CompilerOptLevel(%d)", uint32(l))
	}
}

// CompilerOutputFormat specifies the output artifact format of the AOT
// compiler.
type CompilerOutputFormat uint32

const (
	// CompilerOutputNative writes a native library, an ELF, Mach-O, or PE
	// file, which WasmEdge 0.19.0 loads only in [RunModeAOT]. In the other
	// modes, the load fails with [ErrMalformedMagic].
	CompilerOutputNative CompilerOutputFormat = CompilerOutputFormat(C.WasmEdge_CompilerOutputFormat_Native)
	// CompilerOutputWasm writes a universal WebAssembly file, which keeps its
	// AOT code in a custom section. [RunModeAOT] runs that code. The other
	// modes run the module as they run any other module.
	CompilerOutputWasm CompilerOutputFormat = CompilerOutputFormat(C.WasmEdge_CompilerOutputFormat_Wasm)
)

func (f CompilerOutputFormat) String() string {
	switch f {
	case CompilerOutputNative:
		return "native"
	case CompilerOutputWasm:
		return "wasm"
	default:
		return fmt.Sprintf("CompilerOutputFormat(%d)", uint32(f))
	}
}

// Config wraps WasmEdge_ConfigureContext and controls WebAssembly proposals,
// host registrations, memory/stack limits, execution mode, AOT compiler
// settings, and runtime statistics flags.
//
// The getters, such as [Config.RunMode] and [Config.HasProposal], have no
// error result. On a closed Config, they return the zero value of their result
// type, which can look like a real setting. The setters return [ErrClosed] on
// a closed Config.
type Config struct {
	h cHandle[*C.WasmEdge_ConfigureContext]
	// mu orders the changes of the configuration against the constructors
	// that copy it. Such a constructor reads the settings that the binding
	// tracks, and has native code copy the configuration. A change locks mu
	// for exclusive use, and a constructor locks it for shared use. Without
	// mu, a change can occur between the read and the copy. Then the
	// settings that the binding tracks differ from the settings that native
	// code uses, such as the run mode.
	mu sync.RWMutex
}

// lockChange leases c for a change of the native configuration.
func (c *Config) lockChange() (*C.WasmEdge_ConfigureContext, error) {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	return ptr, nil
}

func (c *Config) unlockChange() {
	c.mu.Unlock()
	c.h.releaseRLock()
}

// ConfigOption configures a [*Config] during [NewConfig].
type ConfigOption func(*Config) error

func deleteConfig(ptr *C.WasmEdge_ConfigureContext) {
	C.WasmEdge_ConfigureDelete(ptr)
}

// NewConfig starts with WasmEdge's defaults and applies the provided options.
func NewConfig(opts ...ConfigOption) (*Config, error) {
	ptr := C.WasmEdge_ConfigureCreate()
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	cfg := &Config{}
	cfg.h.initOwned(cfg, ptr, deleteConfig, nil)
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(cfg); err != nil {
			_ = cfg.Close()
			return nil, err
		}
	}
	return cfg, nil
}

// Close releases the native WasmEdge_ConfigureContext.
func (c *Config) Close() error {
	if c == nil {
		return nil
	}
	return c.h.closeWith(deleteConfig)
}

// WithStandard sets the proposals of std. It replaces the proposals that the
// options before it enabled or disabled. Pass it before [WithProposals] and
// [WithoutProposals]. See [Config.SetStandard].
func WithStandard(std Standard) ConfigOption {
	return func(c *Config) error { return c.SetStandard(std) }
}

func WithProposals(props ...Proposal) ConfigOption {
	return func(c *Config) error {
		for _, p := range props {
			if err := c.AddProposal(p); err != nil {
				return err
			}
		}
		return nil
	}
}

func WithoutProposals(props ...Proposal) ConfigOption {
	return func(c *Config) error {
		for _, p := range props {
			if err := c.RemoveProposal(p); err != nil {
				return err
			}
		}
		return nil
	}
}

func WithWASI() ConfigOption {
	return func(c *Config) error { return c.AddHostRegistration(HostRegistrationWASI) }
}

func WithHostRegistration(reg HostRegistration) ConfigOption {
	return func(c *Config) error { return c.AddHostRegistration(reg) }
}

func WithRunMode(mode RunMode) ConfigOption {
	return func(c *Config) error { return c.SetRunMode(mode) }
}

func WithMaxMemoryPages(pages uint64) ConfigOption {
	return func(c *Config) error { return c.SetMaxMemoryPages(pages) }
}

func WithMaxTableSize(elements uint64) ConfigOption {
	return func(c *Config) error { return c.SetMaxTableSize(elements) }
}

func WithMaxStackSize(bytes uint64) ConfigOption {
	return func(c *Config) error { return c.SetMaxStackSize(bytes) }
}

func WithAllowAFUNIX(allow bool) ConfigOption {
	return func(c *Config) error { return c.SetAllowAFUNIX(allow) }
}

func WithCompilerOptLevel(level CompilerOptLevel) ConfigOption {
	return func(c *Config) error { return c.SetCompilerOptLevel(level) }
}

func WithCompilerOutputFormat(format CompilerOutputFormat) ConfigOption {
	return func(c *Config) error { return c.SetCompilerOutputFormat(format) }
}

func WithCompilerDumpIR(dump bool) ConfigOption {
	return func(c *Config) error { return c.SetCompilerDumpIR(dump) }
}

func WithCompilerGenericBinary(generic bool) ConfigOption {
	return func(c *Config) error { return c.SetCompilerGenericBinary(generic) }
}

// WithCompilerInterruptible enables or disables cancellation checks in AOT
// and JIT code. WasmEdge leaves these checks off by default for performance.
func WithCompilerInterruptible(interruptible bool) ConfigOption {
	return func(c *Config) error { return c.SetCompilerInterruptible(interruptible) }
}

// WithInstructionCounting counts the instructions that run in the statistics
// of an executor. A [Compiler] with this setting compiles code that updates
// the statistics of the executor that runs it. See [NewCompiler].
func WithInstructionCounting(enable bool) ConfigOption {
	return func(c *Config) error { return c.SetInstructionCounting(enable) }
}

// WithCostMeasuring measures the cost of the instructions that run in the
// statistics of an executor. For compiled code, see [NewCompiler].
func WithCostMeasuring(enable bool) ConfigOption {
	return func(c *Config) error { return c.SetCostMeasuring(enable) }
}

func WithTimeMeasuring(enable bool) ConfigOption {
	return func(c *Config) error { return c.SetTimeMeasuring(enable) }
}

// SetStandard replaces the enabled proposals with the proposals of std. It
// disables the other proposals. These include the proposals that
// [Config.AddProposal] enabled before. They also include the proposals of the
// default configuration, such as [ProposalGC] for [StandardWasm2]. An unknown
// standard returns [ErrInvalidArgument].
func (c *Config) SetStandard(std Standard) error {
	if !std.known() {
		return unknownValue(std)
	}
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureSetWASMStandard(ptr, C.enum_WasmEdge_Standard(std))
	return nil
}

// known reports whether WasmEdge knows the proposal p. The known methods
// below do the same for the other option types. Native WasmEdge ignores an
// unknown value and reports no error. For this reason, the binding checks the
// value first.
func (p Proposal) known() bool { return p <= ProposalComponent }

func (h HostRegistration) known() bool { return h == HostRegistrationWASI }

func (s Standard) known() bool {
	switch s {
	case StandardWasm1, StandardWasm2, StandardWasm3:
		return true
	}
	return false
}

func (m RunMode) known() bool {
	switch m {
	case RunModeInterpreter, RunModeJIT, RunModeAOT, RunModeLazyJIT:
		return true
	}
	return false
}

func (l CompilerOptLevel) known() bool {
	switch l {
	case CompilerOptO0, CompilerOptO1, CompilerOptO2, CompilerOptO3, CompilerOptOs, CompilerOptOz:
		return true
	}
	return false
}

func (f CompilerOutputFormat) known() bool {
	return f == CompilerOutputNative || f == CompilerOutputWasm
}

func unknownValue(v fmt.Stringer) error {
	return fmt.Errorf("%w: unknown %v", ErrInvalidArgument, v)
}

// AddProposal enables p. An unknown proposal returns [ErrInvalidArgument].
func (c *Config) AddProposal(p Proposal) error {
	if !p.known() {
		return unknownValue(p)
	}
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureAddProposal(ptr, C.enum_WasmEdge_Proposal(p))
	return nil
}

// RemoveProposal disables p. An unknown proposal returns [ErrInvalidArgument].
// WasmEdge also disables proposals that depend on p. For example, removing
// [ProposalFunctionReferences] disables [ProposalGC].
func (c *Config) RemoveProposal(p Proposal) error {
	if !p.known() {
		return unknownValue(p)
	}
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureRemoveProposal(ptr, C.enum_WasmEdge_Proposal(p))
	return nil
}

// HasProposal reports whether p is enabled. It is false for an unknown
// proposal.
func (c *Config) HasProposal(p Proposal) bool {
	if !p.known() {
		return false
	}
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return false
	}
	defer c.h.releaseRLock()
	return bool(C.WasmEdge_ConfigureHasProposal(ptr, C.enum_WasmEdge_Proposal(p)))
}

// AddHostRegistration enables reg. An unknown registration returns
// [ErrInvalidArgument].
func (c *Config) AddHostRegistration(reg HostRegistration) error {
	if !reg.known() {
		return unknownValue(reg)
	}
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureAddHostRegistration(ptr, C.enum_WasmEdge_HostRegistration(reg))
	return nil
}

// RemoveHostRegistration disables reg. An unknown registration returns
// [ErrInvalidArgument].
func (c *Config) RemoveHostRegistration(reg HostRegistration) error {
	if !reg.known() {
		return unknownValue(reg)
	}
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureRemoveHostRegistration(ptr, C.enum_WasmEdge_HostRegistration(reg))
	return nil
}

// HasHostRegistration reports whether reg is enabled. It is false for an
// unknown registration.
func (c *Config) HasHostRegistration(reg HostRegistration) bool {
	if !reg.known() {
		return false
	}
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return false
	}
	defer c.h.releaseRLock()
	return bool(C.WasmEdge_ConfigureHasHostRegistration(ptr, C.enum_WasmEdge_HostRegistration(reg)))
}

// SetMaxMemoryPages sets the page limit of the memories that guests define.
// For any limit, a 32-bit memory has at most 65536 pages (4 GiB), and a 64-bit
// memory has at most 131072 pages (8 GiB).
func (c *Config) SetMaxMemoryPages(pages uint64) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureSetMaxMemoryPage(ptr, C.uint64_t(pages))
	return nil
}

func (c *Config) MaxMemoryPages() uint64 {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return 0
	}
	defer c.h.releaseRLock()
	return uint64(C.WasmEdge_ConfigureGetMaxMemoryPage(ptr))
}

// SetMaxTableSize sets the element limit of the tables that guests define. The
// default is 10,000,000 elements. The limit also applies when [Table.Grow]
// grows such a table. If the minimum of a table is above the limit, WasmEdge
// 0.19.0 creates a table with the limit as its size. A table from [NewTable]
// or [NewTableWithInit] has its own limit. See [Table].
func (c *Config) SetMaxTableSize(elements uint64) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureSetMaxTableSize(ptr, C.uint64_t(elements))
	return nil
}

func (c *Config) MaxTableSize() uint64 {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return 0
	}
	defer c.h.releaseRLock()
	return uint64(C.WasmEdge_ConfigureGetMaxTableSize(ptr))
}

func (c *Config) SetMaxStackSize(bytes uint64) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureSetMaxStackSize(ptr, C.uint64_t(bytes))
	return nil
}

func (c *Config) MaxStackSize() uint64 {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return 0
	}
	defer c.h.releaseRLock()
	return uint64(C.WasmEdge_ConfigureGetMaxStackSize(ptr))
}

// SetRunMode selects the execution engine. An unknown mode returns
// [ErrInvalidArgument].
func (c *Config) SetRunMode(mode RunMode) error {
	if !mode.known() {
		return unknownValue(mode)
	}
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureSetRunMode(ptr, C.enum_WasmEdge_RunMode(mode))
	return nil
}

func (c *Config) RunMode() RunMode {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return RunModeInterpreter
	}
	defer c.h.releaseRLock()
	return RunMode(C.WasmEdge_ConfigureGetRunMode(ptr))
}

func (c *Config) SetAllowAFUNIX(allow bool) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureSetAllowAFUNIX(ptr, C.bool(allow))
	return nil
}

func (c *Config) IsAllowAFUNIX() bool {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return false
	}
	defer c.h.releaseRLock()
	return bool(C.WasmEdge_ConfigureIsAllowAFUNIX(ptr))
}

// SetCompilerOptLevel sets the optimization level of the compiler. An unknown
// level returns [ErrInvalidArgument].
func (c *Config) SetCompilerOptLevel(level CompilerOptLevel) error {
	if !level.known() {
		return unknownValue(level)
	}
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureCompilerSetOptimizationLevel(ptr, C.enum_WasmEdge_CompilerOptimizationLevel(level))
	return nil
}

func (c *Config) CompilerOptLevel() CompilerOptLevel {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return CompilerOptO0
	}
	defer c.h.releaseRLock()
	return CompilerOptLevel(C.WasmEdge_ConfigureCompilerGetOptimizationLevel(ptr))
}

// SetCompilerOutputFormat sets the format of compiled artifacts. An unknown
// format returns [ErrInvalidArgument].
func (c *Config) SetCompilerOutputFormat(format CompilerOutputFormat) error {
	if !format.known() {
		return unknownValue(format)
	}
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureCompilerSetOutputFormat(ptr, C.enum_WasmEdge_CompilerOutputFormat(format))
	return nil
}

func (c *Config) CompilerOutputFormat() CompilerOutputFormat {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return CompilerOutputNative
	}
	defer c.h.releaseRLock()
	return CompilerOutputFormat(C.WasmEdge_ConfigureCompilerGetOutputFormat(ptr))
}

func (c *Config) SetCompilerDumpIR(dump bool) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureCompilerSetDumpIR(ptr, C.bool(dump))
	return nil
}

func (c *Config) IsCompilerDumpIR() bool {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return false
	}
	defer c.h.releaseRLock()
	return bool(C.WasmEdge_ConfigureCompilerIsDumpIR(ptr))
}

func (c *Config) SetCompilerGenericBinary(generic bool) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureCompilerSetGenericBinary(ptr, C.bool(generic))
	return nil
}

func (c *Config) IsCompilerGenericBinary() bool {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return false
	}
	defer c.h.releaseRLock()
	return bool(C.WasmEdge_ConfigureCompilerIsGenericBinary(ptr))
}

func (c *Config) SetCompilerInterruptible(interruptible bool) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureCompilerSetInterruptible(ptr, C.bool(interruptible))
	return nil
}

func (c *Config) IsCompilerInterruptible() bool {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return false
	}
	defer c.h.releaseRLock()
	return bool(C.WasmEdge_ConfigureCompilerIsInterruptible(ptr))
}

func (c *Config) SetInstructionCounting(enable bool) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureStatisticsSetInstructionCounting(ptr, C.bool(enable))
	return nil
}

func (c *Config) IsInstructionCounting() bool {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return false
	}
	defer c.h.releaseRLock()
	return bool(C.WasmEdge_ConfigureStatisticsIsInstructionCounting(ptr))
}

func (c *Config) SetCostMeasuring(enable bool) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureStatisticsSetCostMeasuring(ptr, C.bool(enable))
	return nil
}

func (c *Config) IsCostMeasuring() bool {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return false
	}
	defer c.h.releaseRLock()
	return bool(C.WasmEdge_ConfigureStatisticsIsCostMeasuring(ptr))
}

func (c *Config) SetTimeMeasuring(enable bool) error {
	ptr, err := c.lockChange()
	if err != nil {
		return err
	}
	defer c.unlockChange()
	C.WasmEdge_ConfigureStatisticsSetTimeMeasuring(ptr, C.bool(enable))
	return nil
}

func (c *Config) IsTimeMeasuring() bool {
	ptr, err := c.h.acquireRLock()
	if err != nil {
		return false
	}
	defer c.h.releaseRLock()
	return bool(C.WasmEdge_ConfigureStatisticsIsTimeMeasuring(ptr))
}
