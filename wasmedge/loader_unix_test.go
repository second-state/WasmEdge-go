//go:build !windows

package wasmedge_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/second-state/WasmEdge-go/wasmedge"
)

// TestAOTLoaderReadsOnlyRegularFiles checks that a Loader in RunModeAOT
// reads a file to parse before native code does, but only a regular file.
// The reason is that a device such as /dev/zero has no end, and a FIFO waits
// for a writer. Native code rejects both. A closed loader reads nothing.
func TestAOTLoaderReadsOnlyRegularFiles(t *testing.T) {
	wasmedge.SetLogOff()
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeAOT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	loader, err := wasmedge.NewLoader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	parse := func() error {
		parsed := make(chan error, 1)
		go func() {
			ast, err := loader.ParseFile(fifo)
			if ast != nil {
				ast.Close()
			}
			parsed <- err
		}()
		select {
		case err := <-parsed:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("ParseFile of a FIFO waits for a writer")
			return nil
		}
	}
	if err := parse(); err == nil {
		t.Error("ParseFile of a FIFO succeeded")
	}
	if err := loader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := parse(); !errors.Is(err, wasmedge.ErrClosed) {
		t.Errorf("ParseFile on a closed loader = %v, want ErrClosed", err)
	}
}

// TestAOTLoaderOpensNoFIFO checks that a Loader in RunModeAOT, like native
// code, opens only regular files. If the loader opens a FIFO, it completes
// the open of a writer that waits for a reader. If the loader then closes
// the FIFO, it ends the pipe of the writer.
func TestAOTLoaderOpensNoFIFO(t *testing.T) {
	wasmedge.SetLogOff()
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	opened := make(chan *os.File, 1)
	go func() {
		f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
		}
		opened <- f
	}()
	cfg, err := wasmedge.NewConfig(wasmedge.WithRunMode(wasmedge.RunModeAOT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	loader, err := wasmedge.NewLoader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	// Let the writer wait for a reader first.
	time.Sleep(50 * time.Millisecond)
	if ast, err := loader.ParseFile(fifo); err == nil {
		ast.Close()
		t.Error("ParseFile of a FIFO succeeded")
	}
	select {
	case f := <-opened:
		f.Close()
		t.Fatal("ParseFile opened the FIFO")
	case <-time.After(100 * time.Millisecond):
	}
	// Release the writer.
	r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if f := <-opened; f != nil {
		f.Close()
	}
}
