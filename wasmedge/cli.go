package wasmedge

// #include "shims.h"
import "C"
import "slices"

// RunCompilerCLI invokes WasmEdge's built-in `wasmedge compile` CLI driver.
// Like the other drivers, it sets the log level from its arguments. After it
// returns, the log level that the program set applies again. It lists the
// plugins for --version, so [LoadPluginFromPath], [LoadPluginsDefaultPaths]
// and [InitWASINN] wait for it to return.
func RunCompilerCLI(argv []string) (int, error) {
	return runDriver(argv, true, false, func(args *cStringArray) int {
		return int(C.WasmEdge_Driver_Compiler(C.int(args.len()), args.ptr()))
	})
}

// RunToolCLI invokes WasmEdge's built-in runtime CLI driver. The driver loads
// plugins from the default paths and sets plugin options such as --nn-preload.
// Until it returns, other CLI drivers and calls that load or list plugins,
// configure WASI-NN, or create plugin modules wait. This includes [NewVM],
// [VM.Cleanup], and [Plugin.CreateModule]. While a Cleanup waits, the calls of
// its VM and the registrations in its store also wait.
func RunToolCLI(argv []string) (int, error) {
	return runDriver(argv, false, true, func(args *cStringArray) int {
		return int(C.WasmEdge_Driver_Tool(C.int(args.len()), args.ptr()))
	})
}

// RunUnifiedCLI invokes WasmEdge's unified CLI driver (`wasmedge`). It loads
// plugins and waits for plugin calls as [RunToolCLI] does.
func RunUnifiedCLI(argv []string) (int, error) {
	// Only its compile subcommand links code. Any argument that names this
	// subcommand counts.
	compiles := len(argv) > 1 && slices.Contains(argv[1:], "compile")
	return runDriver(argv, compiles, true, func(args *cStringArray) int {
		return int(C.WasmEdge_Driver_UniTool(C.int(args.len()), args.ptr()))
	})
}

// runDriver runs a CLI driver. The driver can run compiled code, sets the
// log level, and writes to the buffered C stdout. With compiles, the driver
// can also compile and link code. While it compiles and links code, LLVM
// installs signal handlers. The binding replaces these handlers once no
// compilation runs.
func runDriver(argv []string, compiles, setsPluginOptions bool, driver func(*cStringArray) int) (int, error) {
	cargv, err := newCStringArray(argv, "argv")
	if err != nil {
		return -1, err
	}
	defer cargv.free()
	defer C.wasmedgego_FlushStdout()
	// The runtime and unified drivers load plugins and write shared options
	// during argument parsing. The C API parses and runs in one call.
	// The compiler driver only reads the plugin list for --version.
	if setsPluginOptions {
		pluginMu.Lock()
		defer pluginMu.Unlock()
	} else {
		pluginMu.RLock()
		defer pluginMu.RUnlock()
	}
	// Restore the log level before the next driver can take the lock and set
	// its own level.
	defer reapplyLogLevel()
	// Do not count the driver while it waits for pluginMu. The program of
	// another driver can hold this lock for a long time. Until the counts are
	// zero, the binding does not restore the signal handlers that native code
	// replaced.
	if compiles {
		defer beginCompile()()
	}
	endGuest, err := beginGuestCall(nil, nil)
	if err != nil {
		return -1, err
	}
	defer endGuest()
	return driver(cargv), nil
}
