package wasmedge

import (
	"sync"
	"testing"
	"time"
)

// TestInitWASINNWaitsForPluginModuleCreation checks that InitWASINN waits for
// the calls that create plugin modules. InitWASINN rewrites options of the
// wasi_nn plugin, and the creation of its module reads these options.
func TestInitWASINNWaitsForPluginModuleCreation(t *testing.T) {
	pluginMu.RLock()
	done := make(chan error, 1)
	go func() { done <- InitWASINN("default:GGML:AUTO:model.gguf") }()
	select {
	case err := <-done:
		pluginMu.RUnlock()
		t.Fatalf("InitWASINN returned %v while a module creation held pluginMu", err)
	case <-time.After(100 * time.Millisecond):
	}
	pluginMu.RUnlock()
	if err := <-done; err != nil {
		t.Fatalf("InitWASINN: %v", err)
	}
}

func TestRuntimeDriversWaitForPluginReaders(t *testing.T) {
	for name, run := range map[string]func([]string) (int, error){"tool": RunToolCLI, "unified": RunUnifiedCLI} {
		t.Run(name, func(t *testing.T) {
			pluginMu.RLock()
			done := make(chan struct{})
			var code int
			var err error
			go func() {
				defer close(done)
				code, err = run([]string{"wasmedge", "--version"})
			}()
			select {
			case <-done:
				pluginMu.RUnlock()
				t.Fatal("driver entered native code while a plugin reader held the registry")
			case <-time.After(30 * time.Millisecond):
			}
			pluginMu.RUnlock()
			<-done
			if code != 0 || err != nil {
				t.Fatalf("driver --version = %d, %v", code, err)
			}
		})
	}
}

// TestWaitsForPluginsHoldNoOtherLock checks NewVM and Cleanup while a CLI
// driver holds pluginMu. The driver holds this lock as long as its program
// runs. While NewVM or Cleanup waits for the driver, other calls that do not
// use plugins must not wait too.
func TestWaitsForPluginsHoldNoOtherLock(t *testing.T) {
	for name, call := range map[string]func(*VM, *Store, *Config) error{
		"VM.Cleanup": func(vm *VM, _ *Store, _ *Config) error { return vm.Cleanup() },
		"NewVM": func(_ *VM, store *Store, cfg *Config) error {
			vm, err := NewVM(WithStore(store), WithConfig(cfg))
			if err != nil {
				return err
			}
			return vm.Close()
		},
	} {
		t.Run(name, func(t *testing.T) {
			vm, err := NewVM()
			if err != nil {
				t.Fatal(err)
			}
			defer vm.Close()
			store, err := NewStore()
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			cfg, err := NewConfig()
			if err != nil {
				t.Fatal(err)
			}
			defer cfg.Close()
			exec, err := NewExecutor()
			if err != nil {
				t.Fatal(err)
			}
			defer exec.Close()
			mod, err := NewModule("m")
			if err != nil {
				t.Fatal(err)
			}
			defer mod.Close()

			pluginMu.Lock()
			unlock := sync.OnceFunc(pluginMu.Unlock)
			defer unlock()
			called := make(chan error, 1)
			go func() { called <- call(vm, store, cfg) }()
			// Give the call time to reach its wait for pluginMu.
			time.Sleep(50 * time.Millisecond)
			for other, use := range map[string]func() error{
				"the registration of a module": func() error { return exec.RegisterImport(store, mod) },
				"the deletion of a store": func() error {
					unrelated, err := NewStore()
					if err != nil {
						return err
					}
					return unrelated.Close()
				},
				"a change of the configuration": func() error { return cfg.SetMaxMemoryPages(1) },
			} {
				used := make(chan error, 1)
				go func() { used <- use() }()
				select {
				case err := <-used:
					if err != nil {
						t.Errorf("%s = %v", other, err)
					}
				case <-time.After(5 * time.Second):
					t.Errorf("%s waited for the driver", other)
				}
			}
			select {
			case err := <-called:
				t.Fatalf("%s returned %v while a driver ran", name, err)
			default:
			}
			unlock()
			if err := <-called; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Probe the lock inside the driver call so that locking only the initial
// plugin load cannot satisfy the test. Probe it again when the driver restores
// the log level of the program. If another driver can start before that, it
// loses the level that its own arguments set.
func TestDriverPluginLock(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		compiles, setsPluginOptions bool
	}{
		{"compiler", true, false},
		{"tool", false, true},
		{"unified compile", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := func(when string) {
				if pluginMu.TryLock() {
					pluginMu.Unlock()
					t.Errorf("a plugin writer could enter %s", when)
				}
				reader := pluginMu.TryRLock()
				if reader {
					pluginMu.RUnlock()
				}
				if wantReader := !tc.setsPluginOptions; reader != wantReader {
					t.Errorf("a plugin reader could enter %s = %t, want %t", when, reader, wantReader)
				}
			}
			original := setNativeLogLevel
			defer func() { setNativeLogLevel = original }()
			restored := false
			setNativeLogLevel = func(level int32) {
				restored = true
				probe("before the log level is back")
				original(level)
			}
			code, err := runDriver(nil, tc.compiles, tc.setsPluginOptions, func(*cStringArray) int {
				probe("during the driver call")
				return 0
			})
			if err != nil || code != 0 {
				t.Fatalf("runDriver = %d, %v", code, err)
			}
			if !restored {
				t.Error("the driver did not restore the log level")
			}
		})
	}
}

// TestCreatorsOfPluginModulesFirstCreateTheWASILoggers checks each operation
// that creates modules of plugins. See createWASILoggers.
func TestCreatorsOfPluginModulesFirstCreateTheWASILoggers(t *testing.T) {
	LoadPluginsDefaultPaths()
	plugin, err := FindPlugin("wasi_logging")
	if err != nil {
		t.Fatal(err)
	}
	vm, err := NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	for name, create := range map[string]func() error{
		"NewVM": func() error {
			vm, err := NewVM()
			if err != nil {
				return err
			}
			return vm.Close()
		},
		"Cleanup": vm.Cleanup,
		"CreateModule": func() error {
			mod, err := plugin.CreateModule("wasi:logging/logging")
			if err != nil {
				return err
			}
			return mod.Close()
		},
	} {
		t.Run(name, func(t *testing.T) {
			wasiLoggers = false
			if err := create(); err != nil {
				t.Fatal(err)
			}
			if !wasiLoggers {
				t.Error("the operation did not create the loggers itself")
			}
		})
	}
}
