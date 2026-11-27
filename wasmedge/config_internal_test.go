package wasmedge

import (
	"testing"
	"time"
)

// TestConfigChangesWaitForTheConstructorsThatCopyTheConfig checks that a
// change of a Config waits for the constructors that copy it. Native code
// copies a Config when it creates a VM or an executor. The binding tracks
// settings, such as the run mode, that it reads around the copy. If a change
// occurs between the read and the copy, the binding and native code disagree.
func TestConfigChangesWaitForTheConstructorsThatCopyTheConfig(t *testing.T) {
	SetLogOff()
	cfg, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	cfg.mu.RLock()
	changed := make(chan error, 1)
	go func() { changed <- cfg.SetRunMode(RunModeLazyJIT) }()
	select {
	case err := <-changed:
		cfg.mu.RUnlock()
		t.Fatalf("SetRunMode returned %v while a constructor read the Config", err)
	case <-time.After(100 * time.Millisecond):
	}
	cfg.mu.RUnlock()
	if err := <-changed; err != nil {
		t.Fatal(err)
	}

	for name, create := range map[string]func() error{
		"NewVM": func() error {
			vm, err := NewVM(WithConfig(cfg))
			if err == nil {
				vm.Close()
			}
			return err
		},
		"NewExecutor": func() error {
			exec, err := NewExecutor(WithExecutorConfig(cfg))
			if err == nil {
				exec.Close()
			}
			return err
		},
		"NewLoader": func() error {
			loader, err := NewLoader(cfg)
			if err == nil {
				loader.Close()
			}
			return err
		},
		"NewCompiler": func() error {
			compiler, err := NewCompiler(cfg)
			if err == nil {
				compiler.Close()
			}
			return err
		},
		"NewValidator": func() error {
			validator, err := NewValidator(cfg)
			if err == nil {
				validator.Close()
			}
			return err
		},
	} {
		cfg.mu.Lock()
		created := make(chan error, 1)
		go func() { created <- create() }()
		select {
		case err := <-created:
			cfg.mu.Unlock()
			t.Fatalf("%s returned %v while a change held the Config", name, err)
		case <-time.After(100 * time.Millisecond):
		}
		cfg.mu.Unlock()
		if err := <-created; err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
