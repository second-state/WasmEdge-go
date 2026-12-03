package wasmedge

// #include "shims.h"
import "C"
import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
	"weak"
)

// Executor wraps WasmEdge_ExecutorContext for module instantiation, linking,
// and function invocation.
type Executor struct {
	h     cHandle[*C.WasmEdge_ExecutorContext]
	hooks *executorHooks
}

type executorHooks struct {
	pre  func()
	post func()
}

// executionGate is a readers-writer lock. A context can cancel a waiter.
//
// The gate admits its waiters in the order that they came. A writer that
// waits blocks the readers that come after it. Thus readers that follow each
// other without a break cannot starve the writer. When a writer leaves, the
// gate admits the readers that came before the next writer. As a result,
// writers that follow each other cannot starve readers either.
type executionGate struct {
	mu      sync.Mutex
	readers int
	writer  bool
	queue   []*gateWaiter // in the order that they came
	// released is nil, or a channel that releasedLocked closes when a writer
	// leaves. See rLockAhead.
	released chan struct{}
}

// releasedLocked wakes the readers that wait in rLockAhead.
func (g *executionGate) releasedLocked() {
	if g.released != nil {
		close(g.released)
		g.released = nil
	}
}

// gateWaiter waits in the queue of a gate until the gate closes ready.
type gateWaiter struct {
	writer bool
	ready  chan struct{}
}

// waitLocked queues a waiter, which the caller waits for after it unlocks g.
func (g *executionGate) waitLocked(writer bool) *gateWaiter {
	w := &gateWaiter{writer: writer, ready: make(chan struct{})}
	g.queue = append(g.queue, w)
	return w
}

// admitLocked admits the waiters at the head of the queue that fit: one
// writer, or the readers up to the next writer.
func (g *executionGate) admitLocked() {
	for len(g.queue) > 0 {
		w := g.queue[0]
		if g.writer || (w.writer && g.readers > 0) {
			return
		}
		if w.writer {
			g.writer = true
		} else {
			g.readers++
		}
		g.queue[0] = nil
		g.queue = g.queue[1:]
		close(w.ready)
	}
}

func (g *executionGate) RLock() {
	_ = g.lockContext(nil, false)
}

func (g *executionGate) TryRLock() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.writer || len(g.queue) != 0 {
		return false
	}
	g.readers++
	return true
}

// rLockAhead takes the gate as a reader ahead of the writers that wait for
// it, and waits only while a writer holds it.
func (g *executionGate) rLockAhead() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for g.writer {
		if g.released == nil {
			g.released = make(chan struct{})
		}
		released := g.released
		g.mu.Unlock()
		<-released
		g.mu.Lock()
	}
	g.readers++
}

// TryRLockAhead takes the gate as a reader unless a writer holds it. It also
// goes ahead of the writers that wait for the gate.
func (g *executionGate) TryRLockAhead() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.writer {
		return false
	}
	g.readers++
	return true
}

func (g *executionGate) RUnlock() {
	g.mu.Lock()
	if g.readers--; g.readers == 0 {
		g.admitLocked()
	}
	g.mu.Unlock()
}

func (g *executionGate) Lock() {
	_ = g.lockContext(nil, true)
}

// LockContext takes the gate as a writer. If ctx is done first, LockContext
// stops its wait and returns the error of ctx.
func (g *executionGate) LockContext(ctx context.Context) error {
	return g.lockContext(ctx, true)
}

func (g *executionGate) lockContext(ctx context.Context, writer bool) error {
	g.mu.Lock()
	if ctx != nil && ctx.Err() != nil {
		g.mu.Unlock()
		return ctx.Err()
	}
	if !g.writer && (!writer || g.readers == 0) && len(g.queue) == 0 {
		if writer {
			g.writer = true
		} else {
			g.readers++
		}
		g.mu.Unlock()
		return nil
	}
	w := g.waitLocked(writer)
	g.mu.Unlock()
	if ctx == nil {
		<-w.ready
		return nil
	}
	select {
	case <-w.ready:
		if ctx.Err() == nil {
			return nil
		}
	case <-ctx.Done():
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case <-w.ready:
		// The admission and the cancellation happened at the same time.
		// Return the lease that the gate gave.
		if writer {
			g.writer = false
		} else {
			g.readers--
		}
	default:
		g.queue = slices.DeleteFunc(g.queue, func(q *gateWaiter) bool { return q == w })
	}
	g.admitLocked()
	g.releasedLocked()
	return ctx.Err()
}

func (g *executionGate) TryLock() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.writer || g.readers > 0 || len(g.queue) != 0 {
		return false
	}
	g.writer = true
	return true
}

func (g *executionGate) Unlock() {
	g.mu.Lock()
	g.writer = false
	g.admitLocked()
	g.releasedLocked()
	g.mu.Unlock()
}

type executorState struct {
	execution  executionGate
	hostErrors hostErrors
	// vmState orders VM metadata reads against operations that replace the
	// active module. Calls do not take it, so reads proceed while an
	// asynchronous call holds the execution gate.
	vmState sync.RWMutex
	hookMu  sync.Mutex
	hooks   weak.Pointer[executorHooks]
	// quietHooks skips user hooks around the binding's own probe calls.
	quietHooks atomic.Int32
	// serial makes the executor run one call at a time. In LazyJIT mode,
	// native WasmEdge compiles a function of the VM when a call needs it.
	// Then it frees the instructions of the function, which another call can
	// interpret at that time.
	serial bool
	// stats reports whether the executor gives the code it runs statistics.
	stats bool
	// compilesStats reports whether the executor is that of a VM that
	// compiles its code to update statistics.
	compilesStats bool
	// cost is the cost limit of the statistics of the executor, if any.
	cost *costLimit
}

var executorStates sync.Map

// statsCompilingVMs counts the VMs whose executors have compilesStats.
var statsCompilingVMs atomic.Int32

func trackExecutor(ptr *C.WasmEdge_ExecutorContext, hooks *executorHooks, serial, stats, compilesStats bool, cost *costLimit) {
	if compilesStats {
		statsCompilingVMs.Add(1)
	}
	executorStates.Store(uintptr(unsafe.Pointer(ptr)), &executorState{hooks: weak.Make(hooks), serial: serial, stats: stats, compilesStats: compilesStats, cost: cost})
}

// configEnablesStatistics reports whether cfg enables statistics. Native
// WasmEdge gives an executor statistics only if its configuration enables
// them.
func configEnablesStatistics(cfg *C.WasmEdge_ConfigureContext) bool {
	return cfg != nil && (bool(C.WasmEdge_ConfigureStatisticsIsInstructionCounting(cfg)) ||
		bool(C.WasmEdge_ConfigureStatisticsIsCostMeasuring(cfg)) ||
		bool(C.WasmEdge_ConfigureStatisticsIsTimeMeasuring(cfg)))
}

func lookupExecutor(ptr *C.WasmEdge_ExecutorContext) *executorState {
	return lookupExecutorID(uintptr(unsafe.Pointer(ptr)))
}

func lookupExecutorID(id uintptr) *executorState {
	state, _ := executorStates.Load(id)
	if state == nil {
		return nil
	}
	return state.(*executorState)
}

// lockExecution takes the gate for a call.
func lockExecution(ptr *C.WasmEdge_ExecutorContext) func() {
	state := lookupExecutor(ptr)
	if state == nil {
		return func() {}
	}
	if state.serial {
		state.execution.Lock()
		return state.execution.Unlock
	}
	state.execution.RLock()
	return state.execution.RUnlock
}

func tryLockExecution(ptr *C.WasmEdge_ExecutorContext) (func(), bool) {
	state := lookupExecutor(ptr)
	if state == nil {
		return func() {}, true
	}
	if state.serial {
		if !state.execution.TryLock() {
			return nil, false
		}
		return state.execution.Unlock, true
	}
	if !state.execution.TryRLock() {
		return nil, false
	}
	return state.execution.RUnlock, true
}

// lockExecutionInCallback takes the gate of the executor of ptr for a call
// from a host callback. It does not wait for the gate. The reason is that a
// writer that holds the gate, or waits for it, can wait for what the caller
// of the callback holds. The writer can also do this through a callback of
// its own. The call takes the gate ahead of the writers that wait, unless a
// writer holds the gate. This is not true for an executor that runs one call
// at a time.
func lockExecutionInCallback(ptr *C.WasmEdge_ExecutorContext) (func(), bool) {
	state := lookupExecutor(ptr)
	if state == nil {
		return func() {}, true
	}
	if state.serial {
		if !state.execution.TryLock() {
			return nil, false
		}
		return state.execution.Unlock, true
	}
	if !state.execution.TryRLockAhead() {
		return nil, false
	}
	return state.execution.RUnlock, true
}

func lockExclusiveExecution(ptr *C.WasmEdge_ExecutorContext) func() {
	state := lookupExecutor(ptr)
	state.execution.Lock()
	state.vmState.Lock()
	return func() {
		state.vmState.Unlock()
		state.unlockExecution()
	}
}

func tryLockExclusiveExecution(ptr *C.WasmEdge_ExecutorContext) (func(), bool) {
	state := lookupExecutor(ptr)
	if !state.execution.TryLock() {
		return nil, false
	}
	if !state.vmState.TryLock() {
		state.unlockExecution()
		return nil, false
	}
	return func() {
		state.vmState.Unlock()
		state.unlockExecution()
	}, true
}

func lockVMState(ptr *C.WasmEdge_ExecutorContext) func() {
	state := lookupExecutor(ptr)
	if state == nil {
		return func() {}
	}
	state.vmState.RLock()
	return state.vmState.RUnlock
}

func tryLockVMState(ptr *C.WasmEdge_ExecutorContext) (func(), bool) {
	state := lookupExecutor(ptr)
	if state == nil {
		return func() {}, true
	}
	if !state.vmState.TryRLock() {
		return nil, false
	}
	return state.vmState.RUnlock, true
}

func (s *executorState) lockAsyncExecution(ctx context.Context) error {
	if ctx == nil || ctx.Done() == nil {
		s.execution.Lock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The wait blocks new readers until ctx is done.
	if err := s.execution.LockContext(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		s.unlockExecution()
		return err
	}
	return nil
}

func (s *executorState) unlockExecution() {
	s.execution.Unlock()
}

func releaseExecutor(ptr *C.WasmEdge_ExecutorContext) {
	if state, ok := executorStates.LoadAndDelete(uintptr(unsafe.Pointer(ptr))); ok && state.(*executorState).compilesStats {
		statsCompilingVMs.Add(-1)
	}
}

// runsStatisticsCode reports whether this thread runs a callback of code that
// a VM compiled to update statistics. An executor without statistics cannot
// run such code.
func runsStatisticsCode() bool {
	var executors [16]*C.WasmEdge_ExecutorContext
	n := int(C.wasmedgego_CallbackExecutors(&executors[0], C.uint32_t(len(executors))))
	for _, ptr := range executors[:min(n, len(executors))] {
		if state := lookupExecutor(ptr); state != nil && state.compilesStats {
			return true
		}
	}
	return n > len(executors) // A deeper stack can hold one.
}

type executorConfig struct {
	cfg  *Config
	stat *Statistics
}

// ExecutorOption configures an [*Executor] during [NewExecutor].
type ExecutorOption func(*executorConfig)

// WithExecutorConfig supplies a [*Config] to [NewExecutor].
func WithExecutorConfig(cfg *Config) ExecutorOption {
	return func(ec *executorConfig) { ec.cfg = cfg }
}

// WithStatistics attaches a [*Statistics] context to [NewExecutor]. While
// stat is attached, its Close method returns [ErrResourceInUse]. If stat is a
// view of the statistics of a VM, such as [VM.Statistics] returns, its Close
// method does nothing. Instead, [VM.Close] returns ErrResourceInUse.
//
// WasmEdge resets the cost limit of the statistics that it attaches. Compiled
// code reads this limit when a call starts. For this reason, NewExecutor
// waits until no call that can run guest code with the same statistics runs.
// If such a call starts meanwhile, it waits for NewExecutor.
//
// In a host callback, NewExecutor returns [ErrWrongVMWorkflow] while such a
// call runs. A callback must not wait for another goroutine that starts such
// a call while NewExecutor attaches the statistics.
func WithStatistics(stat *Statistics) ExecutorOption {
	return func(ec *executorConfig) { ec.stat = stat }
}

func deleteExecutor(ptr *C.WasmEdge_ExecutorContext) {
	releaseExecutor(ptr)
	C.WasmEdge_ExecutorDelete(ptr)
}

// NewExecutor creates an owned [*Executor] with an optional [*Config] and
// [*Statistics].
func NewExecutor(opts ...ExecutorOption) (*Executor, error) {
	var ec executorConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&ec)
		}
	}
	var cfgPtr *C.WasmEdge_ConfigureContext
	if ec.cfg != nil {
		var err error
		cfgPtr, err = ec.cfg.h.acquireRLock()
		if err != nil {
			return nil, err
		}
		defer ec.cfg.h.releaseRLock()
	}
	var statPtr *C.WasmEdge_StatisticsContext
	var releaseStat func()
	if ec.stat != nil {
		var err error
		statPtr, err = ec.stat.h.acquireRLock()
		if err != nil {
			return nil, err
		}
		defer ec.stat.h.releaseRLock()
		releaseStat, err = ec.stat.h.retain(ec.stat)
		if err != nil {
			return nil, err
		}
	}

	var ptr *C.WasmEdge_ExecutorContext
	var stats bool
	create := func() {
		// Native code copies the configuration, and the binding tracks its
		// statistics settings. A change must not occur between the two.
		if ec.cfg != nil {
			ec.cfg.mu.RLock()
			defer ec.cfg.mu.RUnlock()
		}
		ptr = C.WasmEdge_ExecutorCreate(cfgPtr, statPtr)
		stats = statPtr != nil && configEnablesStatistics(cfgPtr)
	}
	if ec.stat != nil {
		if err := ec.stat.attach(statPtr, create); err != nil {
			releaseStat()
			return nil, err
		}
	} else {
		create()
	}
	if ptr == nil {
		if releaseStat != nil {
			releaseStat()
		}
		return nil, ErrAllocationFailed
	}
	ex := &Executor{hooks: &executorHooks{}}
	var cost *costLimit
	if stats {
		cost = ec.stat.cost
	}
	trackExecutor(ptr, ex.hooks, false, stats, false, cost)
	ex.h.initOwned(ex, ptr, func(ptr *C.WasmEdge_ExecutorContext) {
		deleteExecutor(ptr)
		if releaseStat != nil {
			releaseStat()
		}
	}, func() {
		if releaseStat != nil {
			releaseStat()
		}
		ex.hooks = nil
	})
	return ex, nil
}

// guestCalls counts the native calls that can run guest code. WasmEdge
// installs its own handlers of SIGSEGV, SIGBUS, and SIGFPE while compiled
// guest code runs. After that, it resets them to the default action, so Go
// cannot convert faults to panics. Once no guest call runs, the binding
// restores the handlers of Go, or the handlers that the program installed in
// their place.
var (
	guestCallsMu sync.Mutex
	guestCalls   int
	// guestCallsOpen wakes the guest calls that wait for fault routing to
	// start.
	guestCallsOpen = sync.NewCond(&guestCallsMu)
)

func init() { C.wasmedgego_SaveFaultHandlers() }

// waitWhile runs while its caller holds cond.L. The cancellation callback
// also takes cond.L, so the loop cannot miss a wakeup between the check and
// Wait.
func waitWhile(ctx context.Context, cond *sync.Cond, busy func() bool) error {
	if ctx != nil && ctx.Done() != nil && busy() {
		stop := context.AfterFunc(ctx, func() {
			cond.L.Lock()
			cond.Broadcast()
			cond.L.Unlock()
		})
		defer stop()
	}
	for busy() {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		cond.Wait()
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

// beginGuestCall starts a guest call. It holds the shared metering
// configuration, and it counts the call for the native fault handlers. It
// also keeps the host errors of the call until the caller consumes the
// result.
func beginGuestCall(ctx context.Context, ptr *C.WasmEdge_ExecutorContext) (func(), error) {
	state := lookupExecutor(ptr)
	endCost := func() {}
	if state != nil && state.cost != nil {
		var err error
		endCost, err = state.cost.beginCall(ctx)
		if err != nil {
			return nil, err
		}
	}
	guestCallsMu.Lock()
	if err := waitWhile(ctx, guestCallsOpen, func() bool {
		return faultRoutingStarts && !bool(C.wasmedgego_ParksFaultRouter())
	}); err != nil {
		guestCallsMu.Unlock()
		endCost()
		return nil, err
	}
	if guestCalls == 0 {
		// SIG_DFL can belong to the program only when no guest call runs
		// and nothing compiles. At other times, SIG_DFL can come from a
		// compiled call that just ended. While a compilation runs, other
		// handlers can still be the program's, such as a handler that the
		// program installed meanwhile.
		C.wasmedgego_AdoptFaultHandlers(C.bool(compilations != 0))
	}
	guestCalls++
	guestCallsMu.Unlock()
	if state != nil {
		state.hostErrors.begin()
	}
	end := func() {
		endGuestCall()
		endCost()
		if state != nil {
			state.hostErrors.end()
		}
	}
	if ctx != nil && ctx.Err() != nil {
		end()
		return nil, ctx.Err()
	}
	return end, nil
}

// callGuest holds the guest lease while it decodes the error that call
// returns. This is also true for the termination of a start function.
// Release the lease before further work on the Go side.
func callGuest(ptr *C.WasmEdge_ExecutorContext, call func() C.WasmEdge_Result) error {
	end, err := beginGuestCall(nil, ptr)
	if err != nil {
		return err
	}
	defer end()
	return checkGuestResult(call(), ptr)
}

func endGuestCall() {
	guestCallsMu.Lock()
	defer guestCallsMu.Unlock()
	if guestCalls--; guestCalls != 0 {
		return
	}
	C.wasmedgego_RestoreFaultHandlers()
	// A compilation that runs restores the handlers itself when it ends.
	if faultRestorePending && compilations == 0 {
		C.wasmedgego_RestoreNativeFaultHandlers()
		faultRestorePending = false
	}
}

// inAnyCallback reports whether this thread runs a host callback or hook. Its
// caller can hold leases that end only after the callback returns.
func inAnyCallback() bool {
	return bool(C.wasmedgego_InAnyExecutorCallback())
}

// awayFromCallFrame returns ErrWrongVMWorkflow if code uses the Executor of a
// CallFrame outside its callback, for example in a goroutine that the
// callback started. The callback cannot return while such a use leases the
// CallFrame. The use can wait for what the caller of the callback holds, such
// as the ASTModule or the instantiation slot of the store.
func (e *Executor) awayFromCallFrame(ptr *C.WasmEdge_ExecutorContext) error {
	if e.fromCallFrame() && !bool(C.wasmedgego_InExecutorCallback(ptr)) {
		return fmt.Errorf("%w: the Executor of a CallFrame outside its callback", ErrWrongVMWorkflow)
	}
	return nil
}

func (e *Executor) fromCallFrame() bool {
	_, ok := e.h.owner.(*CallFrame)
	return ok
}

// enter takes the executor gate for an operation that runs guest code. The
// Executor of a CallFrame reenters the caller, which holds the gate already.
// It can do this only on the thread of the callback, and not for a VM in
// RunModeLazyJIT. The reason is that the nested call can compile a function
// that the caller still interprets. The compilation frees the instructions
// of that function.
func (e *Executor) enter(ptr *C.WasmEdge_ExecutorContext) (func(), error) {
	inCallback := bool(C.wasmedgego_InExecutorCallback(ptr))
	if e.fromCallFrame() {
		if !inCallback {
			return nil, ErrWrongVMWorkflow
		}
		if state := lookupExecutor(ptr); state != nil && state.serial {
			return nil, fmt.Errorf("%w: a callback of a VM in RunModeLazyJIT cannot run guest code through its CallFrame's Executor", ErrWrongVMWorkflow)
		}
		return func() {}, nil
	}
	if inCallback {
		return nil, ErrWrongVMWorkflow
	}
	if inAnyCallback() {
		unlock, ok := lockExecutionInCallback(ptr)
		if !ok {
			return nil, ErrWrongVMWorkflow
		}
		return unlock, nil
	}
	return lockExecution(ptr), nil
}

// Close releases the native WasmEdge_ExecutorContext if the Executor owns it.
// It returns [ErrWrongVMWorkflow] if a callback that blocks this Close calls
// it.
func (e *Executor) Close() error {
	if e == nil {
		return nil
	}
	return e.h.closeWithGuard(deleteExecutor, func(ptr *C.WasmEdge_ExecutorContext) bool {
		return bool(C.wasmedgego_InExecutorCallback(ptr))
	})
}

// Instantiate instantiates a validated [*ASTModule] as an anonymous [*Module].
// If the start function terminates execution, it returns [ErrTerminate] and
// no module.
//
// In the store of a VM that keeps its modules to itself, it returns
// [ErrWrongVMWorkflow]. See [RunMode]. In [RunModeJIT], WasmEdge 0.18.1 runs
// the module in the interpreter, unless it has AOT code from a [Loader] in
// [RunModeAOT].
func (e *Executor) Instantiate(store *Store, ast *ASTModule) (*Module, error) {
	if store == nil || ast == nil {
		return nil, fmt.Errorf("%w: store and ast must not be nil", ErrInvalidArgument)
	}
	if !store.made() {
		return nil, ErrClosed
	}
	if store.registration.isolated {
		return nil, errIsolated("Instantiate in the store of such a VM")
	}
	ePtr, err := e.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer e.h.releaseRLock()
	if err := e.awayFromCallFrame(ePtr); err != nil {
		return nil, err
	}
	sPtr, err := store.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer store.h.releaseRLock()
	aPtr, releaseAST, err := ast.read()
	if err != nil {
		return nil, err
	}
	defer releaseAST()

	// gated waits for another instantiation in the store without the executor
	// gate.
	var m *Module
	err = store.registration.gated(func() error {
		leave, err := e.enter(ePtr)
		if err != nil {
			return err
		}
		defer leave()
		finish, err := store.registration.beginInstantiation(sPtr)
		if err != nil {
			return err
		}
		defer finish()

		links := holdProviders(store, sPtr, ast, aPtr)
		var mPtr *C.WasmEdge_ModuleInstanceContext
		err = callGuest(ePtr, func() C.WasmEdge_Result {
			return C.wasmedgego_ExecutorInstantiate(ePtr, &mPtr, sPtr, aPtr)
		})
		if err != nil {
			links.release(nil)
			return err
		}
		m = newOwnedModule(mPtr)
		links.release(m.node)
		return nil
	})
	return m, err
}

// Register instantiates a validated [*ASTModule] and registers it in store
// under modName. It returns the owned [*Module]. The store keeps the module
// alive while it stays registered. If the start function terminates
// execution, it returns [ErrTerminate] and registers nothing.
//
// In the store of a VM that keeps its modules to itself, it returns
// [ErrWrongVMWorkflow]. See [RunMode]. In [RunModeJIT], WasmEdge 0.18.1 runs
// the module in the interpreter, unless it has AOT code from a [Loader] in
// [RunModeAOT].
func (e *Executor) Register(store *Store, ast *ASTModule, modName string) (*Module, error) {
	if store == nil || ast == nil {
		return nil, fmt.Errorf("%w: store and ast must not be nil", ErrInvalidArgument)
	}
	if !store.made() {
		return nil, ErrClosed
	}
	if store.registration.isolated {
		return nil, errIsolated("Register in the store of such a VM")
	}
	cname, cnameLen, err := goStringPtrAndLen(modName)
	if err != nil {
		return nil, err
	}
	ePtr, err := e.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer e.h.releaseRLock()
	if err := e.awayFromCallFrame(ePtr); err != nil {
		return nil, err
	}
	sPtr, err := store.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer store.h.releaseRLock()
	aPtr, releaseAST, err := ast.read()
	if err != nil {
		return nil, err
	}
	defer releaseAST()

	// gated waits without the executor gate while a VM clears the
	// registrations, or while another instantiation runs in the store. Such a
	// VM waits for the leases that the callbacks of calls hold.
	var m *Module
	err = store.registration.gated(func() error {
		leave, err := e.enter(ePtr)
		if err != nil {
			return err
		}
		defer leave()
		finish, err := store.registration.begin(modName, sPtr)
		if err != nil {
			return err
		}
		if finish, err = store.registration.inSlot(sPtr, finish); err != nil {
			return err
		}
		var reg moduleRegistration
		defer func() { finish(reg) }()

		links := holdProviders(store, sPtr, ast, aPtr)
		var mPtr *C.WasmEdge_ModuleInstanceContext
		err = callGuest(ePtr, func() C.WasmEdge_Result {
			return C.wasmedgego_ExecutorRegister(ePtr, &mPtr, sPtr, aPtr, cname, cnameLen)
		})
		runtime.KeepAlive(modName)
		if err != nil {
			links.release(nil)
			return err
		}
		m = newOwnedModule(mPtr)
		links.release(m.node)
		reg = newModuleRegistration(mPtr, m.pinTarget())
		return nil
	})
	return m, err
}

// RegisterImport registers a [*Module] into store under its own module name.
// The store keeps mod alive while mod stays registered. In the store of its
// own [VM], a module of the VM lives only as long as the VM.
//
// It returns [ErrWrongVMWorkflow] for a module or the store of a VM that
// keeps its modules to itself. See [RunMode].
//
// It also returns ErrWrongVMWorkflow for a module that can disappear while it
// is registered. One example is a view of the active module of a VM, such as
// [VM.ActiveModule] returns. A run of the VM replaces the active module.
// Another example is a module from [CallFrame.Module].
func (e *Executor) RegisterImport(store *Store, mod *Module) error {
	if store == nil || mod == nil {
		return fmt.Errorf("%w: store and mod must not be nil", ErrInvalidArgument)
	}
	if !store.made() {
		return ErrClosed
	}
	if store.registration.isolated {
		return errIsolated("RegisterImport in the store of such a VM")
	}
	ePtr, err := e.h.acquireRLock()
	if err != nil {
		return err
	}
	defer e.h.releaseRLock()
	if err := e.awayFromCallFrame(ePtr); err != nil {
		return err
	}

	sPtr, err := store.h.acquireRLock()
	if err != nil {
		return err
	}
	defer store.h.releaseRLock()

	return store.registration.gated(func() error {
		// VM.Cleanup resets the registrations and waits for leases on its
		// modules.
		if err := store.registration.awaitReset(); err != nil {
			return err
		}
		mPtr, err := mod.h.acquireRLock()
		if err != nil {
			return err
		}
		defer mod.h.releaseRLock()
		pin, err := mod.registrationOwner()
		if err != nil {
			return err
		}
		if vm, ok := pin.owner.(*VM); ok && vm.isolated {
			return errIsolated("registering a module of such a VM in another store")
		}

		name := fromWasmEdgeString(C.WasmEdge_ModuleInstanceGetModuleName(mPtr))
		finish, err := store.registration.beginLeased(name, sPtr)
		if err != nil {
			return err
		}
		if finish, err = store.registration.inSlot(sPtr, finish); err != nil {
			return err
		}
		var reg moduleRegistration
		defer func() { finish(reg) }()
		if err := checkResult(C.WasmEdge_ExecutorRegisterImport(ePtr, sPtr, mPtr)); err != nil {
			return err
		}
		reg = newImportRegistration(mPtr, pin, store.registration)
		return nil
	})
}

// RegisterImportWithAlias registers a [*Module] into store under alias, with
// the restrictions of [Executor.RegisterImport].
func (e *Executor) RegisterImportWithAlias(store *Store, mod *Module, alias string) error {
	if store == nil || mod == nil {
		return fmt.Errorf("%w: store and mod must not be nil", ErrInvalidArgument)
	}
	if !store.made() {
		return ErrClosed
	}
	if store.registration.isolated {
		return errIsolated("RegisterImportWithAlias in the store of such a VM")
	}
	calias, caliasLen, err := goStringPtrAndLen(alias)
	if err != nil {
		return err
	}
	ePtr, err := e.h.acquireRLock()
	if err != nil {
		return err
	}
	defer e.h.releaseRLock()
	if err := e.awayFromCallFrame(ePtr); err != nil {
		return err
	}

	sPtr, err := store.h.acquireRLock()
	if err != nil {
		return err
	}
	defer store.h.releaseRLock()

	return store.registration.gated(func() error {
		// VM.Cleanup resets the registrations and waits for leases on its
		// modules.
		if err := store.registration.awaitReset(); err != nil {
			return err
		}
		mPtr, err := mod.h.acquireRLock()
		if err != nil {
			return err
		}
		defer mod.h.releaseRLock()
		pin, err := mod.registrationOwner()
		if err != nil {
			return err
		}
		if vm, ok := pin.owner.(*VM); ok && vm.isolated {
			return errIsolated("registering a module of such a VM in another store")
		}

		finish, err := store.registration.beginLeased(alias, sPtr)
		if err != nil {
			return err
		}
		if finish, err = store.registration.inSlot(sPtr, finish); err != nil {
			return err
		}
		var reg moduleRegistration
		defer func() { finish(reg) }()
		res := C.wasmedgego_ExecutorRegisterImportWithAlias(ePtr, sPtr, mPtr, calias, caliasLen)
		runtime.KeepAlive(alias)
		if err := checkResult(res); err != nil {
			return err
		}
		reg = newImportRegistration(mPtr, pin, store.registration)
		return nil
	})
}

// vmOf prepares a call of a function of a VM module through ePtr. Through
// another executor, the callbacks of the call can reenter the VM while
// writers of the VM wait for the leases of this call. The binding does not
// notice such a reentry. vmOf returns the VM and its executor. The call takes
// the gate of this executor before any lease, and its callbacks run for this
// executor.
func vmOf(fn *Function, ePtr *C.WasmEdge_ExecutorContext) (func(), *VM, *C.WasmEdge_ExecutorContext, error) {
	vm, ok := fn.h.currentOwner().(*VM)
	if !ok {
		return func() {}, nil, nil, nil
	}
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return nil, nil, nil, err
	}
	owner := C.WasmEdge_VMGetExecutorContext(ptr)
	// The VM's own executor takes the gate itself, and a callback's caller
	// on this thread already holds it.
	if owner == ePtr || bool(C.wasmedgego_InExecutorCallback(owner)) {
		vm.h.releaseRLock()
		return func() {}, nil, nil, nil
	}
	return vm.h.releaseRLock, vm, owner, nil
}

// enterFor takes the executor gate and the gate of the VM whose function the
// call runs. It does not wait for one gate while it holds the other. The
// reason is that a callback of an exclusive call on this executor can need
// the gate of the VM. A callback of an exclusive call of the VM can also need
// the gate of this executor. Such a callback fails if it cannot take the gate
// at once. Instead, enterFor waits for the gate of the VM while it holds
// neither gate, and then takes its own gate if it is free.
func (e *Executor) enterFor(ptr *C.WasmEdge_ExecutorContext, vm *VM, vmExecutor *C.WasmEdge_ExecutorContext) (func(), error) {
	leave, err := e.enter(ptr)
	if err != nil || vmExecutor == nil {
		return leave, err
	}
	both := func(unlock, leave func()) func() {
		return func() {
			unlock()
			leave()
		}
	}
	for {
		unlock, ok := tryLockExecution(vmExecutor)
		if !ok && inAnyCallback() {
			if unlock, ok = lockExecutionInCallback(vmExecutor); !ok {
				leave()
				return nil, ErrWrongVMWorkflow
			}
		}
		if ok {
			return both(unlock, leave), nil
		}
		leave()
		unlock = lockExecution(vmExecutor)
		if leave, ok = tryLockExecution(ptr); ok {
			return both(unlock, leave), nil
		}
		unlock()
		if leave, err = e.enter(ptr); err != nil {
			return nil, err
		}
	}
}

// checkCompiledStatistics checks that the executor of ePtr has statistics if
// fn can be code that updates them. A VM compiles such code with instruction
// counting or cost measuring. The code updates the statistics of the
// executor that runs it, so that executor needs statistics. A function from a
// CallFrame can be such code if the callback runs for such code.
func checkCompiledStatistics(fn *Function, ePtr *C.WasmEdge_ExecutorContext) error {
	var compiled bool
	switch owner := fn.h.currentOwner().(type) {
	case *VM:
		compiled = owner.compiledStats
	case *CallFrame:
		compiled = owner.statsCode
	}
	if !compiled {
		return nil
	}
	if state := lookupExecutor(ePtr); state != nil && !state.stats {
		return fmt.Errorf("%w: the VM compiled the function to update statistics, which the executor has none of", ErrWrongVMWorkflow)
	}
	return nil
}

// Invoke synchronously invokes fn with params. If execution terminates
// cleanly, it returns no values and a nil error. A function of a VM module
// runs under the VM's gate, so its callbacks cannot reenter that VM.
//
// If the VM compiles its code with instruction counting or cost measuring,
// the code updates the statistics of the executor that runs it. Another
// executor then needs [Statistics] that its [Config] enables. If not, Invoke
// returns [ErrWrongVMWorkflow]. This is also true for a function that a
// callback of such code finds through its [CallFrame].
//
// If a VM keeps its modules to itself, a standalone host function takes the
// VM's functions as arguments only through the VM's own executor. See
// [RunMode].
func (e *Executor) Invoke(fn *Function, params ...Value) ([]Value, error) {
	if fn == nil {
		return nil, fmt.Errorf("%w: nil Function", ErrInvalidArgument)
	}
	ePtr, err := e.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer e.h.releaseRLock()
	if err := checkCompiledStatistics(fn, ePtr); err != nil {
		return nil, err
	}
	releaseVM, vm, owner, err := vmOf(fn, ePtr)
	if err != nil {
		return nil, err
	}
	defer releaseVM()
	leave, err := e.enterFor(ePtr, vm, owner)
	if err != nil {
		return nil, err
	}
	defer leave()

	fPtr, err := fn.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer fn.h.releaseRLock()

	if err := fn.checkInvocationArgs(params, ePtr); err != nil {
		return nil, err
	}
	ftPtr := C.WasmEdge_FunctionInstanceGetFunctionType(fPtr)
	var retLen C.uint32_t
	if ftPtr != nil {
		retLen = C.WasmEdge_FunctionTypeGetReturnsLength(ftPtr)
	}
	cparams, err := valuesToC(params)
	if err != nil {
		return nil, err
	}
	if err := fitArgsToParams(cparams, ftPtr, !fn.standaloneHost()); err != nil {
		return nil, err
	}
	unpin, err := pinFunctionValues(params, fn)
	if err != nil {
		return nil, err
	}
	defer unpin()
	var pParams *C.WasmEdge_Value
	if len(cparams) > 0 {
		pParams = unsafe.SliceData(cparams)
	}
	var crets []C.WasmEdge_Value
	var pRets *C.WasmEdge_Value
	if retLen > 0 {
		crets = make([]C.WasmEdge_Value, int(retLen))
		pRets = unsafe.SliceData(crets)
	}
	err = callGuest(ePtr, func() C.WasmEdge_Result {
		return C.wasmedgego_ExecutorInvokeFor(ePtr, fPtr, pParams, C.uint32_t(len(cparams)), pRets, retLen, owner)
	})
	runtime.KeepAlive(cparams)
	runtime.KeepAlive(params)
	if err == ErrTerminate {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return invocationValues(crets, params, fn.pinTarget()), nil
}

// AsyncInvoke launches fn asynchronously on a WasmEdge worker thread. It waits
// for exclusive use of the native executor, because the calls on that
// executor share its cancellation.
//
// A function of a VM module runs asynchronously only through the VM's own
// executor. Through another executor, AsyncInvoke returns
// [ErrWrongVMWorkflow]. It also returns ErrWrongVMWorkflow for a function from
// a [CallFrame].
func (e *Executor) AsyncInvoke(fn *Function, params ...Value) (*Async, error) {
	return e.asyncInvoke(nil, fn, params...)
}

// runsVMFunctionElsewhere reports whether fn is a function from a CallFrame,
// or a function of a VM whose executor is not ePtr. A WasmEdge worker thread
// cannot mark its callbacks as callbacks that run for a VM. A function from a
// CallFrame can belong to any VM.
func runsVMFunctionElsewhere(fn *Function, ePtr *C.WasmEdge_ExecutorContext) bool {
	var vm *VM
	switch owner := fn.h.currentOwner().(type) {
	case *VM:
		vm = owner
	case *CallFrame:
		return true
	default:
		return false
	}
	ptr, err := vm.h.acquireRLock()
	if err != nil {
		return false // The function lease reports the closed owner.
	}
	defer vm.h.releaseRLock()
	return C.WasmEdge_VMGetExecutorContext(ptr) != ePtr
}

func (e *Executor) asyncInvoke(ctx context.Context, fn *Function, params ...Value) (*Async, error) {
	if fn == nil {
		return nil, fmt.Errorf("%w: nil Function", ErrInvalidArgument)
	}
	ePtr, err := e.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	if e.fromCallFrame() || bool(C.wasmedgego_InExecutorCallback(ePtr)) {
		e.h.releaseRLock()
		return nil, ErrWrongVMWorkflow
	}
	if runsVMFunctionElsewhere(fn, ePtr) {
		e.h.releaseRLock()
		return nil, fmt.Errorf("%w: run a VM function asynchronously through the VM's Executor", ErrWrongVMWorkflow)
	}
	return startNativeAsync(ctx, ePtr, params, fn, e.h.releaseRLock, nil, func(cparams *C.WasmEdge_Value, n C.uint32_t) (*C.WasmEdge_Async, func(), error) {
		fPtr, err := fn.h.acquireRLock()
		if err != nil {
			return nil, nil, err
		}
		if err := fn.checkInvocationArgs(params, ePtr); err != nil {
			fn.h.releaseRLock()
			return nil, nil, err
		}
		if err := fitArgsToParams(unsafe.Slice(cparams, int(n)), C.WasmEdge_FunctionInstanceGetFunctionType(fPtr), !fn.standaloneHost()); err != nil {
			fn.h.releaseRLock()
			return nil, nil, err
		}
		return C.WasmEdge_ExecutorAsyncInvoke(ePtr, fPtr, cparams, n), fn.h.releaseRLock, nil
	}, fn.pinTarget)
}

// InvokeContext invokes fn and cancels execution automatically if ctx is done.
// It runs fn asynchronously with the restrictions of [Executor.AsyncInvoke].
// A function of a VM module runs only through the VM's own executor. Through
// another executor, InvokeContext returns [ErrWrongVMWorkflow]. It also
// returns ErrWrongVMWorkflow for a function from a [CallFrame].
func (e *Executor) InvokeContext(ctx context.Context, fn *Function, params ...Value) ([]Value, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	async, err := e.asyncInvoke(ctx, fn, params...)
	if err != nil {
		return nil, err
	}
	defer async.Close()
	return async.WaitContext(ctx)
}

func invokeExecHook(id uintptr, pre bool) {
	state := lookupExecutorID(id)
	if state == nil || state.quietHooks.Load() != 0 {
		return
	}
	hooks := state.hooks.Value()
	if hooks == nil {
		return
	}
	state.hookMu.Lock()
	fn := hooks.post
	if pre {
		fn = hooks.pre
	}
	state.hookMu.Unlock()
	if fn != nil {
		returned := false
		defer failOnGoexit("an executor hook", &returned)
		func() {
			defer recoverCallbackPanic("executor host hook")
			fn()
		}()
		returned = true
	}
}

//export goPreHostFuncHook
func goPreHostFuncHook(id C.uintptr_t) {
	invokeExecHook(uintptr(id), true)
}

//export goPostHostFuncHook
func goPostHostFuncHook(id C.uintptr_t) {
	invokeExecHook(uintptr(id), false)
}

// SetPreHostHook registers an experimental callback that runs before each
// host function execution. If fn is nil, it clears the callback. The binding
// recovers a panic in fn and reports it on standard error. Like a
// [HostFunc], fn must return.
func (e *Executor) SetPreHostHook(fn func()) error {
	return e.setHostHook(fn, true)
}

// SetPostHostHook registers an experimental callback that runs after each
// host function execution. If fn is nil, it clears the callback. The binding
// recovers a panic in fn and reports it on standard error. Like a
// [HostFunc], fn must return.
func (e *Executor) SetPostHostHook(fn func()) error {
	return e.setHostHook(fn, false)
}

func (e *Executor) setHostHook(fn func(), pre bool) error {
	ptr, err := e.h.acquireRLock()
	if err != nil {
		return err
	}
	defer e.h.releaseRLock()

	state := lookupExecutor(ptr)
	if state == nil {
		return ErrClosed
	}
	hooks := state.hooks.Value()
	if hooks == nil {
		return ErrClosed
	}
	state.hookMu.Lock()
	defer state.hookMu.Unlock()
	var id C.uintptr_t
	if fn != nil {
		id = C.uintptr_t(uintptr(unsafe.Pointer(ptr)))
	}
	if pre {
		hooks.pre = fn
		C.wasmedgego_RegisterPreHostHook(ptr, id)
	} else {
		hooks.post = fn
		C.wasmedgego_RegisterPostHostHook(ptr, id)
	}
	return nil
}
