package wasmedge

// #include "shims.h"
import "C"
import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"unsafe"
)

// Loader wraps WasmEdge_LoaderContext to parse and serialize WebAssembly
// modules. It is safe for concurrent use. The loader of a VM also waits for
// [VM.Cleanup], which resets it.
type Loader struct {
	h cHandle[*C.WasmEdge_LoaderContext]
	// aot reports a loader in RunModeAOT. Such a loader parses the AOT code
	// of a module in place of its function bodies. For this reason, the code
	// scan of the module reads the function bodies from the binary that the
	// loader parses.
	aot bool
	// legacyElements reports a loader without bulk memory or reference types.
	// Such a loader reads element segments in their original encoding.
	legacyElements bool
}

// parsing excludes a reset of a VM's loader, which native cleanup runs
// without the lock that serializes native parses.
func (l *Loader) parsing() func() {
	if vm, ok := l.h.currentOwner().(*VM); ok {
		vm.loaderReset.RLock()
		return vm.loaderReset.RUnlock
	}
	return func() {}
}

func deleteLoader(ptr *C.WasmEdge_LoaderContext) {
	C.WasmEdge_LoaderDelete(ptr)
}

// NewLoader creates an owned [*Loader]. Pass nil for the default
// configuration.
func NewLoader(cfg *Config) (*Loader, error) {
	var cfgPtr *C.WasmEdge_ConfigureContext
	if cfg != nil {
		var err error
		cfgPtr, err = cfg.h.acquireRLock()
		if err != nil {
			return nil, err
		}
		defer cfg.h.releaseRLock()
	}
	// Native code copies the configuration. The binding then reads the run
	// mode and the proposals of the configuration. The configuration must not
	// change between the copy and these reads.
	if cfg != nil {
		cfg.mu.RLock()
	}
	ptr := C.WasmEdge_LoaderCreate(cfgPtr)
	aot := cfgPtr != nil && RunMode(C.WasmEdge_ConfigureGetRunMode(cfgPtr)) == RunModeAOT
	legacy := legacyElements(cfgPtr)
	if cfg != nil {
		cfg.mu.RUnlock()
	}
	if ptr == nil {
		return nil, ErrAllocationFailed
	}
	l := &Loader{aot: aot, legacyElements: legacy}
	l.h.initOwned(l, ptr, deleteLoader, nil)
	return l, nil
}

// legacyElements reports whether a loader with the configuration cfg reads
// element segments in their original encoding. A loader does this if its
// configuration does not have bulk memory or reference types. The default
// configuration has both.
func legacyElements(cfg *C.WasmEdge_ConfigureContext) bool {
	return cfg != nil &&
		!bool(C.WasmEdge_ConfigureHasProposal(cfg, C.WasmEdge_Proposal_BulkMemoryOperations)) &&
		!bool(C.WasmEdge_ConfigureHasProposal(cfg, C.WasmEdge_Proposal_ReferenceTypes))
}

// Close releases the native WasmEdge_LoaderContext if l owns it.
func (l *Loader) Close() error {
	if l == nil {
		return nil
	}
	return l.h.closeWith(deleteLoader)
}

// ParseFile loads and parses a WebAssembly module from path into an owned
// [*ASTModule]. A native AOT library loads only in [RunModeAOT]. See
// [CompilerOutputNative].
func (l *Loader) ParseFile(path string) (*ASTModule, error) {
	ptr, err := l.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer l.h.releaseRLock()
	if l.aot || l.legacyElements {
		// Native code opens the absolute path. For this reason, the scan
		// reads that file, even if the working directory changes meanwhile.
		path = absolutePath(path)
		// Parse the binary that the code scan of the module reads.
		wasm, err := readWasmFile(path)
		if err != nil {
			return nil, err
		}
		if wasm != nil {
			return l.parseBytes(ptr, wasm, true)
		}
	}
	cpath, err := newCheckedCString(path, "path")
	if err != nil {
		return nil, err
	}
	defer C.free(unsafe.Pointer(cpath))
	defer l.parsing()()

	var astPtr *C.WasmEdge_ASTModuleContext
	res := C.WasmEdge_LoaderParseFromFile(ptr, &astPtr, cpath)
	if err := checkResult(res); err != nil {
		return nil, noteNativeLibrary(err, path)
	}
	ast := newOwnedASTModule(astPtr)
	if l.aot {
		ast.keepAOTSource(embeddedWasm(cpath), l.legacyElements)
	}
	return ast, nil
}

// openRegularFile opens the file at path to read it, if it is a regular
// file. Like native code, it opens only regular files. The reason is that an
// open can act on a device or a FIFO. For example, the open can arm a
// watchdog or complete the open of a writer. openRegularFile does not wait
// for a writer of a FIFO that replaced the file meanwhile.
func openRegularFile(path string) (*os.File, int64) {
	before, err := os.Stat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, 0
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, 0
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		f.Close()
		return nil, 0
	}
	return f, info.Size()
}

// readWasmFile returns the content of the file at path, if the file is
// regular and starts with the magic of a WebAssembly binary. If not, it
// returns nil. It does not read other files, which native code rejects. The
// reason is that a device such as /dev/zero has no end, and a FIFO waits for
// a writer.
func readWasmFile(path string) ([]byte, error) {
	f, size := openRegularFile(path)
	if f == nil {
		return nil, nil
	}
	defer f.Close()
	return readSizedWasm(f, size)
}

func readSizedWasm(f io.Reader, size int64) ([]byte, error) {
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "\x00asm" {
		return nil, nil
	}
	if size > min(int64(math.MaxUint32), int64(math.MaxInt)) {
		return nil, fmt.Errorf("%w: Wasm file exceeds the maximum byte slice length", ErrInvalidArgument)
	}
	if size < int64(len(magic)) {
		return nil, fmt.Errorf("%w: Wasm file size changed during read", ErrReadError)
	}
	wasm := make([]byte, int(size))
	copy(wasm, magic[:])
	if _, err := io.ReadFull(f, wasm[len(magic):]); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrReadError, err)
	}
	// Do not accept a truncated prefix of a file that grows. Do not read such
	// a file to EOF.
	if _, err := io.ReadFull(f, magic[:1]); err != io.EOF {
		return nil, fmt.Errorf("%w: Wasm file size changed during read", ErrReadError)
	}
	return wasm, nil
}

// noteNativeLibrary adds a note to err, an error from a load of the file at
// path. It adds the note only if err is ErrMalformedMagic and the file is a
// native AOT library. The note says that a native AOT library loads only in
// RunModeAOT. The reason is that WasmEdge writes the cause of the error only
// to its log.
func noteNativeLibrary(err error, path string) error {
	if !errors.Is(err, ErrMalformedMagic) {
		return err
	}
	f, _ := openRegularFile(path)
	if f == nil {
		return err
	}
	defer f.Close()
	var magic [4]byte
	if _, readErr := io.ReadFull(f, magic[:]); readErr != nil || !nativeLibraryMagic(magic) {
		return err
	}
	return fmt.Errorf("%w: %s is a native AOT library, which loads only in RunModeAOT", err, path)
}

// nativeLibraryMagic reports whether magic starts an ELF, Mach-O, or PE file,
// as the AOT compiler of WasmEdge writes for CompilerOutputNative.
func nativeLibraryMagic(magic [4]byte) bool {
	switch magic {
	case [4]byte{0x7f, 'E', 'L', 'F'},
		[4]byte{0xcf, 0xfa, 0xed, 0xfe}, [4]byte{0xce, 0xfa, 0xed, 0xfe},
		[4]byte{0xfe, 0xed, 0xfa, 0xcf}, [4]byte{0xfe, 0xed, 0xfa, 0xce}:
		return true
	}
	return magic[0] == 'M' && magic[1] == 'Z'
}

// absolutePath makes path absolute as the C API of WasmEdge does, with
// std::filesystem::absolute. On Windows, std::filesystem::absolute resolves a
// rooted path, such as \x, or a path with a drive, such as C:x, as
// GetFullPathNameW does. The Go function filepath.Abs calls GetFullPathNameW.
// On other systems, std::filesystem::absolute joins a relative path to the
// working directory and does not clean the result. If a ".." follows a
// symbolic link, a cleaned path can name another file.
func absolutePath(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	if runtime.GOOS == "windows" {
		if abs, err := filepath.Abs(path); err == nil {
			return abs
		}
		return path
	}
	wd, err := os.Getwd()
	if err != nil {
		return path
	}
	if !os.IsPathSeparator(wd[len(wd)-1]) {
		wd += string(filepath.Separator)
	}
	return wd + path
}

// embeddedWasm returns a copy of the WebAssembly binary that the AOT compiler
// embeds in a native library. It takes the binary from the library at cpath,
// which the process already loaded to parse it. If it cannot get the binary,
// it returns nil.
func embeddedWasm(cpath *C.char) []byte {
	var size C.uint32_t
	var library unsafe.Pointer
	code := C.wasmedgego_EmbeddedWasm(cpath, &size, &library)
	if code == nil {
		return nil
	}
	defer C.wasmedgego_ReleaseLibrary(library)
	if uint64(size) > uint64(math.MaxInt) {
		return nil
	}
	return slices.Clone(unsafe.Slice((*byte)(unsafe.Pointer(code)), int(size)))
}

// ParseBytes loads and parses a WebAssembly binary slice into an owned
// [*ASTModule].
func (l *Loader) ParseBytes(wasm []byte) (*ASTModule, error) {
	ptr, err := l.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer l.h.releaseRLock()
	return l.parseBytes(ptr, wasm, false)
}

func (l *Loader) parseBytes(ptr *C.WasmEdge_LoaderContext, wasm []byte, owned bool) (*ASTModule, error) {
	// The scan of an AOT module and Serialize read its binary after native
	// code parsed it. Parse a copy that only the AST keeps, so that they read
	// what native code parsed. This is also true for a buffer that changes
	// meanwhile, such as a shared mapping of a file that another process
	// writes.
	if (l.aot || l.legacyElements) && !owned {
		wasm = slices.Clone(wasm)
	}
	cbuf, clen, err := goBytesPtrAndLen(wasm)
	if err != nil {
		return nil, err
	}
	defer l.parsing()()

	var astPtr *C.WasmEdge_ASTModuleContext
	res := C.wasmedgego_LoaderParseFromBytes(ptr, &astPtr, cbuf, clen)
	runtime.KeepAlive(wasm)
	if err := checkResult(res); err != nil {
		return nil, err
	}
	ast := newOwnedASTModule(astPtr)
	if l.aot {
		ast.keepAOTSource(wasm, l.legacyElements)
	} else if l.legacyElements {
		// Native serialization can change the meaning of legacy element
		// segments. Scan the bytes the loader actually read instead.
		ast.storesOnce.Do(func() { ast.stores = storesReferencesOutsideAs(wasm, true) })
	}
	return ast, nil
}

// Serialize encodes an [*ASTModule] back into the WebAssembly binary format.
// For an AST that a loader parsed in [RunModeAOT], Serialize returns a copy of
// the original Wasm. If a native library did not expose these bytes, it
// returns [errors.ErrUnsupported].
func (l *Loader) Serialize(ast *ASTModule) ([]byte, error) {
	if ast == nil {
		return nil, fmt.Errorf("%w: nil ASTModule", ErrInvalidArgument)
	}
	ptr, err := l.h.acquireRLock()
	if err != nil {
		return nil, err
	}
	defer l.h.releaseRLock()

	astPtr, releaseAST, err := ast.read()
	if err != nil {
		return nil, err
	}
	defer releaseAST()

	if ast.aot {
		if ast.aotSource == nil {
			return nil, fmt.Errorf("%w: original Wasm unavailable for AOT module", errors.ErrUnsupported)
		}
		return slices.Clone(ast.aotSource), nil
	}
	var cbytes C.WasmEdge_Bytes
	res := C.WasmEdge_LoaderSerializeASTModule(ptr, astPtr, &cbytes)
	if err := checkResult(res); err != nil {
		return nil, err
	}
	defer C.WasmEdge_BytesDelete(cbytes)

	if cbytes.Length == 0 || cbytes.Buf == nil {
		return []byte{}, nil
	}
	if uint64(cbytes.Length) > uint64(math.MaxInt) {
		return nil, fmt.Errorf("%w: serialized module length exceeds Go int", ErrInvalidArgument)
	}
	return slices.Clone(unsafe.Slice((*byte)(unsafe.Pointer(cbytes.Buf)), int(cbytes.Length))), nil
}
