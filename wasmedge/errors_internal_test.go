package wasmedge

import (
	"errors"
	"fmt"
	"testing"
)

func TestHostErrorsAreDroppedWhenPopped(t *testing.T) {
	exec, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	ptr := exec.h.ptr
	h := &lookupExecutor(ptr).hostErrors
	h.begin()
	defer h.end()

	// A long run can raise and handle many host errors in nested calls.
	for i := range 1000 {
		cause := fmt.Errorf("host error %d", i)
		res := stashHostError(cause, ptr)
		if err := checkExecution(res, ptr); !errors.Is(err, cause) {
			t.Fatalf("host error %d = %v", i, err)
		}
		if err := checkExecution(res, ptr); errors.Is(err, cause) {
			t.Fatalf("host error %d was returned twice", i)
		}
	}
	if n := len(h.pending); n != 0 {
		t.Fatalf("the scope retains %d popped host errors", n)
	}
}

func TestStashedHostErrorsBelongToTheirExecutor(t *testing.T) {
	a, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	// A native host function on executor b can return the code of a stashed
	// error of executor a.
	cause := errors.New("host error of a")
	res := stashHostError(cause, a.h.ptr)
	if err := checkExecution(res, b.h.ptr); errors.Is(err, cause) {
		t.Fatal("a result of another executor took the stashed error")
	}
	if err := checkExecution(res, a.h.ptr); !errors.Is(err, cause) {
		t.Fatalf("stashed error = %v", err)
	}
}
