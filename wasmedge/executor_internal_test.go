package wasmedge

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"
)

// awaitWriter returns once a writer waits for g. Then g blocks readers.
func awaitWriter(g *executionGate) {
	for g.TryRLock() {
		g.RUnlock()
		runtime.Gosched()
	}
}

func receive(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

func TestExecutionGateWriters(t *testing.T) {
	var g executionGate
	g.RLock()
	locked := make(chan struct{})
	go func() {
		g.Lock()
		close(locked)
	}()
	awaitWriter(&g)
	select {
	case <-locked:
		t.Fatal("a writer got in beside a reader")
	default:
	}
	g.RUnlock()
	receive(t, locked, "the writer getting in after the reader")
	if g.TryRLock() || g.TryLock() {
		t.Fatal("the gate let a reader or another writer in beside a writer")
	}
	g.Unlock()

	// When a writer stops its wait, the gate admits the readers that the
	// writer blocked.
	g.RLock()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- g.lockContext(ctx, true) }()
	awaitWriter(&g)
	read := make(chan struct{})
	go func() {
		g.RLock()
		close(read)
	}()
	// The reader waits behind the writer.
	awaitWaiters(&g, 2)
	cancel()
	if err := <-stopped; !errors.Is(err, context.Canceled) {
		t.Fatalf("lockContext after its context ended = %v", err)
	}
	receive(t, read, "a held-back reader getting in")
	g.RUnlock()
	g.RUnlock()
	if !g.TryLock() {
		t.Fatal("the gate stays held after its readers left")
	}
	g.Unlock()
}

// awaitWaiters returns once n waiters wait for g.
func awaitWaiters(g *executionGate, n int) {
	for {
		g.mu.Lock()
		queued := len(g.queue)
		g.mu.Unlock()
		if queued >= n {
			return
		}
		runtime.Gosched()
	}
}

// TestExecutionGateLetsReadersInBetweenWriters checks that the gate admits the
// readers that wait for a writer when the writer leaves. The gate admits them
// before the writers that came after them. If not, writers that follow each
// other can starve the readers.
func TestExecutionGateLetsReadersInBetweenWriters(t *testing.T) {
	var g executionGate
	g.Lock()
	read := make(chan struct{})
	go func() {
		g.RLock()
		close(read)
	}()
	awaitWaiters(&g, 1)
	locked := make(chan struct{})
	go func() {
		g.Lock()
		close(locked)
	}()
	awaitWaiters(&g, 2)
	g.Unlock()
	receive(t, read, "the reader that came before the second writer getting in")
	select {
	case <-locked:
		t.Fatal("the second writer got in beside a reader")
	default:
	}
	g.RUnlock()
	receive(t, locked, "the second writer getting in after the reader")
	g.Unlock()
}

func TestExecutionGateLetsWritersInInTheOrderThatTheyCame(t *testing.T) {
	var g executionGate
	g.Lock()
	order := make(chan int, 3)
	for i := range cap(order) {
		go func() {
			g.Lock()
			order <- i
			g.Unlock()
		}()
		awaitWaiters(&g, i+1)
	}
	g.Unlock()
	for want := range cap(order) {
		select {
		case got := <-order:
			if got != want {
				t.Fatalf("writer %d got in as number %d", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("writer %d did not get in", want)
		}
	}
}

// TestExecutionGateLetsCallbackReadersAheadOfWaitingWriters checks that a host
// callback takes the gate of another executor as a reader ahead of the writers
// that wait for the gate. The wait of these writers can end only after the
// caller of the callback returns. The callback does not take the gate while a
// writer holds it.
func TestExecutionGateLetsCallbackReadersAheadOfWaitingWriters(t *testing.T) {
	var g executionGate
	g.RLock()
	locked := make(chan struct{})
	go func() {
		g.Lock()
		close(locked)
	}()
	awaitWaiters(&g, 1)
	if g.TryRLock() {
		t.Fatal("a reader got in ahead of a waiting writer")
	}
	if !g.TryRLockAhead() {
		t.Fatal("a callback reader waited for a waiting writer")
	}
	g.RUnlock()
	g.RUnlock()
	receive(t, locked, "the writer getting in after the readers")
	if g.TryRLockAhead() {
		t.Fatal("a callback reader got in beside a writer")
	}
	g.Unlock()
}

// TestLockTogetherWaitsWithoutTheOtherGate checks lockTogether while one of
// its gates is busy. It does not hold the other gate during the wait. When its
// context ends, it holds neither gate.
func TestLockTogetherWaitsWithoutTheOtherGate(t *testing.T) {
	for _, name := range []string{"the busy gate first", "the free gate first"} {
		t.Run(name, func(t *testing.T) {
			var busy, free executionGate
			a, b := gateLease{gate: &busy, write: true}, gateLease{gate: &free, write: true}
			if name == "the free gate first" {
				a, b = b, a
			}
			busy.Lock()
			ctx, cancel := context.WithCancel(t.Context())
			locked := make(chan error, 1)
			go func() { locked <- lockTogether(ctx, a, b) }()
			awaitWaiters(&busy, 1)
			if !free.TryLock() {
				t.Fatal("lockTogether holds the free gate while it waits for the busy one")
			}
			free.Unlock()
			cancel()
			if err := <-locked; !errors.Is(err, context.Canceled) {
				t.Fatalf("lockTogether after its context ended = %v", err)
			}
			busy.Unlock()
			if err := lockTogether(nil, a, b); err != nil {
				t.Fatal(err)
			}
			if busy.TryRLock() || free.TryRLock() {
				t.Error("lockTogether does not hold both gates")
			}
			a.unlock()
			b.unlock()
			if !busy.TryLock() || !free.TryLock() {
				t.Error("a gate stays held after its lease ended")
			}
		})
	}
}

// TestAFinishedAsyncHasNoOwnCallbacks checks that a finished asynchronous
// execution has no callbacks of its own. The execution finishes once await
// takes its result. This happens before the executor is free for other calls.
// A callback of such a call can wait for the execution, and it does not count
// as a callback of the execution.
func TestAFinishedAsyncHasNoOwnCallbacks(t *testing.T) {
	SetLogOff()
	vm, err := NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	exec, err := vm.Executor()
	if err != nil {
		t.Fatal(err)
	}
	ePtr, err := exec.h.acquireRLock()
	if err != nil {
		t.Fatal(err)
	}
	exec.h.releaseRLock()
	finished := &asyncState{executor: ePtr, done: make(chan struct{})}
	own := true
	ft, err := NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	host, err := NewFunction(ft, func(*CallFrame, []Value) ([]Value, error) {
		own = finished.inOwnCallback()
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	env, err := NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	if err := env.AddFunction("h", host); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	run := wmodule( // run calls env.h
		wsec(1, wvec(wfunc(nil, nil))...),
		wsec(2, wvec(append(append(wname("env"), wname("h")...), 0x00, 0x00))...),
		wsec(3, wvec([]byte{0})...),
		wsec(7, wvec(append(wname("run"), 0x00, 0x01))...),
		wsec(10, wvec(wbody(0x10, 0x00))...),
	)
	if _, err := vm.RunBytes(run, "run"); err != nil {
		t.Fatal(err)
	}
	if own {
		t.Fatal("a callback of another call on the executor counts as one of a finished execution")
	}
}

// TestSetCostTableWaitsForOtherChanges checks that SetCostTable waits for the
// other changes of its statistics, through every view of them. The reason is
// that native WasmEdge does not synchronize the changes of the cost table of
// a Statistics.
func TestSetCostTableWaitsForOtherChanges(t *testing.T) {
	stats, err := NewStatistics()
	if err != nil {
		t.Fatal(err)
	}
	defer stats.Close()
	stats.cost.mu.Lock()
	set := make(chan error, 1)
	go func() { set <- stats.SetCostTable(make([]uint64, 1024)) }()
	select {
	case err := <-set:
		stats.cost.mu.Unlock()
		t.Fatalf("SetCostTable returned %v while another change held the statistics", err)
	case <-time.After(100 * time.Millisecond):
	}
	stats.cost.mu.Unlock()
	if err := <-set; err != nil {
		t.Fatal(err)
	}
}

func TestInvokeContextCancelsWhileStatisticsAreBeingAttached(t *testing.T) {
	stats, err := NewStatistics()
	if err != nil {
		t.Fatal(err)
	}
	defer stats.Close()
	cfg, err := NewConfig(WithCostMeasuring(true))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	exec, err := NewExecutor(WithStatistics(stats), WithExecutorConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	ft, err := NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	called := make(chan struct{}, 1)
	fn, err := NewFunction(ft, func(*CallFrame, []Value) ([]Value, error) {
		called <- struct{}{}
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fn.Close()

	// Hold the same statistics lease that another metered guest holds.
	end, err := stats.cost.beginCall(nil)
	if err != nil {
		t.Fatal(err)
	}
	finish := sync.OnceFunc(end)
	defer finish()
	attached := make(chan error, 1)
	go func() {
		e, err := NewExecutor(WithStatistics(stats), WithExecutorConfig(cfg))
		if err == nil {
			e.Close()
		}
		attached <- err
	}()
	awaitWaiters(&stats.cost.gate, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := exec.InvokeContext(ctx, fn)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("InvokeContext = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("InvokeContext waited for the attachment after its deadline")
	}
	finish()
	if err := <-attached; err != nil {
		t.Fatal(err)
	}
	select {
	case <-called:
		t.Fatal("cancelled invocation entered the host function")
	default:
	}
	if _, err := exec.Invoke(fn); err != nil {
		t.Fatal(err)
	}
}
