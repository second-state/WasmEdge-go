// Package wasmfixtures builds small WebAssembly modules in the binary format.
// The modules follow the WebAssembly specification. The self-contained
// examples in ./examples use these modules, so the examples need no guest
// toolchain and no other repository.
package wasmfixtures

import "bytes"

func appendULEB(dst []byte, v uint32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func appendSLEB(dst []byte, v int32) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		done := (v == 0 && b&0x40 == 0) || (v == -1 && b&0x40 != 0)
		if !done {
			b |= 0x80
		}
		dst = append(dst, b)
		if done {
			return dst
		}
	}
}

func encodeName(s string) []byte {
	var b []byte
	b = appendULEB(b, uint32(len(s)))
	return append(b, s...)
}

func encodeSection(id byte, payload []byte) []byte {
	var b []byte
	b = append(b, id)
	b = appendULEB(b, uint32(len(payload)))
	return append(b, payload...)
}

func encodeVec(items [][]byte) []byte {
	var b []byte
	b = appendULEB(b, uint32(len(items)))
	for _, it := range items {
		b = append(b, it...)
	}
	return b
}

func encodeFuncType(params, results []byte) []byte {
	var b []byte
	b = append(b, 0x60)
	b = appendULEB(b, uint32(len(params)))
	b = append(b, params...)
	b = appendULEB(b, uint32(len(results)))
	return append(b, results...)
}

func encodeCodeBody(locals []byte, instrs ...byte) []byte {
	var body []byte
	if len(locals) == 0 {
		body = append(body, 0x00)
	} else {
		body = append(body, locals...)
	}
	body = append(body, instrs...)
	body = append(body, 0x0b)
	var out []byte
	out = appendULEB(out, uint32(len(body)))
	return append(out, body...)
}

func assemble(sections ...[]byte) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00})
	for _, sec := range sections {
		if len(sec) > 0 {
			buf.Write(sec)
		}
	}
	return buf.Bytes()
}

const (
	valI32       = 0x7f
	valI64       = 0x7e
	valExternRef = 0x6f
)

// Fibonacci returns a WebAssembly module that exports
// `(func "fib" (param i32) (result i32))`.
func Fibonacci() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{valI32}, []byte{valI32}),
	}))
	funcs := encodeSection(3, []byte{1, 0})
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("fib"), 0x00, 0),
	}))
	codes := encodeSection(10, encodeVec([][]byte{
		encodeCodeBody(
			[]byte{0x01, 0x03, valI32}, // 3 i32 locals: a(1), b(2), tmp(3)
			0x41, 0x00, 0x21, 0x01,     // a = 0
			0x41, 0x01, 0x21, 0x02, // b = 1
			0x02, 0x40, // block
			0x03, 0x40, // loop
			0x20, 0x00, 0x41, 0x00, 0x4c, 0x0d, 0x01, // br_if 1 (n <= 0)
			0x20, 0x01, 0x20, 0x02, 0x6a, 0x21, 0x03, // tmp = a + b
			0x20, 0x02, 0x21, 0x01, // a = b
			0x20, 0x03, 0x21, 0x02, // b = tmp
			0x20, 0x00, 0x41, 0x01, 0x6b, 0x21, 0x00, // n = n - 1
			0x0c, 0x00, // br 0
			0x0b, 0x0b, // end loop, end block
			0x20, 0x01, // return a
		),
	}))
	return assemble(types, funcs, exports, codes)
}

// HostTaxCalculator returns a module that imports the host functions
// `("env", "tax_rate_bps") () -> i32` and
// `("env", "record_audit") (i32) -> ()`. The module exports
// `(func "compute_total" (param $amount i32) (result i32))`.
func HostTaxCalculator() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType(nil, []byte{valI32}),
		encodeFuncType([]byte{valI32}, nil),
		encodeFuncType([]byte{valI32}, []byte{valI32}),
	}))
	var imp0, imp1 []byte
	imp0 = append(imp0, encodeName("env")...)
	imp0 = append(imp0, encodeName("tax_rate_bps")...)
	imp0 = append(imp0, 0x00, 0x00)

	imp1 = append(imp1, encodeName("env")...)
	imp1 = append(imp1, encodeName("record_audit")...)
	imp1 = append(imp1, 0x00, 0x01)

	imports := encodeSection(2, encodeVec([][]byte{imp0, imp1}))
	funcs := encodeSection(3, []byte{1, 2})
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("compute_total"), 0x00, 2),
	}))

	var instrs []byte
	// total = amount + (amount * tax_rate_bps()) / 10000
	instrs = append(instrs, 0x20, 0x00)             // local.get 0 (amount)
	instrs = append(instrs, 0x20, 0x00, 0x10, 0x00) // amount, call tax_rate_bps
	instrs = append(instrs, 0x6c)                   // i32.mul
	instrs = append(instrs, 0x41)                   // i32.const 10000
	instrs = appendSLEB(instrs, 10000)
	instrs = append(instrs, 0x6d, 0x6a) // i32.div_s, i32.add
	instrs = append(instrs, 0x22, 0x01) // local.tee 1 (total)
	instrs = append(instrs, 0x10, 0x01) // call record_audit(total)
	instrs = append(instrs, 0x20, 0x01) // local.get 1 (return total)

	codes := encodeSection(10, encodeVec([][]byte{
		encodeCodeBody([]byte{0x01, 0x01, valI32}, instrs...),
	}))
	return assemble(types, imports, funcs, exports, codes)
}

// LinearMemoryXOR returns a module that exports `(memory "memory" 1)`. The
// module also exports
// `(func "xor_inplace" (param $ptr i32) (param $len i32) (param $key i32) (result i32))`.
// This function XORs `memory[ptr..ptr+len]` in place with the byte `$key`.
func LinearMemoryXOR() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{valI32, valI32, valI32}, []byte{valI32}),
	}))
	funcs := encodeSection(3, []byte{1, 0})
	mems := encodeSection(5, encodeVec([][]byte{{0x00, 1}}))
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("memory"), 0x02, 0),
		append(encodeName("xor_inplace"), 0x00, 0),
	}))
	codes := encodeSection(10, encodeVec([][]byte{
		encodeCodeBody(
			[]byte{0x01, 0x01, valI32}, // local 3: i
			0x41, 0x00, 0x21, 0x03,     // i = 0
			0x02, 0x40,
			0x03, 0x40,
			0x20, 0x03, 0x20, 0x01, 0x4f, 0x0d, 0x01, // if i >= len break
			0x20, 0x00, 0x20, 0x03, 0x6a, // addr = ptr + i
			0x20, 0x00, 0x20, 0x03, 0x6a, 0x2d, 0x00, 0x00, // i32.load8_u [ptr+i]
			0x20, 0x02, 0x73, // ^ key
			0x3a, 0x00, 0x00, // i32.store8
			0x20, 0x03, 0x41, 0x01, 0x6a, 0x21, 0x03, // i++
			0x0c, 0x00,
			0x0b, 0x0b,
			0x20, 0x01, // return len
		),
	}))
	return assemble(types, funcs, mems, exports, codes)
}

// ExternRefPipeline returns a module that imports the host function
// `("env", "deposit") (externref, i64) -> i64`. The module exports
// `(func "apply_bonus" (param externref i64 i64) (result i64))`.
func ExternRefPipeline() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{valExternRef, valI64}, []byte{valI64}),
		encodeFuncType([]byte{valExternRef, valI64, valI64}, []byte{valI64}),
	}))
	var imp []byte
	imp = append(imp, encodeName("env")...)
	imp = append(imp, encodeName("deposit")...)
	imp = append(imp, 0x00, 0x00)
	imports := encodeSection(2, encodeVec([][]byte{imp}))

	funcs := encodeSection(3, []byte{1, 1})
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("apply_bonus"), 0x00, 1),
	}))
	codes := encodeSection(10, encodeVec([][]byte{
		encodeCodeBody(nil, 0x20, 0x00, 0x20, 0x01, 0x20, 0x02, 0x7c, 0x10, 0x00),
	}))
	return assemble(types, imports, funcs, exports, codes)
}

// WASIGreeter returns a WASI guest module that exports `"memory"`, `"_start"`,
// and `"argc"`. `_start` writes a hello banner to stdout through `fd_write`,
// and exits with code 0.
func WASIGreeter() []byte {
	const banner = "Hello from WASI on WasmEdge 0.18.1!\n"
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{valI32, valI32, valI32, valI32}, []byte{valI32}), // fd_write
		encodeFuncType([]byte{valI32, valI32}, []byte{valI32}),                 // args_sizes_get
		encodeFuncType([]byte{valI32}, nil),                                    // proc_exit
		encodeFuncType(nil, nil),                                               // _start
		encodeFuncType(nil, []byte{valI32}),                                    // argc
	}))
	mkImp := func(name string, typeIdx byte) []byte {
		var b []byte
		b = append(b, encodeName("wasi_snapshot_preview1")...)
		b = append(b, encodeName(name)...)
		return append(b, 0x00, typeIdx)
	}
	imports := encodeSection(2, encodeVec([][]byte{
		mkImp("fd_write", 0),
		mkImp("args_sizes_get", 1),
		mkImp("proc_exit", 2),
	}))
	funcs := encodeSection(3, []byte{2, 3, 4})
	mems := encodeSection(5, encodeVec([][]byte{{0x00, 1}}))
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("memory"), 0x02, 0),
		append(encodeName("_start"), 0x00, 3),
		append(encodeName("argc"), 0x00, 4),
	}))

	// Put the banner in a data segment at offset 64.
	var dataSeg []byte
	dataSeg = append(dataSeg, 0x00, 0x41)
	dataSeg = appendSLEB(dataSeg, 64)
	dataSeg = append(dataSeg, 0x0b)
	dataSeg = appendULEB(dataSeg, uint32(len(banner)))
	dataSeg = append(dataSeg, banner...)
	datas := encodeSection(11, encodeVec([][]byte{dataSeg}))

	var startBody []byte
	// mem[0] = 64, mem[4] = len(banner)
	startBody = append(startBody, 0x41, 0x00, 0x41)
	startBody = appendSLEB(startBody, 64)
	startBody = append(startBody, 0x36, 0x02, 0x00)
	startBody = append(startBody, 0x41, 0x04, 0x41)
	startBody = appendSLEB(startBody, int32(len(banner)))
	startBody = append(startBody, 0x36, 0x02, 0x00)
	// fd_write(1, 0, 1, 8)
	startBody = append(startBody, 0x41, 0x01, 0x41, 0x00, 0x41, 0x01, 0x41, 0x08, 0x10, 0x00, 0x1a)
	// proc_exit(0)
	startBody = append(startBody, 0x41, 0x00, 0x10, 0x02)

	codes := encodeSection(10, encodeVec([][]byte{
		encodeCodeBody(nil, startBody...),
		encodeCodeBody(nil, 0x41, 16, 0x41, 20, 0x10, 0x01, 0x1a, 0x41, 16, 0x28, 0x02, 0x00),
	}))
	return assemble(types, imports, funcs, mems, exports, codes, datas)
}

// SharedAtomicCounter returns a module that needs the threads proposal. The
// module imports the shared memory `("env", "memory")` (min=1, max=2,
// shared=true). The module exports
// `(func "atomic_add_n" (param $addr i32) (param $iters i32) (param $delta i32) (result i32))`.
func SharedAtomicCounter() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{valI32, valI32, valI32}, []byte{valI32}),
	}))
	var memImp []byte
	memImp = append(memImp, encodeName("env")...)
	memImp = append(memImp, encodeName("memory")...)
	memImp = append(memImp, 0x02, 0x03, 1, 2) // kind=memory(0x02), flags=shared+max(0x03), min=1, max=2
	imports := encodeSection(2, encodeVec([][]byte{memImp}))

	funcs := encodeSection(3, []byte{1, 0})
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("atomic_add_n"), 0x00, 0),
	}))
	codes := encodeSection(10, encodeVec([][]byte{
		encodeCodeBody(
			nil,
			0x02, 0x40,
			0x03, 0x40,
			0x20, 0x01, 0x45, 0x0d, 0x01, // if iters == 0 break
			0x20, 0x00, 0x20, 0x02, 0xfe, 0x1e, 0x02, 0x00, 0x1a, // drop(i32.atomic.rmw.add(addr, delta))
			0x20, 0x01, 0x41, 0x01, 0x6b, 0x21, 0x01, // iters--
			0x0c, 0x00,
			0x0b, 0x0b,
			0x20, 0x00, 0xfe, 0x10, 0x02, 0x00, // return i32.atomic.load(addr)
		),
	}))
	return assemble(types, imports, funcs, exports, codes)
}

// SpinLoop returns a module that exports
// `(func "spin" (param i64) (result i64))`. The examples use it to show
// context cancellation and cost limits.
func SpinLoop() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{valI64}, []byte{valI64}),
	}))
	funcs := encodeSection(3, []byte{1, 0})
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("spin"), 0x00, 0),
	}))
	codes := encodeSection(10, encodeVec([][]byte{
		encodeCodeBody(
			nil,
			0x02, 0x40,
			0x03, 0x40,
			0x20, 0x00, 0x50, 0x0d, 0x01,
			0x20, 0x00, 0x42, 0x01, 0x7d, 0x21, 0x00,
			0x0c, 0x00,
			0x0b, 0x0b,
			0x20, 0x00,
		),
	}))
	return assemble(types, funcs, exports, codes)
}
