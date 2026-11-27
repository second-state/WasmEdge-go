package wasmedge

import (
	"context"
	"errors"
	"runtime"
	"sync"
)

var (
	// ErrClosed reports an attempt to use a closed or transferred WasmEdge
	// resource handle.
	ErrClosed = errors.New("wasmedge: resource is closed")

	// ErrResourceInUse reports that a dependent native resource still needs
	// this one, or that a borrowed view is not available for now. For example,
	// a view of the active module of a VM is not available while a VM run can
	// replace that module. The caller can retry such an operation.
	ErrResourceInUse = errors.New("wasmedge: resource is in use")

	// ErrAllocationFailed reports that a native WasmEdge C allocation returns
	// NULL.
	ErrAllocationFailed = errors.New("wasmedge: native context allocation failed")

	// ErrInvalidArgument reports that a caller passes an invalid Go argument,
	// such as:
	//   - a nil value for a required input
	//   - a negative length, or a length that overflows
	//   - an embedded NUL byte in a C path or argument
	ErrInvalidArgument = errors.New("wasmedge: invalid argument")
)

// cHandle manages a native WasmEdge pointer. It supplies these features:
//   - thread-safe access
//   - a deterministic Close()
//   - a GC cleanup as a fallback
//   - a pin of the owner for a borrowed view
type cHandle[P comparable] struct {
	mu        sync.Mutex
	users     int
	idle      chan struct{}
	ptr       P
	owned     bool
	closed    bool
	cleanup   runtime.Cleanup
	owner     any
	view      *nativeLifetime
	onClose   func()
	closeDone chan struct{}
}

type nativeLifetime struct {
	mu        sync.Mutex
	closed    bool
	paused    bool
	temporary bool // native execution can replace active VM modules
	users     int
	holds     int
	// orphaned deletes the native context of an owner that the GC collected
	// while it had holds. It runs when the last hold ends. See retainNative.
	orphaned func()
	idle     chan struct{}
	// node is the module that l guards in the graph of linked modules.
	node *linkNode
	// referenceFree counts the registrations of a host module in VMs that
	// keep their modules to themselves. It also counts the registrations in
	// progress. Such a module must not gain a table or a reference global.
	referenceFree int
}

// closeCollected closes the lifetime of a collected handle, which has no
// users left.
func (l *nativeLifetime) closeCollected() {
	l.markClosed()
	l.closeLinks()
}

// markClosed closes l, which has no users, but leaves the node of its module
// open, as waitClosed does.
func (l *nativeLifetime) markClosed() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
}

func (l *nativeLifetime) invalidate() {
	l.waitClosed()
	l.closeLinks()
}

// waitClosed closes l and waits until it has no users. It leaves the node of
// its module open for an owner that deletes the module natively first.
func (l *nativeLifetime) waitClosed() {
	idle, _ := l.beginClose(false, false)
	if idle != nil {
		<-idle
	}
}

// beginClose fails, and does not close l, if noWait is true and l has users.
func (l *nativeLifetime) beginClose(checkHolds, noWait bool) (<-chan struct{}, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if checkHolds && l.holds != 0 {
		return nil, ErrResourceInUse
	}
	if noWait && l.users != 0 {
		return nil, ErrWrongVMWorkflow
	}
	l.closed = true
	return l.waitForUsers(), nil
}

func (l *nativeLifetime) waitForUsers() <-chan struct{} {
	if l.users > 0 && l.idle == nil {
		l.idle = make(chan struct{})
	}
	return l.idle
}

// pause waits until the users of l finish. If ctx is not nil, the wait also
// ends once ctx is done. In that case, pause resumes l. A host callback
// cannot wait for users, because its own caller can be one. For this reason,
// pause fails in a host callback while l has users.
func (l *nativeLifetime) pause(ctx context.Context) error {
	inCallback := inAnyCallback()
	l.mu.Lock()
	if inCallback && l.users != 0 {
		l.mu.Unlock()
		return ErrWrongVMWorkflow
	}
	l.paused = true
	idle := l.waitForUsers()
	l.mu.Unlock()
	if idle == nil {
		return nil
	}
	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}
	select {
	case <-idle:
		return nil
	case <-done:
		l.resume()
		return ctx.Err()
	}
}

// pauseIdle pauses l, unless l has users or is paused. A paused l gets no
// users until it resumes or closes. pauseIdle does not wait for users,
// because a host callback cannot wait for them. The caller of the callback
// can be one of them.
func (l *nativeLifetime) pauseIdle() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.users != 0 || l.paused {
		return false
	}
	l.paused = true
	return true
}

func (l *nativeLifetime) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func (l *nativeLifetime) resume() {
	l.mu.Lock()
	l.paused = false
	l.mu.Unlock()
}

// retain runs while the caller leases h. The returned release also pins the
// Go owner until after the deletion of the dependent native context.
func (h *cHandle[P]) retain(owner any) (func(), error) {
	release, err := h.retainNative()
	if err != nil {
		return nil, err
	}
	pin := h.pinTarget(owner)
	return func() {
		release()
		runtime.KeepAlive(pin)
	}, nil
}

// retainNative is retain without the pin of the Go owner. The native context
// stays alive until the release, even if the GC collects the owner before
// then. The reason is that the GC cleanup of the owner leaves the deletion to
// the release. A GC cleanup can hold a context in this way when a pin can
// keep the object of the cleanup alive. The pin does that through a path
// from the owner back to that object.
func (h *cHandle[P]) retainNative() (func(), error) {
	life := h.view
	life.mu.Lock()
	defer life.mu.Unlock()
	if life.closed {
		return nil, ErrClosed
	}
	life.holds++
	return life.releaseHold, nil
}

// releaseHold ends a hold on l, and deletes the native context of the
// collected owner of l after the last hold.
func (l *nativeLifetime) releaseHold() {
	l.mu.Lock()
	var orphaned func()
	if l.holds--; l.holds == 0 {
		orphaned, l.orphaned = l.orphaned, nil
	}
	l.mu.Unlock()
	if orphaned != nil {
		orphaned()
	}
}

// deferDeletion keeps del, the deletion of the native context of the
// collected owner of l, for the end of the last hold on l. It reports false
// if l has no holds.
func (l *nativeLifetime) deferDeletion(del func()) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.holds == 0 {
		return false
	}
	l.orphaned = del
	return true
}

func (l *nativeLifetime) acquire() bool {
	return l.tryAcquire() == nil
}

// tryAcquire returns ErrResourceInUse while l is paused. A paused lifetime
// resumes or closes when its owner completes the replacement of the
// lifetime.
func (l *nativeLifetime) tryAcquire() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	if l.paused {
		return ErrResourceInUse
	}
	l.users++
	return nil
}

func (l *nativeLifetime) release() {
	l.mu.Lock()
	l.users--
	if l.users == 0 && l.idle != nil {
		close(l.idle)
		l.idle = nil
	}
	l.mu.Unlock()
}

type nativeViewOwner struct {
	owner any
	life  *nativeLifetime
}

// collectedHandle is what the GC cleanup of an owned handle releases.
type collectedHandle[P comparable] struct {
	ptr      P
	view     *nativeLifetime
	deleteFn func(P)
}

func releaseCollected[P comparable](c collectedHandle[P]) {
	c.view.closeCollected()
	if !c.view.deferDeletion(func() { c.deleteFn(c.ptr) }) {
		c.deleteFn(c.ptr)
	}
}

// initOwned initializes h to manage an owned native pointer. As a safety net,
// it attaches a GC cleanup to parent. initOwned is a Go 1.27 generic method.
// The deleteFn MUST NOT reference parent.
func (h *cHandle[P]) initOwned[T any](parent *T, ptr P, deleteFn func(P), onClose func()) {
	h.ptr = ptr
	h.owned = true
	h.view = &nativeLifetime{}
	h.onClose = onClose
	var zero P
	if ptr != zero && deleteFn != nil {
		h.cleanup = runtime.AddCleanup(parent, releaseCollected[P], collectedHandle[P]{ptr: ptr, view: h.view, deleteFn: deleteFn})
	}
}

// initBorrowed initializes h as a borrowed view that keeps pin.owner alive.
func (h *cHandle[P]) initBorrowed(ptr P, pin nativeViewOwner) {
	h.ptr = ptr
	h.owned = false
	h.owner = pin.owner
	h.view = pin.life
}

// acquireRLock leases the native pointer, so that the caller does not hold
// the handle mutex during a call into WasmEdge. The caller must call
// releaseRLock after its use of the pointer.
func (h *cHandle[P]) acquireRLock() (P, error) {
	var zero P
	if h == nil {
		return zero, ErrClosed
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.ptr == zero {
		return zero, ErrClosed
	}
	if h.view != nil {
		if err := h.view.tryAcquire(); err != nil {
			return zero, err
		}
	}
	h.users++
	return h.ptr, nil
}

func (h *cHandle[P]) releaseRLock() {
	runtime.KeepAlive(h.owner)
	if h.view != nil {
		h.view.release()
	}
	h.mu.Lock()
	h.users--
	if h.users == 0 && h.idle != nil {
		close(h.idle)
		h.idle = nil
	}
	h.mu.Unlock()
}

// lockTransfer excludes other uses of h while the caller transfers the
// ownership of the native pointer.
func (h *cHandle[P]) lockTransfer() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return ErrClosed
	}
	if h.users != 0 {
		h.mu.Unlock()
		return ErrResourceInUse
	}
	if h.owned {
		h.view.mu.Lock()
		if h.view.users != 0 || h.view.holds != 0 {
			h.view.mu.Unlock()
			h.mu.Unlock()
			return ErrResourceInUse
		}
		h.view.paused = true
		h.view.mu.Unlock()
	}
	return nil
}

func (h *cHandle[P]) unlockTransfer() {
	if h.owned {
		h.view.resume()
	}
	h.mu.Unlock()
}

// disownLocked transfers native pointer ownership out of h after lockTransfer.
func (h *cHandle[P]) disownLocked() {
	var zero P
	if h.owned {
		h.cleanup.Stop()
		if h.view != nil {
			h.view.invalidate()
		}
	}
	h.ptr = zero
	h.owned = false
	h.closed = true
	h.onClose = nil
}

// currentOwner reads the owner of a handle that the caller does not lease.
func (h *cHandle[P]) currentOwner() any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.owner
}

func (h *cHandle[P]) pinTarget(fallback any) nativeViewOwner {
	if h.owner != nil {
		return nativeViewOwner{owner: h.owner, life: h.view}
	}
	return nativeViewOwner{owner: fallback, life: h.view}
}

// closeWith releases the native pointer if h owns it. It is safe for
// concurrent and repeated calls.
func (h *cHandle[P]) closeWith(deleteFn func(P)) error {
	return h.closeWithGuard(deleteFn, nil)
}

// closeWithGuard is closeWith with guard. It calls guard while it holds the
// handle mutex, before Close can wait for any lease. The guard can examine
// the stable pointer, but it must not wait for native execution.
func (h *cHandle[P]) closeWithGuard(deleteFn func(P), guard func(P) bool) error {
	return h.closeReserving(deleteFn, guard, nil)
}

// closeReserving is closeWithGuard with reserve. In a host callback, it calls
// reserve while it holds the handle mutex, once the handle has no users.
// reserve must not wait. It can fail the Close. If it succeeds, it returns a
// function that undoes the reservation. closeReserving calls that function if
// the Close fails later.
func (h *cHandle[P]) closeReserving(deleteFn func(P), guard func(P) bool, reserve func() (undo func(), err error)) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	var zero P
	if guard != nil && h.ptr != zero && (h.owned || h.users != 0) && guard(h.ptr) {
		h.mu.Unlock()
		return ErrWrongVMWorkflow
	}
	// A host callback cannot wait for leases that its caller ends only after
	// the callback returns.
	inCallback := inAnyCallback()
	if h.closed {
		done := h.closeDone
		h.mu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-done:
			return nil
		default:
		}
		if inCallback {
			return ErrWrongVMWorkflow
		}
		<-done
		return nil
	}
	if inCallback && h.users != 0 {
		h.mu.Unlock()
		return ErrWrongVMWorkflow
	}
	var undo func()
	if inCallback && reserve != nil {
		var err error
		if undo, err = reserve(); err != nil {
			h.mu.Unlock()
			return err
		}
	}
	var idle <-chan struct{}
	if h.owned && h.view != nil {
		var err error
		idle, err = h.view.beginClose(true, inCallback)
		if err != nil {
			if undo != nil {
				undo()
			}
			h.mu.Unlock()
			return err
		}
	}
	h.closed = true
	done := make(chan struct{})
	h.closeDone = done
	defer close(done)
	if h.users != 0 {
		h.idle = make(chan struct{})
		handleIdle := h.idle
		h.mu.Unlock()
		<-handleIdle
		h.mu.Lock()
	}
	ptr := h.ptr
	h.ptr = zero
	onClose := h.onClose
	h.onClose = nil
	owner := h.owner
	h.owner = nil

	owned := h.owned
	h.owned = false
	if owned {
		h.cleanup.Stop()
	}
	h.mu.Unlock()
	if idle != nil {
		<-idle
	}
	if owned && ptr != zero && deleteFn != nil {
		deleteFn(ptr)
	}
	if onClose != nil {
		onClose()
	}
	runtime.KeepAlive(owner)
	return nil
}
