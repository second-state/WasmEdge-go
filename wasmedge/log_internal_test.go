package wasmedge

import (
	"sync"
	"testing"
	"time"
)

// TestReappliedLogLevelDoesNotOverrideALaterSetting checks that a SetLog
// call leaves WasmEdge at the level that the program set last. The call runs
// while a CLI driver returns and restores the level of the program.
func TestReappliedLogLevelDoesNotOverrideALaterSetting(t *testing.T) {
	SetLogLevel(LogLevelInfo)
	original := setNativeLogLevel
	defer func() {
		setNativeLogLevel = original
		SetLogOff()
	}()
	var mu sync.Mutex
	var levels []int32
	paused, resume, other := make(chan struct{}), make(chan struct{}), make(chan struct{})
	setNativeLogLevel = func(level int32) {
		mu.Lock()
		first := levels == nil
		if first {
			levels = []int32{}
		}
		mu.Unlock()
		if first {
			// The reapply of the driver stops before it sets the level.
			close(paused)
			<-resume
		} else {
			close(other)
		}
		mu.Lock()
		levels = append(levels, level)
		mu.Unlock()
		original(level)
	}
	var wg sync.WaitGroup
	wg.Go(reapplyLogLevel)
	<-paused
	wg.Go(SetLogOff)
	// SetLogOff must wait for the reapply that started before it.
	select {
	case <-other:
	case <-time.After(100 * time.Millisecond):
	}
	close(resume)
	wg.Wait()
	if want := []int32{int32(LogLevelInfo), logOff}; len(levels) != 2 || levels[0] != want[0] || levels[1] != want[1] {
		t.Fatalf("native levels = %v, want %v", levels, want)
	}
}

// TestSetLogLevelIgnoresUnknownLevels checks that SetLogLevel ignores a level
// that WasmEdge does not know. This is also true for a level that equals
// logOff.
func TestSetLogLevelIgnoresUnknownLevels(t *testing.T) {
	SetLogLevel(LogLevelWarn)
	defer SetLogOff()
	original := setNativeLogLevel
	defer func() { setNativeLogLevel = original }()
	var calls int
	setNativeLogLevel = func(level int32) {
		calls++
		original(level)
	}
	for _, level := range []LogLevel{-1, LogLevelCritical + 1, 99} {
		SetLogLevel(level)
	}
	if calls != 0 {
		t.Errorf("SetLogLevel of unknown levels changed the native level %d times", calls)
	}
	logLevelMu.Lock()
	setting := logSetting
	logLevelMu.Unlock()
	if setting != int32(LogLevelWarn) {
		t.Errorf("log setting after unknown levels = %d, want warn (%d)", setting, LogLevelWarn)
	}
}

func TestSetLogCallbackPublishesAfterAcquiringDelivery(t *testing.T) {
	defer SetLogCallback(nil)
	deliverMu.Lock()
	logMu.RLock()
	old := logGen
	logMu.RUnlock()
	started, done := make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		SetLogCallback(func(LogRecord) {})
		close(done)
	}()
	<-started
	select {
	case <-done:
		deliverMu.Unlock()
		t.Fatal("registration returned while delivery held the lock")
	case <-time.After(30 * time.Millisecond):
	}
	logMu.RLock()
	published := logGen != old
	logMu.RUnlock()
	deliverMu.Unlock()
	<-done
	if published {
		t.Fatal("the new callback was published while registration still waited for delivery")
	}
}
