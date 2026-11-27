package wasmedge

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func uleb(v int) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		if v >>= 7; v != 0 {
			out = append(out, b|0x80)
			continue
		}
		return append(out, b)
	}
}

func wsec(id byte, payload ...byte) []byte {
	return append(append([]byte{id}, uleb(len(payload))...), payload...)
}

func wvec(items ...[]byte) []byte {
	out := uleb(len(items))
	for _, item := range items {
		out = append(out, item...)
	}
	return out
}

func wname(s string) []byte { return append(uleb(len(s)), s...) }

func wfunc(params, results []byte) []byte {
	return append(append([]byte{0x60}, append(uleb(len(params)), params...)...), append(uleb(len(results)), results...)...)
}

// wbody encodes a function body without locals.
func wbody(instrs ...byte) []byte {
	body := append(append([]byte{0x00}, instrs...), 0x0b)
	return append(uleb(len(body)), body...)
}

func wmodule(sections ...[]byte) []byte {
	out := []byte("\x00asm\x01\x00\x00\x00")
	for _, s := range sections {
		out = append(out, s...)
	}
	return out
}

func wimport(field string, desc ...byte) []byte {
	return append(append(wname("env"), wname(field)...), desc...)
}

func TestScanFindsTheWaysOutOfAModule(t *testing.T) {
	const funcref = 0x70
	var (
		voidType    = wfunc(nil, nil)
		i32Type     = wfunc(nil, []byte{0x7f})
		refArgType  = wfunc([]byte{funcref}, nil)
		tableImport = wimport("tab", 0x01, funcref, 0x00, 0x01)
		ownTable    = wsec(4, wvec([]byte{funcref, 0x00, 0x01})...)
		nullRef     = []byte{0xd0, funcref}
	)
	cat := func(parts ...[]byte) []byte {
		var out []byte
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	for name, tc := range map[string]struct {
		wasm    []byte
		stores  bool
		invalid bool // not valid for WasmEdge's default configuration
	}{
		"calls through an imported table": {wasm: wmodule(
			wsec(1, wvec(i32Type)...), wsec(2, wvec(tableImport)...), wsec(3, 1, 0),
			wsec(10, wvec(wbody(0x41, 0x00, 0x11, 0x00, 0x00))...),
		)},
		"sets an imported table": {stores: true, wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(2, wvec(tableImport)...), wsec(3, 1, 0),
			wsec(10, wvec(wbody(cat([]byte{0x41, 0x00}, nullRef, []byte{0x26, 0x00})...))...),
		)},
		"sets its own table": {wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(3, 1, 0), ownTable,
			wsec(10, wvec(wbody(cat([]byte{0x41, 0x00}, nullRef, []byte{0x26, 0x00})...))...),
		)},
		"places an element segment in an imported table": {stores: true, wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(2, wvec(tableImport)...), wsec(3, 1, 0),
			wsec(9, wvec([]byte{0x00, 0x41, 0x00, 0x0b, 0x01, 0x00})...),
			wsec(10, wvec(wbody())...),
		)},
		"declares and keeps passive element segments": {wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(2, wvec(tableImport)...), wsec(3, 1, 0),
			wsec(9, wvec([]byte{0x03, 0x00, 0x01, 0x00}, []byte{0x01, 0x00, 0x01, 0x00})...),
			wsec(10, wvec(wbody(0xd2, 0x00, 0x1a))...),
		)},
		"sets an imported global": {stores: true, wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(2, wvec(wimport("g", 0x03, funcref, 0x01))...), wsec(3, 1, 0),
			wsec(10, wvec(wbody(cat(nullRef, []byte{0x24, 0x00})...))...),
		)},
		"sets its own global": {wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(3, 1, 0),
			wsec(6, wvec(cat([]byte{funcref, 0x01}, nullRef, []byte{0x0b}))...),
			wsec(10, wvec(wbody(cat(nullRef, []byte{0x24, 0x00})...))...),
		)},
		"passes a reference to an imported function": {stores: true, wasm: wmodule(
			wsec(1, wvec(refArgType, voidType)...), wsec(2, wvec(wimport("store", 0x00, 0x00))...), wsec(3, 1, 1),
			wsec(9, wvec([]byte{0x03, 0x00, 0x01, 0x01})...),
			wsec(10, wvec(wbody(0xd2, 0x01, 0x10, 0x00))...),
		)},
		"calls an imported function without reference parameters": {wasm: wmodule(
			wsec(1, wvec(wfunc([]byte{0x7f}, nil), voidType)...), wsec(2, wvec(wimport("log", 0x00, 0x00))...), wsec(3, 1, 1),
			wsec(10, wvec(wbody(0x41, 0x01, 0x10, 0x00))...),
		)},
		"passes a reference through a table": {stores: true, wasm: wmodule(
			wsec(1, wvec(refArgType, voidType)...), wsec(3, 1, 1), ownTable,
			wsec(10, wvec(wbody(cat(nullRef, []byte{0x41, 0x00, 0x11, 0x00, 0x00})...))...),
		)},
		"re-exports an imported table": {stores: true, wasm: wmodule(
			wsec(2, wvec(tableImport)...), wsec(7, wvec(cat(wname("tab"), []byte{0x01, 0x00}))...),
		)},
		"hands on an imported function in its own table": {stores: true, wasm: wmodule(
			wsec(1, wvec(refArgType)...), wsec(2, wvec(wimport("store", 0x00, 0x00))...), ownTable,
			wsec(7, wvec(cat(wname("tab"), []byte{0x01, 0x00}))...),
			wsec(9, wvec([]byte{0x00, 0x41, 0x00, 0x0b, 0x01, 0x00})...),
		)},
		"hands on an imported reference in its own global": {stores: true, wasm: wmodule(
			wsec(2, wvec(wimport("g", 0x03, funcref, 0x00))...),
			wsec(6, wvec([]byte{funcref, 0x00, 0x23, 0x00, 0x0b})...),
			wsec(7, wvec(cat(wname("h"), []byte{0x03, 0x01}))...),
		)},
		"returns a reference that an imported function returns": {stores: true, wasm: wmodule(
			wsec(1, wvec(wfunc(nil, []byte{funcref}))...), wsec(2, wvec(wimport("get", 0x00, 0x00))...), wsec(3, 1, 0),
			wsec(7, wvec(cat(wname("f"), []byte{0x00, 0x01}))...),
			wsec(10, wvec(wbody(0x10, 0x00))...),
		)},
		"exports its own table without importing references": {wasm: wmodule(
			wsec(2, wvec(wimport("n", 0x03, 0x7f, 0x00))...), ownTable,
			wsec(7, wvec(cat(wname("tab"), []byte{0x01, 0x00}))...),
		)},
		"returns its own function without importing references": {wasm: wmodule(
			wsec(1, wvec(wfunc(nil, []byte{funcref}))...), wsec(3, 1, 0),
			wsec(7, wvec(cat(wname("f"), []byte{0x00, 0x00}))...),
			wsec(9, wvec([]byte{0x03, 0x00, 0x01, 0x00})...),
			wsec(10, wvec(wbody(0xd2, 0x00))...),
		)},
		"grows an imported table": {stores: true, wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(2, wvec(tableImport)...), wsec(3, 1, 0),
			wsec(10, wvec(wbody(cat(nullRef, []byte{0x41, 0x01, 0xfc, 0x0f, 0x00, 0x1a})...))...),
		)},
		"fills an imported table": {stores: true, wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(2, wvec(tableImport)...), wsec(3, 1, 0),
			wsec(10, wvec(wbody(cat([]byte{0x41, 0x00}, nullRef, []byte{0x41, 0x01, 0xfc, 0x11, 0x00})...))...),
		)},
		"copies into an imported table": {stores: true, wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(2, wvec(tableImport)...), wsec(3, 1, 0), ownTable,
			wsec(10, wvec(wbody(0x41, 0x00, 0x41, 0x00, 0x41, 0x01, 0xfc, 0x0e, 0x00, 0x01))...),
		)},
		"copies from an imported table": {wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(2, wvec(tableImport)...), wsec(3, 1, 0), ownTable,
			wsec(10, wvec(wbody(0x41, 0x00, 0x41, 0x00, 0x41, 0x01, 0xfc, 0x0e, 0x01, 0x00))...),
		)},
		"initializes an imported table": {stores: true, wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(2, wvec(tableImport)...), wsec(3, 1, 0),
			wsec(9, wvec([]byte{0x01, 0x00, 0x01, 0x00})...),
			wsec(10, wvec(wbody(0x41, 0x00, 0x41, 0x00, 0x41, 0x01, 0xfc, 0x0c, 0x00, 0x00))...),
		)},
		"uses GC instructions": {stores: true, wasm: wmodule(
			wsec(1, wvec([]byte{0x5f, 0x01, 0x7f, 0x00}, voidType)...), wsec(3, 1, 1),
			wsec(10, wvec(wbody(0x41, 0x01, 0xfb, 0x00, 0x00, 0x1a))...),
		)},
		"uses SIMD": {wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(3, 1, 0), wsec(5, wvec([]byte{0x00, 0x01})...),
			wsec(10, wvec(wbody(cat(
				[]byte{0x41, 0x00, 0xfd, 0x00, 0x04, 0x00}, // i32.const 0, v128.load
				[]byte{0xfd, 0x0c}, make([]byte, 16),       // v128.const
				[]byte{0xfd, 0x0d}, make([]byte, 16), // i8x16.shuffle
				[]byte{0xfd, 0x15, 0x00, 0x1a}, // i8x16.extract_lane_s 0, drop
			)...))...),
		)},
		"uses atomics": {invalid: true, wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(3, 1, 0), wsec(5, wvec([]byte{0x03, 0x01, 0x01})...),
			wsec(10, wvec(wbody(0x41, 0x00, 0xfe, 0x10, 0x02, 0x00, 0x1a, 0xfe, 0x03, 0x00))...),
		)},
		"ends early": {stores: true, invalid: true, wasm: wmodule(
			wsec(1, wvec(voidType)...), wsec(3, 1, 0), []byte{10, 0x04, 0x01, 0x02, 0x00, 0x01},
		)},
		"has an unknown section": {stores: true, invalid: true, wasm: wmodule(wsec(14, 0x00))},
	} {
		t.Run(name, func(t *testing.T) {
			if got := storesReferencesOutside(tc.wasm); got != tc.stores {
				t.Errorf("the scan of the binary = %v, want %v", got, tc.stores)
			}
			if tc.invalid {
				return
			}
			loader, err := NewLoader(nil)
			if err != nil {
				t.Fatal(err)
			}
			defer loader.Close()
			ast, err := loader.ParseBytes(tc.wasm)
			if err != nil {
				t.Fatal(err)
			}
			defer ast.Close()
			validator, err := NewValidator(nil)
			if err != nil {
				t.Fatal(err)
			}
			defer validator.Close()
			if err := validator.Validate(ast); err != nil {
				t.Fatal(err)
			}
			aPtr, err := ast.h.acquireRLock()
			if err != nil {
				t.Fatal(err)
			}
			defer ast.h.releaseRLock()
			if got := ast.storesReferencesOutside(aPtr); got != tc.stores {
				t.Errorf("the scan of the serialized module = %v, want %v", got, tc.stores)
			}
		})
	}
}

// TestScanReadsTheBinaryOfAnAOTModule checks the scan of a module that a
// loader in RunModeAOT parses. Such a loader parses AOT code in place of the
// function bodies of the module. The serialization of the module then does
// not have the function bodies. The scan reads the binary that the loader
// parsed instead, or the binary that a native library embeds. This is also
// true for a native library that a relative path names.
func TestScanReadsTheBinaryOfAnAOTModule(t *testing.T) {
	SetLogOff()
	const funcref = 0x70
	module := func(body []byte) []byte {
		return wmodule(
			wsec(1, wvec(wfunc(nil, []byte{0x7f}))...),
			wsec(2, wvec(append(append(wname("P"), wname("tab")...), 0x01, funcref, 0x00, 0x01))...),
			wsec(3, 1, 0),
			wsec(7, wvec(append(wname("run"), 0x00, 0x00))...),
			wsec(10, wvec(body)...),
		)
	}
	modules := map[string]struct {
		wasm   []byte
		stores bool
	}{
		// call_indirect through the imported table only reads it.
		"reader": {module(wbody(0x41, 0x00, 0x11, 0x00, 0x00)), false},
		// table.set writes the imported table.
		"writer": {module(wbody(0x41, 0x00, 0xd0, funcref, 0x26, 0x00, 0x41, 0x00)), true},
	}
	library := map[string]string{"darwin": ".dylib", "windows": ".dll"}[runtime.GOOS]
	if library == "" {
		library = ".so"
	}
	dir := t.TempDir()
	compile := func(wasm []byte, format CompilerOutputFormat, path string) string {
		t.Helper()
		cfg, err := NewConfig(WithCompilerOutputFormat(format))
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		comp, err := NewCompiler(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer comp.Close()
		if err := comp.CompileBytes(wasm, path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg, err := NewConfig(WithRunMode(RunModeAOT))
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	loader, err := NewLoader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	t.Chdir(dir)
	for name, m := range modules {
		native := compile(m.wasm, CompilerOutputNative, filepath.Join(dir, name+library))
		universal := compile(m.wasm, CompilerOutputWasm, filepath.Join(dir, name+".wasm"))
		universalBytes, err := os.ReadFile(universal)
		if err != nil {
			t.Fatal(err)
		}
		relative := "." + string(filepath.Separator) + filepath.Base(native)
		for how, parse := range map[string]func() (*ASTModule, error){
			"ParseFile of a native library":                func() (*ASTModule, error) { return loader.ParseFile(native) },
			"ParseFile of a native library by a bare name": func() (*ASTModule, error) { return loader.ParseFile(filepath.Base(native)) },
			"ParseFile of a native library by ./name":      func() (*ASTModule, error) { return loader.ParseFile(relative) },
			"ParseFile of a universal file":                func() (*ASTModule, error) { return loader.ParseFile(universal) },
			"ParseBytes of a universal file":               func() (*ASTModule, error) { return loader.ParseBytes(universalBytes) },
		} {
			ast, err := parse()
			if err != nil {
				t.Fatalf("%s %s: %v", how, name, err)
			}
			aPtr, err := ast.h.acquireRLock()
			if err != nil {
				t.Fatal(err)
			}
			if wasm, err := serializeAST(aPtr); err == nil && !storesReferencesOutside(wasm) {
				t.Fatalf("%s %s serializes with its function bodies", how, name)
			}
			if got := ast.storesReferencesOutside(aPtr); got != m.stores {
				t.Errorf("%s %s: storesReferencesOutside = %v, want %v", how, name, got, m.stores)
			}
			ast.h.releaseRLock()
			ast.Close()
		}
	}
}

// TestAbsolutePathOfRootedOrDriveRelativePathsOnWindows checks absolutePath
// on Windows for a rooted path without a drive, and for a path with a drive
// but no root. Such a path is relative, but not to the working directory
// alone. Native code resolves it with GetFullPathNameW, as filepath.Abs does.
func TestAbsolutePathOfRootedOrDriveRelativePathsOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows paths")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{`\models\app.wasm`, `/models/app.wasm`, filepath.VolumeName(wd) + `app.wasm`, `app.wasm`} {
		want, err := filepath.Abs(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := absolutePath(path); got != want {
			t.Errorf("absolutePath(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestAOTScanReadsLegacyElementSegments checks the scan of element segments
// in their original encoding. A loader without bulk memory or reference
// types, such as a loader for StandardWasm1, reads this encoding. It reads
// the first u32 of an element segment as the index of a table. It then
// replaces this index with 0.
//
// The scan of the binary that a loader in RunModeAOT parses reads the
// segment in the same way. The scan then finds an active segment in an
// imported table. It ignores what the first u32 means in the bulk memory
// encoding.
func TestAOTScanReadsLegacyElementSegments(t *testing.T) {
	SetLogOff()
	element := []byte{0x09, 0x07, 0x01, 0x00, 0x41, 0x00, 0x0b, 0x01, 0x00}
	if !bytes.Contains(writerModule, element) {
		t.Fatal("the element section of writerModule is not found")
	}
	for _, index := range []byte{1, 2, 3} {
		legacy := bytes.Replace(writerModule, element, append([]byte{0x09, 0x07, 0x01, index}, element[4:]...), 1)
		for _, mode := range []RunMode{RunModeInterpreter, RunModeAOT} {
			cfg, err := NewConfig(WithStandard(StandardWasm1), WithRunMode(mode))
			if err != nil {
				t.Fatal(err)
			}
			loader, err := NewLoader(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ast, err := loader.ParseBytes(legacy)
			if err != nil {
				t.Fatalf("table index %d, %s: %v", index, mode, err)
			}
			aPtr, err := ast.h.acquireRLock()
			if err != nil {
				t.Fatal(err)
			}
			if !ast.storesReferencesOutside(aPtr) {
				t.Errorf("table index %d, %s: the writer counts as storing no references outside", index, mode)
			}
			ast.h.releaseRLock()
			ast.Close()
			loader.Close()
			cfg.Close()
		}
	}
}
