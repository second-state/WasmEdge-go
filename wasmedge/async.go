package wasmedge

// #include "shims.h"
import "C"
import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
	"unsafe"
)

// Async wraps an asynchronous WebAssembly execution.
type Async struct {
	state *asyncState
}

type asyncState struct {
	mu       sync.Mutex
	ptr      *C.WasmEdge_Async
	executor *C.WasmEdge_ExecutorContext
	probe    *C.WasmEdge_FunctionInstanceContext
	closed   bool
	readers  int
	done     chan struct{}
	values   []Value
	err      error
}

type asyncStart func(*C.WasmEdge_Value, C.uint32_t) (*C.WasmEdge_Async, func(), error)

// startNativeAsync takes ownership of release, even if the start fails. If
// prepare is not nil, startNativeAsync calls it before the start. If ast is
// not nil, prepare reads ast, and then ends the lease of ast with releaseAST.
func startNativeAsync(ctx context.Context, executor *C.WasmEdge_ExecutorContext, params []Value, fn *Function, release func(), ast *ASTModule, prepare func(releaseAST func()) error, start asyncStart, resultOwner func() nativeViewOwner) (*Async, error) {
	// The call runs on another thread, whose callbacks cannot tell that they
	// reenter the caller of this callback.
	if inAnyCallback() {
		release()
		return nil, fmt.Errorf("%w: asynchronous call in a host callback", ErrWrongVMWorkflow)
	}
	exec := lookupExecutor(executor)
	if exec == nil {
		release()
		return nil, ErrClosed
	}
	gate, releaseAST := gateLease{gate: &exec.execution, write: true}, func() {}
	var err error
	if ast != nil {
		_, releaseAST, err = ast.leaseWith(ctx, false, gate)
	} else {
		err = gate.lock(ctx)
	}
	if err != nil {
		release()
		return nil, err
	}
	// Only a run, which prepares a new module, can replace the active one.
	replaces := prepare != nil
	if replaces {
		exec.vmState.Lock()
	}
	stop := func() {
		if replaces {
			exec.vmState.Unlock()
		}
		exec.unlockExecution()
		releaseAST()
		release()
	}

	cparams, err := valuesToC(params)
	if err != nil {
		stop()
		return nil, err
	}
	if prepare != nil {
		if err := prepare(releaseAST); err != nil {
			stop()
			if err == ErrTerminate {
				done := make(chan struct{})
				close(done)
				return &Async{state: &asyncState{done: done}}, nil
			}
			return nil, err
		}
		if ctx != nil && ctx.Err() != nil {
			stop()
			return nil, ctx.Err()
		}
	}
	params = slices.Clone(params)
	unpin, err := pinFunctionValues(params, fn)
	if err != nil {
		stop()
		return nil, err
	}
	endGuest, err := beginGuestCall(ctx, executor)
	if err != nil {
		unpin()
		stop()
		return nil, err
	}
	ptr, cleanup, err := start(unsafe.SliceData(cparams), C.uint32_t(len(cparams)))
	if err != nil || ptr == nil {
		endGuest()
		if cleanup != nil {
			cleanup()
		}
		unpin()
		stop()
		if err != nil {
			return nil, err
		}
		return nil, ErrAllocationFailed
	}

	s := &asyncState{ptr: ptr, executor: executor, done: make(chan struct{})}
	// The goroutine that runs await owns the native handle and its
	// dependencies, even when no Go Async wrapper is reachable. A native
	// delete does not join.
	go s.await(params, resultOwner, func() {
		endGuest()
		if cleanup != nil {
			cleanup()
		}
		unpin()
		stop()
	})
	return &Async{state: s}, nil
}

func (s *asyncState) await(params []Value, resultOwner func() nativeViewOwner, release func()) {
	C.WasmEdge_AsyncWait(s.ptr)
	owner := resultOwner()

	s.mu.Lock()
	arity := C.WasmEdge_AsyncGetReturnsLength(s.ptr)
	crets := make([]C.WasmEdge_Value, int(arity))
	res := C.WasmEdge_AsyncGet(s.ptr, unsafe.SliceData(crets), arity)
	s.err = checkExecution(res, s.executor)
	if s.err == nil {
		s.values = invocationValues(crets, params, owner)
	}

	// A stop request can arrive between the final guest instruction and the
	// completion of the native future. Before you unlock the executor,
	// consume any stop token that remains. The probe uses a zero-cost native
	// host entry.
	if s.probe != nil {
		C.wasmedgego_DrainCancellation(s.executor, s.probe)
		C.WasmEdge_FunctionInstanceDelete(s.probe)
		s.probe = nil
	}
	C.WasmEdge_AsyncDelete(s.ptr)
	s.ptr = nil
	s.mu.Unlock()

	release()
	close(s.done)
}

// executorStopper interrupts work on an executor that has no Async of its
// own, such as a start function. When the binding cancels a finished native
// Async, the Async still sets the stop token of its executor.
type executorStopper struct {
	executor *C.WasmEdge_ExecutorContext
	probe    *C.WasmEdge_FunctionInstanceContext
	async    *C.WasmEdge_Async
	stopped  bool
}

// newExecutorStopper creates an executorStopper for executor. The caller holds
// the exclusive gate of the executor, so only the probe runs on the executor
// while the stopper starts.
func newExecutorStopper(executor *C.WasmEdge_ExecutorContext) (*executorStopper, error) {
	state := lookupExecutor(executor)
	if state == nil {
		return nil, ErrClosed
	}
	probe := C.wasmedgego_NewCancellationProbe()
	if probe == nil {
		return nil, ErrAllocationFailed
	}
	state.quietHooks.Add(1)
	a := C.WasmEdge_ExecutorAsyncInvoke(executor, probe, nil, 0)
	if a != nil {
		// The probe consumes the stop token on entry, so it must finish
		// before any stop request.
		C.WasmEdge_AsyncWait(a)
	}
	state.quietHooks.Add(-1)
	if a == nil {
		C.WasmEdge_FunctionInstanceDelete(probe)
		return nil, ErrAllocationFailed
	}
	return &executorStopper{executor: executor, probe: probe, async: a}, nil
}

func (s *executorStopper) stop() {
	s.stopped = true
	C.WasmEdge_AsyncCancel(s.async)
}

// close consumes a stop request that arrived after the work finished.
func (s *executorStopper) close() {
	if s.stopped {
		C.wasmedgego_DrainCancellation(s.executor, s.probe)
	}
	C.WasmEdge_AsyncDelete(s.async)
	C.WasmEdge_FunctionInstanceDelete(s.probe)
}

// inOwnCallback reports whether this thread runs a host callback of the
// unfinished execution. Such a callback cannot wait for its own execution.
// The execution counts as finished once await took its result and cleared
// ptr. This happens before await lets other calls use the executor. Thus a
// callback of such a call can wait for done.
func (s *asyncState) inOwnCallback() bool {
	select {
	case <-s.done:
		return false
	default:
	}
	s.mu.Lock()
	finished := s.ptr == nil
	s.mu.Unlock()
	return !finished && s.executor != nil && bool(C.wasmedgego_InExecutorCallback(s.executor))
}

// awaitDone waits for the execution to finish.
func (s *asyncState) awaitDone() error {
	if s.inOwnCallback() {
		return ErrWrongVMWorkflow
	}
	<-s.done
	return nil
}

// Close waits for the native execution to finish and releases the result
// handle. Another goroutine can request cancellation while Close waits.
//
// From a host callback of the execution, these methods return
// [ErrWrongVMWorkflow] instead of a wait:
//   - Close
//   - [Async.Wait]
//   - [Async.WaitTimeout]
//   - [Async.Result]
//   - [Async.WaitContext]
func (a *Async) Close() error {
	if a == nil || a.state == nil {
		return nil
	}
	s := a.state
	if err := s.awaitDone(); err != nil {
		return err
	}
	s.mu.Lock()
	s.closed = true
	s.clearResult()
	s.mu.Unlock()
	return nil
}

func (s *asyncState) clearResult() {
	if s.closed && s.readers == 0 {
		s.values = nil
		s.err = nil
	}
}

func (a *Async) open() (*asyncState, error) {
	if a == nil || a.state == nil {
		return nil, ErrClosed
	}
	s := a.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	return s, nil
}

// Wait blocks until the asynchronous execution finishes.
func (a *Async) Wait() error {
	s, err := a.open()
	if err != nil {
		return err
	}
	return s.awaitDone()
}

// WaitTimeout waits up to timeout for the execution to finish. From a host
// callback of the execution, it returns [ErrWrongVMWorkflow] instead of a
// wait. With a timeout of zero or less, it does not wait.
func (a *Async) WaitTimeout(timeout time.Duration) (bool, error) {
	s, err := a.open()
	if err != nil {
		return false, err
	}
	select {
	case <-s.done:
		return true, nil
	default:
	}
	if timeout <= 0 {
		return false, nil
	}
	if s.inOwnCallback() {
		return false, ErrWrongVMWorkflow
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.done:
		return true, nil
	case <-timer.C:
		return false, nil
	}
}

// Cancel requests cancellation of a live execution. Each call sends a new
// request. The first function entry or loop iteration that sees a request
// consumes it. That entry or iteration can be in a nested call whose error a
// host function handles.
func (a *Async) Cancel() error {
	if a == nil || a.state == nil {
		return ErrClosed
	}
	s := a.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.ptr == nil || bool(C.WasmEdge_AsyncWaitFor(s.ptr, 0)) {
		return nil
	}
	if s.probe == nil {
		probe := C.wasmedgego_NewCancellationProbe()
		if probe == nil {
			return ErrAllocationFailed
		}
		if bool(C.WasmEdge_AsyncWaitFor(s.ptr, 0)) {
			C.WasmEdge_FunctionInstanceDelete(probe)
			return nil
		}
		s.probe = probe
	}
	C.WasmEdge_AsyncCancel(s.ptr)
	return nil
}

// cancelUntilDone repeats Cancel until the execution finishes.
func (a *Async) cancelUntilDone() {
	if a == nil || a.state == nil {
		return
	}
	repeatStopRequest(func() bool { return a.Cancel() == nil }, a.state.done)
}

// repeatStopRequest repeats the stop request until done is closed or stop
// reports failure. The reason is that a nested call can consume a stop
// request for the whole run.
func repeatStopRequest(stop func() bool, done <-chan struct{}) {
	const maxDelay = 100 * time.Millisecond
	for delay := time.Millisecond; stop(); delay = min(2*delay, maxDelay) {
		timer := time.NewTimer(delay)
		select {
		case <-done:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Result blocks until the execution finishes and returns its WebAssembly
// return values.
func (a *Async) Result() ([]Value, error) {
	if a == nil || a.state == nil {
		return nil, ErrClosed
	}
	s := a.state
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	s.readers++
	s.mu.Unlock()
	if err := s.awaitDone(); err != nil {
		s.mu.Lock()
		s.readers--
		s.clearResult()
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Lock()
	values, err := slices.Clone(s.values), s.err
	s.readers--
	s.clearResult()
	s.mu.Unlock()
	return values, err
}

// WaitContext waits for the asynchronous execution, and uses
// [context.AfterFunc] to obey the cancellation and deadline of ctx. If ctx is
// cancelled and this interrupts the execution, the returned error matches
// both `ctx.Err()` and [ErrInterrupted] with [errors.Is]. Once ctx is done, it
// repeats the cancellation request until the execution stops.
//
// Cancellation is cooperative. These items can delay the native completion
// beyond the deadline:
//   - code compiled without interruptibility
//   - a host callback that blocks
//   - native setup
//
// The call keeps the execution resources until the worker exits.
func (a *Async) WaitContext(ctx context.Context) ([]Value, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if a != nil && a.state != nil && a.state.inOwnCallback() {
		return nil, ErrWrongVMWorkflow
	}
	if err := ctx.Err(); err != nil {
		go a.cancelUntilDone()
		_, werr := a.Result()
		if werr != nil {
			return nil, errors.Join(err, werr)
		}
		return nil, err
	}
	stop := context.AfterFunc(ctx, a.cancelUntilDone)
	defer stop()

	vals, err := a.Result()
	if err != nil && ctx.Err() != nil {
		return nil, errors.Join(ctx.Err(), err)
	}
	return vals, err
}
