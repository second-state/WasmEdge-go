package wasmedge

// #include "shims.h"
import "C"
import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"time"
)

// LogLevel represents a WasmEdge logging severity filter or message level.
type LogLevel int

const (
	LogLevelTrace    LogLevel = LogLevel(C.WasmEdge_LogLevel_Trace)
	LogLevelDebug    LogLevel = LogLevel(C.WasmEdge_LogLevel_Debug)
	LogLevelInfo     LogLevel = LogLevel(C.WasmEdge_LogLevel_Info)
	LogLevelWarn     LogLevel = LogLevel(C.WasmEdge_LogLevel_Warn)
	LogLevelError    LogLevel = LogLevel(C.WasmEdge_LogLevel_Error)
	LogLevelCritical LogLevel = LogLevel(C.WasmEdge_LogLevel_Critical)
)

func (l LogLevel) String() string {
	switch l {
	case LogLevelTrace:
		return "trace"
	case LogLevelDebug:
		return "debug"
	case LogLevelInfo:
		return "info"
	case LogLevelWarn:
		return "warn"
	case LogLevelError:
		return "error"
	case LogLevelCritical:
		return "critical"
	default:
		return "unknown"
	}
}

func (l LogLevel) slogLevel() slog.Level {
	switch l {
	case LogLevelTrace:
		return slog.LevelDebug - 4
	case LogLevelDebug:
		return slog.LevelDebug
	case LogLevelInfo:
		return slog.LevelInfo
	case LogLevelWarn:
		return slog.LevelWarn
	case LogLevelError:
		return slog.LevelError
	case LogLevelCritical:
		return slog.LevelError + 4
	default:
		return slog.LevelInfo
	}
}

// LogRecord represents a structured log message that libwasmedge emits.
type LogRecord struct {
	Level      LogLevel
	Time       time.Time
	ThreadID   uint64
	LoggerName string
	Message    string
}

var (
	logMu       sync.RWMutex
	logCallback func(LogRecord)
	// logGen counts the callbacks that SetLogCallback set. deliverLog drops
	// a record that waits for an earlier callback.
	logGen   uint64
	logQueue chan queuedLog
	// deliverMu stays locked while a callback runs, so that SetLogCallback
	// can wait for the previous callback.
	deliverMu sync.Mutex
)

// logQueueSize limits the number of records that wait for delivery to the
// callback.
const logQueueSize = 1024

type queuedLog struct {
	deliver func(LogRecord)
	gen     uint64
	record  LogRecord
}

// deliverLogs delivers the records in queue to their callbacks. The native
// sink calls goLogCallback under its own lock, often while the binding holds
// an executor gate. Thus the callbacks run on this goroutine instead, so that
// they can call WasmEdge. A callback that calls runtime.Goexit, as t.FailNow
// does, ends the goroutine. Then a new goroutine delivers the later records.
func deliverLogs(queue <-chan queuedLog) {
	exited := true
	defer func() {
		if exited {
			fmt.Fprintln(os.Stderr, "wasmedge: log callback called runtime.Goexit")
			go deliverLogs(queue)
		}
	}()
	for q := range queue {
		deliverLog(q)
	}
	exited = false
}

// deliverLog runs the callback of q, unless SetLogCallback replaced it.
func deliverLog(q queuedLog) {
	deliverMu.Lock()
	defer deliverMu.Unlock()
	logMu.RLock()
	replaced := q.gen != logGen
	logMu.RUnlock()
	if replaced {
		return
	}
	// The thread tells SetLogCallback that it runs in the callback.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	C.wasmedgego_SetInLogCallback(true)
	defer C.wasmedgego_SetInLogCallback(false)
	defer recoverCallbackPanic("log callback")
	q.deliver(q.record)
}

func init() {
	// WasmEdge replaces spdlog's process-wide default logger when the sink
	// changes. Install our sink before application goroutines can use it.
	C.wasmedgego_LogEnableCallback()
}

// logLevelMu orders the changes of the native log level, so that the level
// that the program set last applies. This is also true after a CLI driver
// returns.
var logLevelMu sync.Mutex

// logSetting is the log level that the program set last, or logOff.
// logLevelMu guards it. The CLI drivers set their own level, so logSetting
// applies again after each driver.
var logSetting = int32(LogLevelInfo) // WasmEdge's initial level

const logOff = -1

// setNativeLogLevel sets the WasmEdge log level to level. For logOff, it
// disables WasmEdge logging. Tests replace it.
var setNativeLogLevel = func(level int32) {
	if level == logOff {
		C.WasmEdge_LogOff()
	} else {
		C.WasmEdge_LogSetLevel(C.WasmEdge_LogLevel(level))
	}
}

func reapplyLogLevel() {
	logLevelMu.Lock()
	defer logLevelMu.Unlock()
	setNativeLogLevel(logSetting)
}

func setLogSetting(level int32) {
	logLevelMu.Lock()
	defer logLevelMu.Unlock()
	logSetting = level
	setNativeLogLevel(level)
}

// SetLogLevel configures the minimum severity level that WasmEdge logs. A
// level other than [LogLevelTrace] through [LogLevelCritical] changes
// nothing.
func SetLogLevel(level LogLevel) {
	if level.known() {
		setLogSetting(int32(level))
	}
}

func (l LogLevel) known() bool { return l >= LogLevelTrace && l <= LogLevelCritical }

// SetLogErrorLevel filters WasmEdge logs to error and critical levels.
func SetLogErrorLevel() {
	setLogSetting(int32(LogLevelError))
}

// SetLogDebugLevel enables debug-level WasmEdge logs.
func SetLogDebugLevel() {
	setLogSetting(int32(LogLevelDebug))
}

// SetLogOff disables WasmEdge logging output.
func SetLogOff() {
	setLogSetting(logOff)
}

// SetLogCallback installs a custom Go callback that receives structured
// WasmEdge log records. If fn is nil, SetLogCallback restores the console
// output. Records reach fn in order on a separate goroutine, shortly after
// WasmEdge emits them, so fn can call WasmEdge. While 1024 records wait for
// fn, the binding drops newer records.
//
// If fn panics, the binding recovers the panic and reports it on standard
// error. The binding also recovers and reports a call of [runtime.Goexit] in
// fn. Such a call ends the delivery of only that record.
//
// After SetLogCallback returns, the previous callback gets no more records,
// and no call of it is in progress. This does not apply if SetLogCallback
// runs in a callback, such as a host function or the previous callback
// itself. The previous callback can wait for such a callback. The binding
// drops the records that wait for the previous callback.
func SetLogCallback(fn func(LogRecord)) {
	// Take the delivery lock before you publish the new generation. The new
	// callback can wait for this registration to return.
	if !inAnyCallback() && !bool(C.wasmedgego_InLogCallback()) {
		deliverMu.Lock()
		defer deliverMu.Unlock()
	}
	logMu.Lock()
	logCallback = fn
	logGen++
	if fn != nil && logQueue == nil {
		logQueue = make(chan queuedLog, logQueueSize)
		go deliverLogs(logQueue)
	}
	logMu.Unlock()
}

// SetSlogLogger routes WasmEdge native log messages into a Go [slog.Logger].
// If logger is nil, SetSlogLogger restores the console output.
func SetSlogLogger(logger *slog.Logger) {
	if logger == nil {
		SetLogCallback(nil)
		return
	}
	SetLogCallback(func(rec LogRecord) {
		logger.LogAttrs(
			context.Background(),
			rec.Level.slogLevel(),
			rec.Message,
			slog.String("wasmedge.logger", rec.LoggerName),
			slog.Uint64("wasmedge.thread_id", rec.ThreadID),
		)
	})
}

//export goLogCallback
func goLogCallback(level C.WasmEdge_LogLevel, unixSec C.int64_t, threadID C.uint64_t, loggerBuf *C.char, loggerLen C.uint32_t, msgBuf *C.char, msgLen C.uint32_t) {
	logMu.RLock()
	cb, queue, gen := logCallback, logQueue, logGen
	logMu.RUnlock()
	loggerName, message := goStringN(loggerBuf, loggerLen), goStringN(msgBuf, msgLen)
	record := LogRecord{
		Level:      LogLevel(level),
		Time:       time.Unix(int64(unixSec), 0),
		ThreadID:   uint64(threadID),
		LoggerName: loggerName,
		Message:    message,
	}
	if cb == nil {
		fmt.Fprintf(os.Stdout, "[%s] [%s] %s\n", record.Time.Format(time.DateTime), record.Level, record.Message)
		return
	}
	// A wait for room in the queue can deadlock against a callback that
	// needs the gate that this thread holds.
	select {
	case queue <- queuedLog{deliver: cb, gen: gen, record: record}:
	default:
	}
}

// recoverCallbackPanic recovers a panic in the callback that kind names, and
// reports the panic on standard error. A panic must not unwind through native
// frames. If it does, C++ destructors do not release their locks, and shims.c
// does not restore its callback state.
func recoverCallbackPanic(kind string) {
	if r := recover(); r != nil {
		fmt.Fprintf(os.Stderr, "wasmedge: recovered panic in %s: %v\n%s", kind, r, debug.Stack())
	}
}
