package wasmedge

import (
	"errors"
	"testing"
)

// TestExternRefIDsNeverEqualGuestPayloads checks that no Go id equals the
// payload of an externref that guest code made. This is also true in a
// process that made as many ExternRefs as the value of the payload.
//
// Guest code can make an externref of any of its own references with
// extern.convert_any. For an i31, the payload is its value with bit 31 set.
// For a struct, the payload is its address. Native code returns such a
// reference like a host externref, so a Go id must not equal its payload.
func TestExternRefIDsNeverEqualGuestPayloads(t *testing.T) {
	SetLogOff()
	const externref = 0x6f
	wasm := wmodule(
		wsec(1, wvec(
			[]byte{0x5f, 0x01, 0x7f, 0x00}, // (struct (field i32))
			wfunc([]byte{0x7f}, []byte{externref}),
			wfunc(nil, []byte{externref}),
		)...),
		wsec(3, wvec([]byte{1}, []byte{2})...),
		wsec(7, wvec(append(wname("i31_ext"), 0x00, 0x00), append(wname("struct_ext"), 0x00, 0x01))...),
		wsec(10, wvec(
			wbody(0x20, 0x00, 0xfb, 0x1c, 0xfb, 0x1b),       // ref.i31, extern.convert_any
			wbody(0x41, 0x07, 0xfb, 0x00, 0x00, 0xfb, 0x1b), // struct.new 0 (i32.const 7), extern.convert_any
		)...),
	)
	vm, err := NewVM()
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	if err := vm.LoadBytes(wasm); err != nil {
		t.Fatal(err)
	}
	if err := vm.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := vm.Instantiate(); err != nil {
		t.Fatal(err)
	}
	var payloads []Value
	for _, n := range []int32{0, 7, 0x7fffffff} {
		got, err := vm.Execute("i31_ext", I32(n))
		if err != nil {
			t.Fatal(err)
		}
		payloads = append(payloads, got[0])
	}
	got, err := vm.Execute("struct_ext")
	if err != nil {
		t.Fatal(err)
	}
	payloads = append(payloads, got[0])
	externRefMu.Lock()
	next := externRefNext
	externRefMu.Unlock()
	defer func() {
		externRefMu.Lock()
		externRefNext = max(next, externRefNext)
		externRefMu.Unlock()
	}()
	for _, payload := range payloads {
		// Move to the ids of a process that made as many ExternRefs as the
		// value of the payload.
		externRefMu.Lock()
		externRefNext = uintptr(payload.objectPointer())
		externRefMu.Unlock()
		ref := NewExternRef("another value")
		if v, ok, err := payload.ExternRef(); v != nil || ok || !errors.Is(err, ErrClosed) {
			t.Errorf("ExternRef of the guest payload %#x = %v, %v, %v", payload.objectPointer(), v, ok, err)
		}
		ref.Close()
	}
}

// TestValTypeStringsOfReferenceTypes checks that ValType.String writes
// reference types as the text format does, with their nullability and heap
// type.
func TestValTypeStringsOfReferenceTypes(t *testing.T) {
	SetLogOff()
	params := []struct {
		code []byte
		want string
	}{
		{[]byte{0x7f}, "i32"},
		{[]byte{0x7b}, "v128"},
		{[]byte{0x70}, "funcref"},
		{[]byte{0x6f}, "externref"},
		{[]byte{0x6e}, "anyref"},
		{[]byte{0x6d}, "eqref"},
		{[]byte{0x6c}, "i31ref"},
		{[]byte{0x6b}, "structref"},
		{[]byte{0x6a}, "arrayref"},
		{[]byte{0x71}, "nullref"},
		{[]byte{0x73}, "nullfuncref"},
		{[]byte{0x72}, "nullexternref"},
		{[]byte{0x69}, "exnref"},
		{[]byte{0x74}, "nullexnref"},
		{[]byte{0x64, 0x70}, "(ref func)"},
		{[]byte{0x64, 0x6f}, "(ref extern)"},
		{[]byte{0x64, 0x71}, "(ref none)"},
		{[]byte{0x64, 0x73}, "(ref nofunc)"},
		{[]byte{0x63, 0xab, 0x02}, "(ref null 299)"},
		{[]byte{0x64, 0x01}, "(ref 1)"},
	}
	// Types 0 to 299 are (func). Type 300 takes the parameters above, and
	// m.f imports a function of it.
	types := []byte{0xad, 0x02} // 301
	for range 300 {
		types = append(types, 0x60, 0x00, 0x00)
	}
	types = append(types, 0x60, byte(len(params)))
	for _, p := range params {
		types = append(types, p.code...)
	}
	types = append(types, 0x00)
	section := func(id byte, payload []byte) []byte {
		return append(append([]byte{id}, uleb(len(payload))...), payload...)
	}
	wasm := append([]byte("\x00asm\x01\x00\x00\x00"), section(1, types)...)
	wasm = append(wasm, section(2, []byte{0x01, 0x01, 'm', 0x01, 'f', 0x00, 0xac, 0x02})...)
	cfg, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	for _, p := range []Proposal{ProposalGC, ProposalExceptionHandling} {
		if err := cfg.AddProposal(p); err != nil {
			t.Fatal(err)
		}
	}
	loader, err := NewLoader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer loader.Close()
	ast, err := loader.ParseBytes(wasm)
	if err != nil {
		t.Fatal(err)
	}
	defer ast.Close()
	imports, err := ast.Imports()
	if err != nil || len(imports) != 1 {
		t.Fatalf("Imports = %v, %v", imports, err)
	}
	ft, err := imports[0].FunctionType()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ft.Params()
	if err != nil || len(got) != len(params) {
		t.Fatalf("Params = %v, %v", got, err)
	}
	for i, p := range params {
		if s := got[i].String(); s != p.want {
			t.Errorf("String of % x = %q, want %q", p.code, s, p.want)
		}
	}
}
