package wasmedge

import (
	"os"
	"path/filepath"
	"runtime"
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

// spinModule returns a module that exports _start. _start decrements an i64
// from 10^8 to 0, which takes about a second in the interpreter.
func spinModule() []byte {
	section := func(id byte, payload ...byte) []byte {
		return append([]byte{id, byte(len(payload))}, payload...)
	}
	body := []byte{
		1, 1, 0x7e, // one i64 local
		0x42, 0x80, 0xc2, 0xd7, 0x2f, 0x21, 0x00, // local 0 = 10^8
		0x02, 0x40, 0x03, 0x40, // block loop
		0x20, 0x00, 0x50, 0x0d, 0x01, // br_if 1 (local 0 == 0)
		0x20, 0x00, 0x42, 0x01, 0x7d, 0x21, 0x00, // local 0 -= 1
		0x0c, 0x00, 0x0b, 0x0b, // br 0, end, end
		0x0b, // end
	}
	wasm := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	wasm = append(wasm, section(1, 1, 0x60, 0, 0)...)                                   // type 0: () -> ()
	wasm = append(wasm, section(3, 1, 0)...)                                            // function 0: type 0
	wasm = append(wasm, section(7, 1, 6, '_', 's', 't', 'a', 'r', 't', 0, 0)...)        // export _start
	wasm = append(wasm, section(10, append([]byte{1, byte(len(body))}, body...)...)...) // code
	return wasm
}

// TestPluginReadersDoNotWaitForARunningDriver checks that the plugin readers
// do not wait for the program of a runtime driver. A runtime driver loads
// plugins when it starts, and then runs its program. The plugin readers,
// such as NewVM and PluginNames, wait for the load, but not for the program.
func TestPluginReadersDoNotWaitForARunningDriver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spin.wasm")
	if err := os.WriteFile(path, spinModule(), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if code, err := RunToolCLI([]string{"wasmedge", path}); code != 0 || err != nil {
			t.Errorf("RunToolCLI = %d, %v", code, err)
		}
	}()
	// Wait until the driver holds the plugin lock.
	for pluginMu.TryLock() {
		pluginMu.Unlock()
		select {
		case <-done:
			t.Fatal("the driver ended before it took the plugin lock")
		default:
		}
		runtime.Gosched()
	}
	PluginNames()
	select {
	case <-done:
		t.Error("PluginNames waited for the program of the driver")
	default:
	}
	<-done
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
