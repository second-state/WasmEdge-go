package wasmedge

// #include "shims.h"
import "C"
import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"unsafe"
)

// Statistics wraps WasmEdge_StatisticsContext for instruction counts,
// execution throughput, and gas/cost metering.
type Statistics struct {
	h    cHandle[*C.WasmEdge_StatisticsContext]
	cost *costLimit
}

// costLimit guards the native metering configuration that every view of the
// statistics shares. Native code sets the limit from the configuration of
// each executor that it attaches the statistics to. For this reason, attach
// applies the limit from SetCostLimit again.
type costLimit struct {
	// gate blocks the calls that can run guest code with the statistics
	// while an attachment runs. If not, a call that starts during the
	// attachment runs without the limit.
	gate executionGate
	// mu orders the changes of the limit and the cost table against each
	// other and against the attachments. These changes do not wait for the
	// calls that read the limit and the table.
	mu    sync.Mutex
	limit *uint64
}

func (c *costLimit) beginCall(ctx context.Context) (func(), error) {
	if inAnyCallback() {
		// The outer call of this callback can block an attachment in the
		// queue. For this reason, the callback goes ahead of the attachments
		// that wait. An attachment that holds the gate waits only for native
		// code, so the callback waits for that attachment.
		c.gate.rLockAhead()
	} else if err := c.gate.lockContext(ctx, false); err != nil {
		return nil, err
	}
	return c.gate.RUnlock, nil
}

// set runs change, which changes the limit or the cost table of the native
// statistics. Native code changes both in place, so the calls that read them
// meanwhile do not have to finish first.
func (c *costLimit) set(change func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change()
}

// attach runs create, which attaches the statistics of ptr to a new native
// executor. Then attach applies the limit from SetCostLimit again. The calls
// that start meanwhile wait for attach. A host callback cannot wait for its
// own caller to finish. For this reason, attach fails in a host callback
// while a call uses the statistics.
func (s *Statistics) attach(ptr *C.WasmEdge_StatisticsContext, create func()) error {
	c := s.cost
	if inAnyCallback() {
		if !c.gate.TryLock() {
			return fmt.Errorf("%w: a host callback cannot change statistics in use", ErrWrongVMWorkflow)
		}
	} else {
		c.gate.Lock()
	}
	defer c.gate.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	create()
	if c.limit != nil {
		C.WasmEdge_StatisticsSetCostLimit(ptr, C.uint64_t(*c.limit))
	}
	return nil
}

func deleteStatistics(ptr *C.WasmEdge_StatisticsContext) {
	C.WasmEdge_StatisticsDelete(ptr)
}

// NewStatistics creates an owned [*Statistics] context.
func NewStatistics() (*Statistics, error) {
	ptr := C.WasmEdge_StatisticsCreate()
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	s := &Statistics{cost: &costLimit{}}
	s.h.initOwned(s, ptr, deleteStatistics, nil)
	return s, nil
}

// Close releases the native WasmEdge_StatisticsContext if s owns it.
func (s *Statistics) Close() error {
	if s == nil {
		return nil
	}
	return s.h.closeWith(deleteStatistics)
}

// InstrCount returns the total number of executed WebAssembly instructions.
func (s *Statistics) InstrCount() (uint64, error) {
	ptr, err := s.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer s.h.releaseRLock()
	return uint64(C.WasmEdge_StatisticsGetInstrCount(ptr)), nil
}

// InstrPerSecond returns the measured instruction throughput per second.
func (s *Statistics) InstrPerSecond() (float64, error) {
	ptr, err := s.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer s.h.releaseRLock()
	return float64(C.WasmEdge_StatisticsGetInstrPerSecond(ptr)), nil
}

// TotalCost returns the accumulated execution cost.
func (s *Statistics) TotalCost() (uint64, error) {
	ptr, err := s.h.acquireRLock()
	if err != nil {
		return 0, err
	}
	defer s.h.releaseRLock()
	return uint64(C.WasmEdge_StatisticsGetTotalCost(ptr)), nil
}

// costTableSize is the length of the cost table. Native code indexes the
// table by a 16-bit number.
const costTableSize = 1 << 16

// SetCostTable sets the cost of each instruction. The index of an entry is
// the position of the instruction in the list of WasmEdge, not its opcode in
// the binary format. This list is the UseOpCode section of wasmedge/enum.inc
// in the headers of the C API. For example, end (opcode 0x0B) has position 8
// in WasmEdge 0.19.0, and i32.add (opcode 0x6A) has position 96. Another
// release can have other positions.
//
// SetCostTable ignores the entries past the first 65536, which no instruction
// uses. An instruction without an entry costs 0.
//
// SetCostTable does not wait for the calls that run meanwhile. Each of these
// calls applies a new cost from the next instruction that reads it.
func (s *Statistics) SetCostTable(table []uint64) error {
	// Native code assigns a table in place if it has the length of the
	// native table. If the length differs, native code shortens or moves the
	// table that calls read while they run.
	if len(table) != costTableSize {
		full := make([]uint64, costTableSize)
		copy(full, table)
		table = full
	}
	ptr, err := s.h.acquireRLock()
	if err != nil {
		return err
	}
	defer s.h.releaseRLock()
	s.cost.set(func() {
		C.WasmEdge_StatisticsSetCostTable(ptr, (*C.uint64_t)(unsafe.Pointer(unsafe.SliceData(table))), C.uint32_t(len(table)))
		runtime.KeepAlive(table)
	})
	return nil
}

// SetCostLimit sets the maximum execution cost before execution traps with
// [ErrCostLimitExceeded].
//
// SetCostLimit does not wait for the calls that run meanwhile. An interpreted
// call checks the new limit from its next instruction. Compiled code checks it
// from the next time that a call enters the code.
//
// The limit stays when [NewExecutor] later attaches s to an executor. This is
// also true for another view of the same statistics, such as the view that
// [VM.Statistics] returns. See [WithStatistics].
func (s *Statistics) SetCostLimit(limit uint64) error {
	ptr, err := s.h.acquireRLock()
	if err != nil {
		return err
	}
	defer s.h.releaseRLock()
	s.cost.set(func() {
		C.WasmEdge_StatisticsSetCostLimit(ptr, C.uint64_t(limit))
		s.cost.limit = &limit
	})
	return nil
}

// Clear resets all recorded counters in the statistics context.
func (s *Statistics) Clear() error {
	ptr, err := s.h.acquireRLock()
	if err != nil {
		return err
	}
	defer s.h.releaseRLock()
	C.WasmEdge_StatisticsClear(ptr)
	return nil
}
