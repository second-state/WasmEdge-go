package wasmedge

import (
	"errors"
	"math"
	"strings"
	"testing"
)

func TestReadSizedWasmChecksFileBounds(t *testing.T) {
	const module = "\x00asm\x01\x00\x00\x00"
	const size = int64(len(module))
	for _, tc := range []struct {
		name string
		size int64
		want error
	}{
		{"too large", math.MaxUint32 + 1, ErrInvalidArgument},
		{"grew", size - 1, ErrReadError},
		{"shrank", size + 1, ErrReadError},
		{"complete", size, nil},
	} {
		wasm, err := readSizedWasm(strings.NewReader(module), tc.size)
		if !errors.Is(err, tc.want) || (err == nil && string(wasm) != module) {
			t.Errorf("%s = %x, %v", tc.name, wasm, err)
		}
	}
}

func TestSerializeRequiresTheOriginalWasmForAnAOTModule(t *testing.T) {
	loader, err := NewLoader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wmodule())
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	// A loaded native library can be inaccessible by its original path.
	ast.keepAOTSource(nil, false)
	if b, err := loader.Serialize(ast); b != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Serialize without source = %x, %v", b, err)
	}
}
