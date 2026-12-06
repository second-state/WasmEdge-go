package wasmedge

// #include "shims.h"
import "C"
import (
	"runtime"
	"sync"
	"unsafe"
)

// pluginMu orders the calls that load plugins against some native calls.
// Native code adds a plugin to its list under its own lock. But these native
// calls walk the list without that lock:
//   - the call that lists the plugins
//   - the creation of a VM, which registers the modules of the plugins
//   - the cleanup of a VM, which also registers these modules
//
// InitWASINN and the runtime and unified CLI drivers also hold the write
// lock when setting plugin options. NewVM, VM.Cleanup, and Plugin.CreateModule
// hold the read lock while their native constructors read these options.
//
// A CLI driver holds the lock as long as its program runs. For this reason,
// do not wait for pluginMu while you hold a lock that calls without plugins
// need, such as storeNameStorage. Host callbacks can load plugins, so do not
// wait for guest code while you hold pluginMu.
var pluginMu sync.RWMutex

// These variables tell if the loggers of the wasi_logging plugin exist.
var (
	wasiLoggersMu sync.Mutex
	wasiLoggers   bool
)

// createWASILoggers creates the loggers of the wasi_logging plugin, if the
// process loaded this plugin. A caller that creates modules of plugins calls
// it first, while it holds pluginMu.
//
// In WasmEdge 0.19.0, the constructor of the plugin's module creates these
// loggers if they do not exist. No lock protects the check and the creation.
// If two threads create the first modules at the same time, the process ends.
// The loggers stay when the module goes.
func createWASILoggers() {
	wasiLoggersMu.Lock()
	defer wasiLoggersMu.Unlock()
	if !wasiLoggers {
		wasiLoggers = bool(C.wasmedgego_CreateWASILoggers())
	}
}

// Plugin wraps a globally loaded WasmEdge_PluginContext.
type Plugin struct {
	ptr *C.WasmEdge_PluginContext
}

// LoadPluginsDefaultPaths loads WasmEdge plugins from the standard search
// paths. These paths include WASMEDGE_PLUGIN_PATH.
func LoadPluginsDefaultPaths() {
	pluginMu.Lock()
	defer pluginMu.Unlock()
	C.WasmEdge_PluginLoadWithDefaultPaths()
}

// LoadPluginFromPath loads a plugin library file or directory at path.
func LoadPluginFromPath(path string) error {
	cpath, err := newCheckedCString(path, "path")
	if err != nil {
		return err
	}
	defer C.free(unsafe.Pointer(cpath))
	pluginMu.Lock()
	defer pluginMu.Unlock()
	C.WasmEdge_PluginLoadFromPath(cpath)
	return nil
}

// PluginNames returns the names of all currently loaded WasmEdge plugins.
func PluginNames() []string {
	pluginMu.RLock()
	defer pluginMu.RUnlock()
	n := C.WasmEdge_PluginListPluginsLength()
	return collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
		return C.WasmEdge_PluginListPlugins(buf, l)
	})
}

// FindPlugin finds a loaded [*Plugin] by name or returns [ErrNotFound].
func FindPlugin(name string) (*Plugin, error) {
	cname, cnameLen, err := goStringPtrAndLen(name)
	if err != nil {
		return nil, err
	}
	ptr := C.wasmedgego_PluginFind(cname, cnameLen)
	runtime.KeepAlive(name)
	if ptr == nil {
		return nil, ErrNotFound
	}
	return &Plugin{ptr: ptr}, nil
}

// InitWASINN configures WASI-NN model preloads. Call it after you load the
// wasi_nn plugin and before you instantiate its module.
func InitWASINN(preloads ...string) error {
	cpre, err := newCStringArray(preloads, "preloads")
	if err != nil {
		return err
	}
	defer cpre.free()
	pluginMu.Lock()
	defer pluginMu.Unlock()
	C.WasmEdge_PluginInitWASINN(cpre.ptr(), cpre.len())
	return nil
}

// Name returns the plugin's registered name.
func (p *Plugin) Name() string {
	if p == nil || p.ptr == nil {
		return ""
	}
	return fromWasmEdgeString(C.WasmEdge_PluginGetPluginName(p.ptr))
}

// ModuleNames lists all host module templates that the plugin provides.
func (p *Plugin) ModuleNames() []string {
	if p == nil || p.ptr == nil {
		return nil
	}
	n := C.WasmEdge_PluginListModuleLength(p.ptr)
	return collectStrings(n, func(buf *C.WasmEdge_String, l C.uint32_t) C.uint32_t {
		return C.WasmEdge_PluginListModule(p.ptr, buf, l)
	})
}

// CreateModule instantiates an owned [*Module] from the plugin by module name.
func (p *Plugin) CreateModule(modName string) (*Module, error) {
	if p == nil || p.ptr == nil {
		return nil, ErrClosed
	}
	cname, cnameLen, err := goStringPtrAndLen(modName)
	if err != nil {
		return nil, err
	}
	pluginMu.RLock()
	createWASILoggers()
	mPtr := C.wasmedgego_PluginCreateModule(p.ptr, cname, cnameLen)
	pluginMu.RUnlock()
	runtime.KeepAlive(modName)
	if mPtr == nil {
		return nil, ErrNotFound
	}
	m := newOwnedModule(mPtr)
	m.host = true
	return m, nil
}
