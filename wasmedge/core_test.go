package wasmedge_test

import (
	"bytes"
	"errors"
	"log/slog"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

func TestVersion(t *testing.T) {
	if got := wasmedge.Version(); got != wasmedge.SupportedVersion {
		t.Fatalf("Version() = %q, want %q", got, wasmedge.SupportedVersion)
	}
	if wasmedge.VersionMajor() != wasmedge.SupportedVersionMajor ||
		wasmedge.VersionMinor() != wasmedge.SupportedVersionMinor ||
		wasmedge.VersionPatch() != wasmedge.SupportedVersionPatch {
		t.Fatalf("version parts = %d.%d.%d, want %d.%d.%d",
			wasmedge.VersionMajor(), wasmedge.VersionMinor(), wasmedge.VersionPatch(),
			wasmedge.SupportedVersionMajor, wasmedge.SupportedVersionMinor, wasmedge.SupportedVersionPatch,
		)
	}
}

// syncBuffer collects the slog output that the log delivery goroutine writes.
type syncBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	written chan struct{}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	select {
	case b.written <- struct{}{}:
	default:
	}
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestLoggingAndSlog(t *testing.T) {
	defer wasmedge.SetLogOff()
	defer wasmedge.SetLogCallback(nil)

	wasmedge.SetLogLevel(wasmedge.LogLevelError)
	out := &syncBuffer{written: make(chan struct{}, 1)}
	logger := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	wasmedge.SetSlogLogger(logger)

	// Trigger a native load failure so WasmEdge emits an error log record.
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	_, _ = loader.ParseBytes([]byte("not-wasm"))

	select {
	case <-out.written:
	case <-time.After(5 * time.Second):
		t.Fatal("no slog record for a native load failure")
	}
	if got := out.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "wasmedge.logger=") {
		t.Fatalf("slog output = %q", got)
	}
}

func TestLogCallbackPanicDoesNotUnwindNativeFrames(t *testing.T) {
	defer wasmedge.SetLogOff()
	defer wasmedge.SetLogCallback(nil)
	wasmedge.SetLogLevel(wasmedge.LogLevelError)
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	parse := func() {
		t.Helper()
		escaped := func() (escaped any) {
			defer func() { escaped = recover() }()
			_, _ = loader.ParseBytes([]byte("not-wasm"))
			return nil
		}()
		if escaped != nil {
			t.Fatalf("log callback panic escaped the native call: %v", escaped)
		}
	}

	var panics atomic.Int64
	wasmedge.SetLogCallback(func(wasmedge.LogRecord) {
		panics.Add(1)
		panic("log callback panic")
	})
	parse()
	parse()
	// A replaced callback gets none of the records that still wait for it.
	for deadline := time.Now().Add(5 * time.Second); panics.Load() < 2 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	records := make(chan wasmedge.LogRecord, 64)
	wasmedge.SetLogCallback(func(rec wasmedge.LogRecord) {
		select {
		case records <- rec:
		default:
		}
	})
	parse()
	select {
	case <-records:
	case <-time.After(5 * time.Second):
		t.Fatal("no log record after a recovered callback panic")
	}
	if panics.Load() == 0 {
		t.Fatal("the panicking callback never ran")
	}
}

// TestLogCallbackGoexitKeepsLaterRecords checks a callback that calls
// runtime.Goexit, as t.FailNow does. The call ends the goroutine that delivers
// the records, but it must not end the delivery of later records.
func TestLogCallbackGoexitKeepsLaterRecords(t *testing.T) {
	defer wasmedge.SetLogOff()
	defer wasmedge.SetLogCallback(nil)
	wasmedge.SetLogLevel(wasmedge.LogLevelError)
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	exited := make(chan struct{}, 1)
	wasmedge.SetLogCallback(func(wasmedge.LogRecord) {
		select {
		case exited <- struct{}{}:
		default:
		}
		runtime.Goexit()
	})
	_, _ = loader.ParseBytes([]byte("not-wasm"))
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the exiting callback never ran")
	}
	records := make(chan wasmedge.LogRecord, 64)
	wasmedge.SetLogCallback(func(rec wasmedge.LogRecord) {
		select {
		case records <- rec:
		default:
		}
	})
	_, _ = loader.ParseBytes([]byte("not-wasm"))
	select {
	case <-records:
	case <-time.After(5 * time.Second):
		t.Fatal("no log record after a callback called runtime.Goexit")
	}
}

// TestReplacedLogCallbackRunsNoMore checks that the previous callback does not
// run after SetLogCallback returns. Then the caller can release what the
// previous callback uses.
func TestReplacedLogCallbackRunsNoMore(t *testing.T) {
	defer wasmedge.SetLogOff()
	defer wasmedge.SetLogCallback(nil)
	wasmedge.SetLogLevel(wasmedge.LogLevelError)
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	for _, next := range []func(wasmedge.LogRecord){nil, func(wasmedge.LogRecord) {}} {
		var replaced, late atomic.Bool
		started := make(chan struct{}, 1)
		wasmedge.SetLogCallback(func(wasmedge.LogRecord) {
			select {
			case started <- struct{}{}:
			default:
			}
			time.Sleep(10 * time.Millisecond)
			if replaced.Load() {
				late.Store(true)
			}
		})
		for range 5 {
			_, _ = loader.ParseBytes([]byte("not-wasm"))
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the callback never ran")
		}
		wasmedge.SetLogCallback(next)
		replaced.Store(true)
		time.Sleep(100 * time.Millisecond)
		if late.Load() {
			t.Fatalf("the previous callback ran after SetLogCallback(%v) returned", next != nil)
		}
	}
}

// TestSetLogCallbackInTheLogCallbackReturns checks that SetLogCallback in the
// log callback does not wait for the callback that it runs in. The reason is
// that this callback waits for SetLogCallback.
func TestSetLogCallbackInTheLogCallbackReturns(t *testing.T) {
	defer wasmedge.SetLogOff()
	wasmedge.SetLogLevel(wasmedge.LogLevelError)
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ran, set := make(chan struct{}), make(chan struct{})
	var once sync.Once
	wasmedge.SetLogCallback(func(wasmedge.LogRecord) {
		once.Do(func() {
			close(ran)
			wasmedge.SetLogCallback(func(wasmedge.LogRecord) {})
			close(set)
		})
	})
	_, _ = loader.ParseBytes([]byte("not-wasm"))
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		wasmedge.SetLogCallback(nil)
		t.Fatal("the log callback never ran")
	}
	select {
	case <-set:
	case <-time.After(5 * time.Second):
		// The delivery of the log callback cannot end. Thus a SetLogCallback
		// outside a callback, such as a deferred one, does not return either.
		t.Fatal("SetLogCallback in the log callback did not return")
	}
	wasmedge.SetLogCallback(nil)
}

// TestSetLogCallbackInAHostFunctionDoesNotWaitForTheLogCallback checks that
// SetLogCallback in a host function does not wait for the previous log
// callback. That callback can wait for the call of the host function, for
// example for the gate of its VM.
func TestSetLogCallbackInAHostFunctionDoesNotWaitForTheLogCallback(t *testing.T) {
	defer wasmedge.SetLogOff()
	defer wasmedge.SetLogCallback(nil)
	wasmedge.SetLogLevel(wasmedge.LogLevelError)
	entered, release := make(chan struct{}), make(chan struct{})
	// The deferred SetLogCallback waits for the callback.
	releaseCallback := sync.OnceFunc(func() { close(release) })
	defer releaseCallback()
	var once sync.Once
	wasmedge.SetLogCallback(func(wasmedge.LogRecord) {
		once.Do(func() {
			close(entered)
			<-release
		})
	})
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	_, _ = loader.ParseBytes([]byte("not-wasm"))
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the log callback never ran")
	}
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	env, err := wasmedge.NewModule("env")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	ft, err := wasmedge.NewFunctionType(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ft.Close()
	h, err := wasmedge.NewFunction(ft, func(*wasmedge.CallFrame, []wasmedge.Value) ([]wasmedge.Value, error) {
		wasmedge.SetLogCallback(nil)
		return nil, nil
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.AddFunction("h", h); err != nil {
		t.Fatal(err)
	}
	if err := vm.RegisterModule(env); err != nil {
		t.Fatal(err)
	}
	ran := make(chan error, 1)
	go func() {
		_, err := vm.RunBytes(wasmHostCallModule(), "run")
		ran <- err
	}()
	select {
	case err := <-ran:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("SetLogCallback in a host function waited for the previous log callback")
		releaseCallback()
		<-ran
	}
}

func TestLogCallbackCanCallWasmEdge(t *testing.T) {
	defer wasmedge.SetLogOff()
	defer wasmedge.SetLogCallback(nil)
	wasmedge.SetLogLevel(wasmedge.LogLevelError)
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	called := make(chan error, 1)
	var nested sync.Once
	wasmedge.SetLogCallback(func(wasmedge.LogRecord) {
		// The record comes from inside LoadBytes, which holds the exclusive
		// gate of the VM. Nested logging takes the native sink lock.
		_, err := vm.ActiveModule()
		nested.Do(func() { _, _ = loader.ParseBytes([]byte("not-wasm")) })
		select {
		case called <- err:
		default:
		}
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = vm.LoadBytes([]byte("not-wasm"))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("LoadBytes with a log callback that calls WasmEdge did not return")
	}
	select {
	case err := <-called:
		if !errors.Is(err, wasmedge.ErrNotFound) {
			t.Fatalf("ActiveModule from the log callback: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the log callback never ran")
	}
}

func TestValTypeAndValues(t *testing.T) {
	cases := []struct {
		vt   wasmedge.ValType
		name string
	}{
		{wasmedge.ValTypeI32(), "i32"},
		{wasmedge.ValTypeI64(), "i64"},
		{wasmedge.ValTypeF32(), "f32"},
		{wasmedge.ValTypeF64(), "f64"},
		{wasmedge.ValTypeV128(), "v128"},
		{wasmedge.ValTypeFuncRef(), "funcref"},
		{wasmedge.ValTypeExternRef(), "externref"},
	}
	for _, tc := range cases {
		if tc.vt.String() != tc.name {
			t.Errorf("ValType.String() = %q, want %q", tc.vt.String(), tc.name)
		}
		if !tc.vt.Equal(tc.vt) {
			t.Errorf("ValType %s not equal to itself", tc.name)
		}
	}
	if !wasmedge.ValTypeFuncRef().IsRef() || !wasmedge.ValTypeFuncRef().IsRefNull() {
		t.Fatal("expected funcref to be nullable reference type")
	}

	// Test Go 1.27 generic methods on Value.
	v32 := wasmedge.Val[int32](-12345)
	if got := v32.MustGet[int32](); got != -12345 {
		t.Fatalf("MustGet[int32]() = %d, want -12345", got)
	}
	if _, err := v32.Get[int64](); !errors.Is(err, wasmedge.ErrTypeMismatch) {
		t.Fatalf("Get[int64]() on i32 error = %v, want ErrTypeMismatch", err)
	}

	vu64 := wasmedge.Val[uint64](math.MaxUint64 - 7)
	if got, err := vu64.Get[uint64](); err != nil || got != math.MaxUint64-7 {
		t.Fatalf("Get[uint64]() = %d, %v", got, err)
	}

	vf32 := wasmedge.Val[float32](3.25)
	if got := vf32.MustGet[float32](); got != 3.25 {
		t.Fatalf("MustGet[float32]() = %v, want 3.25", got)
	}

	vf64 := wasmedge.Val[float64](math.Pi)
	if got := vf64.MustGet[float64](); got != math.Pi {
		t.Fatalf("MustGet[float64]() = %v, want %v", got, math.Pi)
	}

	vec := wasmedge.NewV128(0x0102030405060708, 0x1112131415161718)
	vv := wasmedge.Val(vec)
	gotVec := vv.MustGet[wasmedge.V128]()
	hi, lo := gotVec.Uint64Parts()
	if hi != 0x0102030405060708 || lo != 0x1112131415161718 {
		t.Fatalf("V128 roundtrip = (%#x, %#x)", hi, lo)
	}

	// Null references.
	nf := wasmedge.NullFuncRef()
	if !nf.IsNullRef() {
		t.Fatal("NullFuncRef should be null")
	}
	if fn, err := nf.FuncRef(); err != nil || fn != nil {
		t.Fatalf("NullFuncRef.FuncRef() = %v, %v", fn, err)
	}

	ne := wasmedge.NullExternRef()
	if !ne.IsNullRef() {
		t.Fatal("NullExternRef should be null")
	}
	if val, ok, err := ne.ExternRef(); err != nil || ok || val != nil {
		t.Fatalf("NullExternRef.ExternRef() = %v, %v, %v", val, ok, err)
	}

	// Numeric values are never references, whatever bits they have.
	for _, v := range []wasmedge.Value{
		wasmedge.I32(5), wasmedge.I64(0), wasmedge.F32(1), wasmedge.F64(0),
		wasmedge.V128Val(wasmedge.NewV128(0, 7)),
	} {
		if v.IsNullRef() {
			t.Errorf("%s.IsNullRef() = true, want false", v)
		}
	}
}

func TestExternRefConcurrencyAndLifecycle(t *testing.T) {
	type payload struct{ ID int }

	var wg sync.WaitGroup
	for i := range 64 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			ref := wasmedge.NewExternRef(&payload{ID: n})
			v, err := wasmedge.ExternRefVal(ref)
			if err != nil {
				t.Errorf("ExternRefVal: %v", err)
				return
			}
			got, ok, err := v.ExternRef()
			if err != nil || !ok || got.(*payload).ID != n {
				t.Errorf("ExternRef() = %v, %v, %v", got, ok, err)
				return
			}
			if err := ref.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
			// Double close is idempotent.
			if err := ref.Close(); err != nil {
				t.Errorf("second Close: %v", err)
			}
			if _, ok, err := v.ExternRef(); !errors.Is(err, wasmedge.ErrClosed) || ok {
				t.Errorf("ExternRef after Close = %v, %v; want ErrClosed", ok, err)
			}
			if _, err := wasmedge.ExternRefVal(ref); !errors.Is(err, wasmedge.ErrClosed) {
				t.Errorf("ExternRefVal after Close = %v; want ErrClosed", err)
			}
		}(i)
	}
	wg.Wait()
}

func TestLimits(t *testing.T) {
	l1 := wasmedge.NewLimits(2)
	l2 := wasmedge.Limits{Min: 2, Max: 999, HasMax: false}
	if !l1.Equal(l2) {
		t.Fatal("unbounded Limits should ignore Max in Equal")
	}

	if _, err := wasmedge.NewLimitsWithMax(10, 5); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("NewLimitsWithMax(10, 5) err = %v, want ErrInvalidArgument", err)
	}

	badShared := wasmedge.Limits{Min: 1, Shared: true, HasMax: false}
	if err := badShared.Validate(); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("shared without max err = %v, want ErrInvalidArgument", err)
	}

	l64, err := wasmedge.NewLimits64WithMax(1, 16, false)
	if err != nil {
		t.Fatal(err)
	}
	mt, err := wasmedge.NewMemoryType(l64)
	if err != nil {
		t.Fatal(err)
	}
	defer mt.Close()
	gotLim, err := mt.Limits()
	if err != nil {
		t.Fatal(err)
	}
	if !gotLim.Equal(l64) || !gotLim.Memory64 {
		t.Fatalf("Memory64 limits roundtrip = %+v, want %+v", gotLim, l64)
	}
}

func TestConfigOptionsAndClosedSafety(t *testing.T) {
	cfg, err := wasmedge.NewConfig(
		wasmedge.WithStandard(wasmedge.StandardWasm3),
		wasmedge.WithProposals(wasmedge.ProposalSIMD, wasmedge.ProposalMemory64),
		wasmedge.WithoutProposals(wasmedge.ProposalComponent),
		wasmedge.WithWASI(),
		wasmedge.WithRunMode(wasmedge.RunModeAOT),
		wasmedge.WithMaxMemoryPages(128),
		wasmedge.WithMaxStackSize(1<<20),
		wasmedge.WithAllowAFUNIX(true),
		wasmedge.WithCompilerOptLevel(wasmedge.CompilerOptO2),
		wasmedge.WithCompilerOutputFormat(wasmedge.CompilerOutputWasm),
		wasmedge.WithCompilerDumpIR(true),
		wasmedge.WithCompilerGenericBinary(true),
		wasmedge.WithCompilerInterruptible(true),
		wasmedge.WithInstructionCounting(true),
		wasmedge.WithCostMeasuring(true),
		wasmedge.WithTimeMeasuring(true),
	)
	if err != nil {
		t.Fatal(err)
	}

	if !cfg.HasProposal(wasmedge.ProposalSIMD) || !cfg.HasProposal(wasmedge.ProposalMemory64) {
		t.Fatal("expected SIMD and Memory64 proposals enabled")
	}
	if cfg.HasProposal(wasmedge.ProposalComponent) {
		t.Fatal("expected Component proposal disabled")
	}
	if !cfg.HasHostRegistration(wasmedge.HostRegistrationWASI) {
		t.Fatal("expected WASI registration enabled")
	}
	if cfg.RunMode() != wasmedge.RunModeAOT {
		t.Fatalf("RunMode = %v, want %v", cfg.RunMode(), wasmedge.RunModeAOT)
	}
	if cfg.MaxMemoryPages() != 128 {
		t.Fatalf("MaxMemoryPages = %d, want 128", cfg.MaxMemoryPages())
	}
	if cfg.MaxStackSize() != 1<<20 {
		t.Fatalf("MaxStackSize = %d, want %d", cfg.MaxStackSize(), 1<<20)
	}
	if !cfg.IsAllowAFUNIX() {
		t.Fatal("expected AllowAFUNIX=true")
	}
	if cfg.CompilerOptLevel() != wasmedge.CompilerOptO2 {
		t.Fatalf("CompilerOptLevel = %v, want O2", cfg.CompilerOptLevel())
	}
	if cfg.CompilerOutputFormat() != wasmedge.CompilerOutputWasm {
		t.Fatalf("CompilerOutputFormat = %v, want wasm", cfg.CompilerOutputFormat())
	}
	if !cfg.IsCompilerDumpIR() || !cfg.IsCompilerGenericBinary() || !cfg.IsCompilerInterruptible() {
		t.Fatal("expected compiler flags enabled")
	}
	if !cfg.IsInstructionCounting() || !cfg.IsCostMeasuring() || !cfg.IsTimeMeasuring() {
		t.Fatal("expected statistics flags enabled")
	}

	if err := cfg.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Close(); err != nil {
		t.Fatal("second Close should succeed")
	}
	if err := cfg.AddProposal(wasmedge.ProposalSIMD); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("AddProposal on closed Config = %v, want ErrClosed", err)
	}
}

// TestUnknownEnumValuesOutsideConfig checks that the other constructors and
// lookups that take enums also reject unknown values. Native code keeps a
// mutability or a host registration in 8 bits. If it gets a value 256 more
// than a known value, it selects that known value. Other unknown values make
// it end the process.
func TestUnknownEnumValuesOutsideConfig(t *testing.T) {
	wasmedge.SetLogOff()
	for _, mut := range []wasmedge.Mutability{2, 10, 256 + wasmedge.MutabilityConst, 256 + wasmedge.MutabilityVar} {
		if gt, err := wasmedge.NewGlobalType(wasmedge.ValTypeI32(), mut); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			if gt != nil {
				gt.Close()
			}
			t.Errorf("NewGlobalType with %v = %v, want ErrInvalidArgument", mut, err)
		}
	}
	cfg, err := wasmedge.NewConfig(wasmedge.WithWASI())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	vm, err := wasmedge.NewVM(wasmedge.WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	for _, reg := range []wasmedge.HostRegistration{1, 256 + wasmedge.HostRegistrationWASI} {
		if mod, err := vm.ImportModule(reg); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			t.Errorf("ImportModule(%v) = %v, %v; want ErrInvalidArgument", reg, mod, err)
		}
	}
}

func TestConfigRejectsUnknownEnumValues(t *testing.T) {
	cfg, err := wasmedge.NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	// Native code keeps these values in 8 bits. If it gets a value 256 more
	// than a known value, it selects that known value.
	if err := cfg.SetStandard(wasmedge.StandardWasm1); err != nil {
		t.Fatal(err)
	}
	for _, std := range []wasmedge.Standard{wasmedge.StandardWasm3 + 1, 256 + wasmedge.StandardWasm3} {
		if err := cfg.SetStandard(std); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			t.Fatalf("SetStandard(%v) = %v, want ErrInvalidArgument", std, err)
		}
	}
	if cfg.HasProposal(wasmedge.ProposalSIMD) {
		t.Fatal("an unknown standard enabled SIMD")
	}
	if err := cfg.SetRunMode(wasmedge.RunModeJIT); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []wasmedge.RunMode{99, 256 + wasmedge.RunModeAOT} {
		if err := cfg.SetRunMode(mode); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			t.Fatalf("SetRunMode(%v) = %v, want ErrInvalidArgument", mode, err)
		}
	}
	if got := cfg.RunMode(); got != wasmedge.RunModeJIT {
		t.Fatalf("RunMode after unknown modes = %v", got)
	}
	if err := cfg.SetCompilerOptLevel(wasmedge.CompilerOptO1); err != nil {
		t.Fatal(err)
	}
	for _, level := range []wasmedge.CompilerOptLevel{wasmedge.CompilerOptOz + 1, 256 + wasmedge.CompilerOptO3} {
		if err := cfg.SetCompilerOptLevel(level); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			t.Fatalf("SetCompilerOptLevel(%v) = %v, want ErrInvalidArgument", level, err)
		}
	}
	if got := cfg.CompilerOptLevel(); got != wasmedge.CompilerOptO1 {
		t.Fatalf("CompilerOptLevel after unknown levels = %v", got)
	}
	if err := cfg.SetCompilerOutputFormat(wasmedge.CompilerOutputWasm); err != nil {
		t.Fatal(err)
	}
	for _, format := range []wasmedge.CompilerOutputFormat{99, 256 + wasmedge.CompilerOutputNative} {
		if err := cfg.SetCompilerOutputFormat(format); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			t.Fatalf("SetCompilerOutputFormat(%v) = %v, want ErrInvalidArgument", format, err)
		}
	}
	if got := cfg.CompilerOutputFormat(); got != wasmedge.CompilerOutputWasm {
		t.Fatalf("CompilerOutputFormat after unknown formats = %v", got)
	}
	if _, err := wasmedge.NewConfig(wasmedge.WithRunMode(99)); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("NewConfig with an unknown run mode = %v, want ErrInvalidArgument", err)
	}
	// If native code gets these values, it indexes a fixed-size bitset with
	// them and ends the process. The value 256 also wraps to the first
	// proposal.
	for _, p := range []wasmedge.Proposal{wasmedge.ProposalComponent + 1, 256} {
		if err := cfg.AddProposal(p); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			t.Fatalf("AddProposal(%v) = %v, want ErrInvalidArgument", p, err)
		}
		if err := cfg.RemoveProposal(p); !errors.Is(err, wasmedge.ErrInvalidArgument) {
			t.Fatalf("RemoveProposal(%v) = %v, want ErrInvalidArgument", p, err)
		}
		if cfg.HasProposal(p) {
			t.Fatalf("HasProposal(%v) = true", p)
		}
	}
	if !cfg.HasProposal(wasmedge.ProposalImportExportMutGlobals) {
		t.Fatal("an unknown proposal changed ImportExportMutGlobals")
	}
	unknown := wasmedge.HostRegistrationWASI + 1
	if err := cfg.AddHostRegistration(unknown); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("AddHostRegistration(%v) = %v, want ErrInvalidArgument", unknown, err)
	}
	if err := cfg.RemoveHostRegistration(unknown); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("RemoveHostRegistration(%v) = %v, want ErrInvalidArgument", unknown, err)
	}
	if cfg.HasHostRegistration(unknown) {
		t.Fatalf("HasHostRegistration(%v) = true", unknown)
	}
	if _, err := wasmedge.NewConfig(wasmedge.WithProposals(wasmedge.ProposalComponent + 1)); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("NewConfig with an unknown proposal = %v, want ErrInvalidArgument", err)
	}
}

func TestEmbeddedNULRejection(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()

	if err := vm.LoadFile("bad\x00path.wasm"); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("LoadFile with NUL = %v, want ErrInvalidArgument", err)
	}
	if _, err := wasmedge.NewWASIModule(wasmedge.WASIConfig{Args: []string{"ok", "bad\x00arg"}}); !errors.Is(err, wasmedge.ErrInvalidArgument) {
		t.Fatalf("NewWASIModule with NUL = %v, want ErrInvalidArgument", err)
	}
}

// TestRemoveProposalReportsAProposalThatStaysEnabled checks that
// RemoveProposal reports a proposal that stays enabled, instead of success.
// The reason is that native WasmEdge keeps a proposal that another enabled
// proposal depends on.
func TestRemoveProposalReportsAProposalThatStaysEnabled(t *testing.T) {
	cfg, err := wasmedge.NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	if err := cfg.AddProposal(wasmedge.ProposalGC); err != nil {
		t.Fatal(err)
	}
	for _, p := range []wasmedge.Proposal{wasmedge.ProposalFunctionReferences, wasmedge.ProposalReferenceTypes} {
		if err := cfg.RemoveProposal(p); !errors.Is(err, wasmedge.ErrInvalidArgument) || !cfg.HasProposal(p) {
			t.Fatalf("RemoveProposal(%v) while GC is enabled = %v, enabled %v", p, err, cfg.HasProposal(p))
		}
	}
	for _, p := range []wasmedge.Proposal{wasmedge.ProposalGC, wasmedge.ProposalFunctionReferences, wasmedge.ProposalReferenceTypes} {
		if err := cfg.RemoveProposal(p); err != nil || cfg.HasProposal(p) {
			t.Fatalf("RemoveProposal(%v) = %v, enabled %v", p, err, cfg.HasProposal(p))
		}
	}
}

// TestLookupFailuresAreErrors checks that the binding returns an *Error for a
// failure that native WasmEdge also reports.
func TestLookupFailuresAreErrors(t *testing.T) {
	wasmedge.SetLogOff()
	vm, err := wasmedge.NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.RegisterBytes("math", wasmMathModule()); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunBytes(wasmMathModule(), "add", wasmedge.I32(1), wasmedge.I32(2)); err != nil {
		t.Fatal(err)
	}
	memType, err := wasmedge.NewMemoryType(wasmedge.NewLimits(1))
	if err != nil {
		t.Fatal(err)
	}
	defer memType.Close()
	mem, err := wasmedge.NewMemory(memType)
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	type failure struct {
		err  error
		want wasmedge.ErrCode
	}
	failures := map[string]failure{}
	_, err = vm.FunctionType("missing")
	failures["FunctionType"] = failure{err, wasmedge.ErrFuncNotFound}
	_, err = vm.RegisteredFunctionType("math", "missing")
	failures["RegisteredFunctionType"] = failure{err, wasmedge.ErrFuncNotFound}
	_, err = vm.ExecuteRegistered("math", "missing")
	failures["ExecuteRegistered"] = failure{err, wasmedge.ErrFuncNotFound}
	_, err = mem.UnsafeSlice(wasmedge.PageSize, 1)
	failures["UnsafeSlice"] = failure{err, wasmedge.ErrMemoryOutOfBounds}
	for name, f := range failures {
		var native *wasmedge.Error
		if !errors.As(f.err, &native) || native.Code() != f.want {
			t.Errorf("%s = %#v, want an *Error with code %v", name, f.err, f.want)
		}
	}
}

// TestErrCodesNameTheNativeErrors checks that every native error code has a
// named ErrCode. This is also true for the codes of the GC,
// exception-handling, and component model proposals. The ErrCodes match the
// errors that WasmEdge returns and give their messages.
func TestErrCodesNameTheNativeErrors(t *testing.T) {
	wasmedge.SetLogOff()
	// The module has (tag (result i32)), but a tag type must have no results.
	wasm := assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtI32})})),
		encodeSection(13, encodeVec([][]byte{{0x00, 0x00}})),
	)
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasm)
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	validator, err := wasmedge.NewValidator(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer validator.Close()
	if err := validator.Validate(ast); !errors.Is(err, wasmedge.ErrInvalidTagResultType) {
		t.Fatalf("Validate of a tag with a result = %v, want ErrInvalidTagResultType", err)
	}
	for code, want := range map[wasmedge.ErrCode]string{
		wasmedge.ErrInvalidUninitLocal:    "uninitialized local",
		wasmedge.ErrMalformedSort:         "malformed sort",
		wasmedge.ErrArgTypeMismatch:       "type mismatch",
		wasmedge.ErrInvalidCoreSort:       "invalid core sort",
		wasmedge.ErrCanonReallocSignature: "canonical option `realloc` uses a core function with an incorrect signature",
	} {
		if got := code.Error(); got == "" || (want != "" && got != want) {
			t.Errorf("ErrCode(%#x).Error() = %q, want %q", uint32(code), got, want)
		}
	}
	// A code that WasmEdge does not name still has a text.
	if got, want := wasmedge.ErrCode(0xfff).String(), "error code 0xfff"; got != want {
		t.Errorf("ErrCode(0xfff).String() = %q, want %q", got, want)
	}
}

// TestZeroVMAndStoreActClosed checks that a zero VM or Store acts as a closed
// one and does not panic. NewVM or NewStore did not make such a value.
func TestZeroVMAndStoreActClosed(t *testing.T) {
	wasmedge.SetLogOff()
	var vm wasmedge.VM
	if err := vm.Close(); err != nil {
		t.Fatalf("Close of a zero VM = %v", err)
	}
	if _, err := vm.Execute("f"); !errors.Is(err, wasmedge.ErrClosed) {
		t.Fatalf("Execute of a zero VM = %v, want ErrClosed", err)
	}
	var store wasmedge.Store
	if err := store.Close(); err != nil {
		t.Fatalf("Close of a zero Store = %v", err)
	}
	exec, err := wasmedge.NewExecutor()
	if err != nil {
		t.Fatal(err)
	}
	defer exec.Close()
	loader, err := wasmedge.NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasmMathModule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	mod, err := wasmedge.NewModule("m")
	if err != nil {
		t.Fatal(err)
	}
	defer mod.Close()
	for name, use := range map[string]func() error{
		"Executor.Instantiate":             func() error { _, err := exec.Instantiate(&store, ast); return err },
		"Executor.Register":                func() error { _, err := exec.Register(&store, ast, "m"); return err },
		"Executor.RegisterImport":          func() error { return exec.RegisterImport(&store, mod) },
		"Executor.RegisterImportWithAlias": func() error { return exec.RegisterImportWithAlias(&store, mod, "a") },
		"NewVM with WithStore": func() error {
			vm, err := wasmedge.NewVM(wasmedge.WithStore(&store))
			if err == nil {
				vm.Close()
			}
			return err
		},
	} {
		if err := use(); !errors.Is(err, wasmedge.ErrClosed) {
			t.Errorf("%s with a zero Store = %v, want ErrClosed", name, err)
		}
	}
}
