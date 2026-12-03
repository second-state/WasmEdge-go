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
	return runDriver(argv, true, false, func(argc C.int, argv **C.char) C.int { return C.WasmEdge_Driver_Compiler(argc, argv) })
}

// RunToolCLI invokes WasmEdge's built-in runtime CLI driver. First, it loads
// the plugins of the default paths, as [LoadPluginsDefaultPaths] does. This
// load waits for the calls that use plugins, such as [NewVM].
//
// While its program runs, the calls that use plugins can also run. But
// [LoadPluginFromPath], LoadPluginsDefaultPaths and [InitWASINN] wait for it
// to return. The calls that come after one of them also wait.
//
// The driver sets the plugin options in argv, such as --nn-preload, when it
// starts. It does not wait for the calls that create modules of those
// plugins.
func RunToolCLI(argv []string) (int, error) {
	return runDriver(argv, false, true, func(argc C.int, argv **C.char) C.int { return C.WasmEdge_Driver_Tool(argc, argv) })
}

// RunUnifiedCLI invokes WasmEdge's unified CLI driver (`wasmedge`). It loads
// plugins and waits for plugin calls as [RunToolCLI] does.
func RunUnifiedCLI(argv []string) (int, error) {
	// Only its compile subcommand links code. Any argument that names this
	// subcommand counts.
	compiles := len(argv) > 1 && slices.Contains(argv[1:], "compile")
	return runDriver(argv, compiles, true, func(argc C.int, argv **C.char) C.int { return C.WasmEdge_Driver_UniTool(argc, argv) })
}

// runDriver runs a CLI driver. The driver can run compiled code, sets the
// log level, and writes to the buffered C stdout. With compiles, the driver
// can also compile and link code. While it compiles and links code, LLVM
// installs signal handlers. The binding replaces these handlers once no
// compilation runs.
func runDriver(argv []string, compiles, loadsPlugins bool, driver func(C.int, **C.char) C.int) (int, error) {
	cargv, err := newCStringArray(argv, "argv")
	if err != nil {
		return -1, err
	}
	defer cargv.free()
	compileGate.RLock()
	defer compileGate.RUnlock()
	defer reapplyLogLevel()
	defer C.wasmedgego_FlushStdout()
	if compiles {
		defer beginCompile()()
	}
	endGuest, err := beginGuestCall(nil, nil)
	if err != nil {
		return -1, err
	}
	defer endGuest()
	// The runtime and unified drivers load the plugins of the default paths
	// when they start. Load these plugins first, so that the driver finds
	// them loaded and changes nothing. After that, the driver only reads the
	// plugin list while its program runs, like every driver that lists the
	// plugins for --version. Other readers can read the list at the same
	// time.
	if loadsPlugins {
		pluginMu.Lock()
		C.WasmEdge_PluginLoadWithDefaultPaths()
		pluginMu.Unlock()
	}
	pluginMu.RLock()
	defer pluginMu.RUnlock()
	return int(driver(C.int(cargv.len()), cargv.ptr())), nil
}
