package wasmedge_test

import "bytes"

// The functions of this file encode minimal WebAssembly binaries. With these
// functions, the tests need no external fixtures.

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
	b = append(b, results...)
	return b
}

func encodeCodeBody(locals []byte, instrs ...byte) []byte {
	var body []byte
	if len(locals) == 0 {
		body = append(body, 0x00)
	} else {
		body = append(body, locals...)
	}
	body = append(body, instrs...)
	body = append(body, 0x0b) // end
	var out []byte
	out = appendULEB(out, uint32(len(body)))
	return append(out, body...)
}

func assembleModule(sections ...[]byte) []byte {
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
	wtI32       = 0x7f
	wtI64       = 0x7e
	wtF32       = 0x7d
	wtF64       = 0x7c
	wtV128      = 0x7b
	wtFuncRef   = 0x70
	wtExternRef = 0x6f
)

// wasmMathModule builds a module that exports these functions:
//   - "add": (i32, i32) -> i32
//   - "divmod": (i32, i32) -> (i32, i32)
//   - "spin": (i64) -> i64
func wasmMathModule() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{wtI32, wtI32}, []byte{wtI32}),
		encodeFuncType([]byte{wtI32, wtI32}, []byte{wtI32, wtI32}),
		encodeFuncType([]byte{wtI64}, []byte{wtI64}),
	}))
	funcs := encodeSection(3, []byte{3, 0, 1, 2})
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("add"), 0x00, 0),
		append(encodeName("divmod"), 0x00, 1),
		append(encodeName("spin"), 0x00, 2),
	}))
	codes := encodeSection(10, encodeVec([][]byte{
		// add: local.get 0, local.get 1, i32.add
		encodeCodeBody(nil, 0x20, 0x00, 0x20, 0x01, 0x6a),
		// divmod: local.get 0, local.get 1, i32.div_s, local.get 0,
		// local.get 1, i32.rem_s
		encodeCodeBody(nil, 0x20, 0x00, 0x20, 0x01, 0x6d, 0x20, 0x00, 0x20, 0x01, 0x6f),
		// spin: loop until n == 0
		encodeCodeBody(nil,
			0x02, 0x40, // block
			0x03, 0x40, // loop
			0x20, 0x00, // local.get 0
			0x50,       // i64.eqz
			0x0d, 0x01, // br_if 1
			0x20, 0x00, // local.get 0
			0x42, 0x01, // i64.const 1
			0x7d,       // i64.sub
			0x21, 0x00, // local.set 0
			0x0c, 0x00, // br 0
			0x0b,       // end loop
			0x0b,       // end block
			0x20, 0x00, // local.get 0
		),
	}))
	return assembleModule(types, funcs, exports, codes)
}

// wasmHostBridgeModule builds a module that:
//   - imports ("env", "host_op"): (i32, i32) -> i32 (func 0)
//   - defines table 0: funcref min=2 max=4, and exports it as "tbl"
//   - defines memory 0: min=1 max=4, and exports it as "memory"
//   - defines global 0: mut i32 = 10, and exports it as "counter"
//   - defines global 1: const i32 = 42, and exports it as "version"
//   - exports func "call_host" (func 1): (i32, i32) -> i32, which calls
//     host_op(a, b)
//   - exports func "bump_counter" (func 2): (i32) -> i32, which adds delta to
//     counter and returns counter
func wasmHostBridgeModule() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{wtI32, wtI32}, []byte{wtI32}),
		encodeFuncType([]byte{wtI32}, []byte{wtI32}),
	}))
	var imp []byte
	imp = append(imp, encodeName("env")...)
	imp = append(imp, encodeName("host_op")...)
	imp = append(imp, 0x00, 0x00) // func type 0
	imports := encodeSection(2, encodeVec([][]byte{imp}))

	funcs := encodeSection(3, []byte{2, 0, 1})
	tables := encodeSection(4, encodeVec([][]byte{
		{wtFuncRef, 0x01, 2, 4},
	}))
	mems := encodeSection(5, encodeVec([][]byte{
		{0x01, 1, 4},
	}))
	globals := encodeSection(6, encodeVec([][]byte{
		{wtI32, 0x01, 0x41, 10, 0x0b}, // mut i32 = 10
		{wtI32, 0x00, 0x41, 42, 0x0b}, // const i32 = 42
	}))
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("call_host"), 0x00, 1),
		append(encodeName("bump_counter"), 0x00, 2),
		append(encodeName("tbl"), 0x01, 0),
		append(encodeName("memory"), 0x02, 0),
		append(encodeName("counter"), 0x03, 0),
		append(encodeName("version"), 0x03, 1),
	}))
	codes := encodeSection(10, encodeVec([][]byte{
		// call_host: local.get 0, local.get 1, call 0
		encodeCodeBody(nil, 0x20, 0x00, 0x20, 0x01, 0x10, 0x00),
		// bump_counter: global.get 0, local.get 0, i32.add, global.set 0,
		// global.get 0
		encodeCodeBody(nil, 0x23, 0x00, 0x20, 0x00, 0x6a, 0x24, 0x00, 0x23, 0x00),
	}))
	return assembleModule(types, imports, funcs, tables, mems, globals, exports, codes)
}

// wasmRefAndSIMDModule builds a module that exports these functions:
//   - "echo_extern": (externref) -> externref
//   - "is_null_extern": (externref) -> i32
//   - "echo_v128": (v128) -> v128
func wasmRefAndSIMDModule() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{wtExternRef}, []byte{wtExternRef}),
		encodeFuncType([]byte{wtExternRef}, []byte{wtI32}),
		encodeFuncType([]byte{wtV128}, []byte{wtV128}),
	}))
	funcs := encodeSection(3, []byte{3, 0, 1, 2})
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("echo_extern"), 0x00, 0),
		append(encodeName("is_null_extern"), 0x00, 1),
		append(encodeName("echo_v128"), 0x00, 2),
	}))
	codes := encodeSection(10, encodeVec([][]byte{
		encodeCodeBody(nil, 0x20, 0x00),
		encodeCodeBody(nil, 0x20, 0x00, 0xd1), // ref.is_null
		encodeCodeBody(nil, 0x20, 0x00),
	}))
	return assembleModule(types, funcs, exports, codes)
}

// wasmWASIModule builds a WASI module that imports these functions:
//   - ("wasi_snapshot_preview1", "args_sizes_get"): (i32, i32) -> i32
//     (func 0)
//   - ("wasi_snapshot_preview1", "proc_exit"): (i32) -> () (func 1)
//
// The module exports these items:
//   - memory "memory" (1 page)
//   - "argc": () -> i32 (calls args_sizes_get(0, 4) and loads i32 at 0)
//   - "exit_with": (i32) -> () (calls proc_exit)
func wasmWASIModule() []byte {
	types := encodeSection(1, encodeVec([][]byte{
		encodeFuncType([]byte{wtI32, wtI32}, []byte{wtI32}),
		encodeFuncType([]byte{wtI32}, nil),
		encodeFuncType(nil, []byte{wtI32}),
	}))
	var imp0, imp1 []byte
	imp0 = append(imp0, encodeName("wasi_snapshot_preview1")...)
	imp0 = append(imp0, encodeName("args_sizes_get")...)
	imp0 = append(imp0, 0x00, 0x00)

	imp1 = append(imp1, encodeName("wasi_snapshot_preview1")...)
	imp1 = append(imp1, encodeName("proc_exit")...)
	imp1 = append(imp1, 0x00, 0x01)

	imports := encodeSection(2, encodeVec([][]byte{imp0, imp1}))
	funcs := encodeSection(3, []byte{2, 2, 1})
	mems := encodeSection(5, encodeVec([][]byte{{0x00, 1}}))
	exports := encodeSection(7, encodeVec([][]byte{
		append(encodeName("memory"), 0x02, 0),
		append(encodeName("argc"), 0x00, 2),
		append(encodeName("exit_with"), 0x00, 3),
	}))
	codes := encodeSection(10, encodeVec([][]byte{
		// argc: i32.const 0, i32.const 4, call 0, drop, i32.const 0,
		// i32.load align=2 offset=0
		encodeCodeBody(nil,
			0x41, 0x00,
			0x41, 0x04,
			0x10, 0x00,
			0x1a,
			0x41, 0x00,
			0x28, 0x02, 0x00,
		),
		// exit_with: local.get 0, call 1
		encodeCodeBody(nil, 0x20, 0x00, 0x10, 0x01),
	}))
	return assembleModule(types, imports, funcs, mems, exports, codes)
}

// wasmWASIFdModule imports wasi_snapshot_preview1 fd_close: (i32) -> i32 and
// fd_renumber: (i32, i32) -> i32. It exports two functions, "close" and
// "renumber", that call them.
func wasmWASIFdModule() []byte {
	imp0 := append(encodeName("wasi_snapshot_preview1"), encodeName("fd_close")...)
	imp0 = append(imp0, 0x00, 0x00)
	imp1 := append(encodeName("wasi_snapshot_preview1"), encodeName("fd_renumber")...)
	imp1 = append(imp1, 0x00, 0x01)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			encodeFuncType([]byte{wtI32}, []byte{wtI32}),
			encodeFuncType([]byte{wtI32, wtI32}, []byte{wtI32}),
		})),
		encodeSection(2, encodeVec([][]byte{imp0, imp1})),
		encodeSection(3, []byte{2, 0, 1}),
		encodeSection(5, encodeVec([][]byte{{0x00, 1}})),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("close"), 0x00, 2),
			append(encodeName("renumber"), 0x00, 3),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x20, 0x00, 0x10, 0x00),             // local.get 0, call 0
			encodeCodeBody(nil, 0x20, 0x00, 0x20, 0x01, 0x10, 0x01), // local.get 0, local.get 1, call 1
		})),
	)
}

// wasmTrapStartModule traps with unreachable in its start function.
func wasmTrapStartModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(8, []byte{0}),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x00)})), // unreachable
	)
}

// wasmNestedTrapStartModule has a start function that calls another function,
// which traps.
func wasmNestedTrapStartModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(3, []byte{2, 0, 0}),
		encodeSection(8, []byte{1}),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x00),       // unreachable
			encodeCodeBody(nil, 0x10, 0x00), // call 0
		})),
	)
}

// wasmStartModule calls the host's env.start from its start function.
func wasmStartModule() []byte {
	imp := append(encodeName("env"), encodeName("start")...)
	imp = append(imp, 0x00, 0x00)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("run"), 0x00, 1)})),
		encodeSection(8, []byte{1}),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x10, 0x00)})),
	)
}

// wasmTableModule exports an empty funcref table "tab" of size 1.
func wasmTableModule() []byte {
	return assembleModule(
		encodeSection(4, encodeVec([][]byte{{wtFuncRef, 0x00, 1}})),
		encodeSection(7, encodeVec([][]byte{append(encodeName("tab"), 0x01, 0)})),
	)
}

// wasmGrowTableModule exports "grow": (i32) -> i32, which grows a table of
// funcrefs with nulls, and the table as "tab". If imported is true, the module
// imports the table "T" "tab". If not, it defines a table with one element.
func wasmGrowTableModule(imported bool) []byte {
	var imports, tables []byte
	if imported {
		imp := append(encodeName("T"), encodeName("tab")...)
		imports = encodeSection(2, encodeVec([][]byte{append(imp, 0x01, wtFuncRef, 0x00, 1)}))
	} else {
		tables = encodeSection(4, encodeVec([][]byte{{wtFuncRef, 0x00, 1}}))
	}
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType([]byte{wtI32}, []byte{wtI32})})),
		imports,
		encodeSection(3, []byte{1, 0}),
		tables,
		encodeSection(7, encodeVec([][]byte{append(encodeName("grow"), 0x00, 0), append(encodeName("tab"), 0x01, 0)})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0xd0, wtFuncRef, 0x20, 0x00, 0xfc, 0x0f, 0x00)})), // table.grow
	)
}

// wasmTableWriterModule imports table "T"."tab" and stores its own function
// "seven", which returns 7, in slot 0.
func wasmTableWriterModule() []byte {
	imp := append(encodeName("T"), encodeName("tab")...)
	imp = append(imp, 0x01, wtFuncRef, 0x00, 1)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtI32})})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("seven"), 0x00, 0)})),
		encodeSection(9, encodeVec([][]byte{{0x00, 0x41, 0x00, 0x0b, 1, 0}})), // (elem (i32.const 0) func 0)
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil, 0x41, 7)})),
	)
}

// wasmTagModule exports tag "t" whose payload is one i32.
func wasmTagModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType([]byte{wtI32}, nil)})),
		encodeSection(13, encodeVec([][]byte{{0x00, 0x00}})), // (tag (param i32))
		encodeSection(7, encodeVec([][]byte{append(encodeName("t"), 0x04, 0)})),
	)
}

// wasmBadTagImportModule imports tag "m"."t" with type index 5, which does not
// exist. Only validation rejects it.
func wasmBadTagImportModule() []byte {
	imp := append(encodeName("m"), encodeName("t")...)
	imp = append(imp, 0x04, 0x00, 0x05)
	return assembleModule(encodeSection(2, encodeVec([][]byte{imp})))
}

// wasmLoopingStartModule has a start function that loops forever and exports
// an empty "run".
func wasmLoopingStartModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(3, []byte{2, 0, 0}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("run"), 0x00, 1)})),
		encodeSection(8, []byte{0}),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x03, 0x40, 0x0c, 0x00, 0x0b), // loop br 0 end
			encodeCodeBody(nil),
		})),
	)
}

// wasmTypedTablesModule exports these items:
//   - function "f"
//   - table "funcs", a non-nullable "(ref func)" table with the initial
//     value f
//   - table "typed", a nullable table of the concrete function type 0
func wasmTypedTablesModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(4, encodeVec([][]byte{
			{0x40, 0x00, 0x64, wtFuncRef, 0x00, 1, 0xd2, 0x00, 0x0b}, // (table 1 (ref func) (ref.func 0))
			{0x63, 0x00, 0x00, 1}, // (table 1 (ref null 0))
		})),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("f"), 0x00, 0),
			append(encodeName("funcs"), 0x01, 0),
			append(encodeName("typed"), 0x01, 1),
		})),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil)})),
	)
}

// wasmRefSlotsModule builds a module with struct type 0 (one i32 field) and
// function type 1 (() -> ()). It exports:
//   - "null": () -> (ref null 0), a null
//   - "make": () -> (ref null 0), a new struct
//   - "func": () -> funcref, a reference to "fill"
//   - "fill": () -> (), which puts a new struct in the table of (ref null 0),
//     and a reference to "fill" in the table of (ref null 1)
//   - one table with one null for each of the types (ref null 0),
//     (ref null 1), structref, anyref, funcref, and externref. The name of
//     each table is its type.
func wasmRefSlotsModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			{0x5f, 0x01, wtI32, 0x00},      // (struct (field i32))
			encodeFuncType(nil, nil),       // () -> ()
			{0x60, 0x00, 0x01, 0x63, 0x00}, // () -> (ref null 0)
			encodeFuncType(nil, []byte{wtFuncRef}),
		})),
		encodeSection(3, []byte{4, 2, 2, 3, 1}),
		encodeSection(4, encodeVec([][]byte{
			{0x63, 0x00, 0x00, 1},
			{0x63, 0x01, 0x00, 1},
			{0x6b, 0x00, 1},
			{0x6e, 0x00, 1},
			{wtFuncRef, 0x00, 1},
			{wtExternRef, 0x00, 1},
		})),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("null"), 0x00, 0),
			append(encodeName("make"), 0x00, 1),
			append(encodeName("func"), 0x00, 2),
			append(encodeName("fill"), 0x00, 3),
			append(encodeName("(ref null 0)"), 0x01, 0),
			append(encodeName("(ref null 1)"), 0x01, 1),
			append(encodeName("structref"), 0x01, 2),
			append(encodeName("anyref"), 0x01, 3),
			append(encodeName("funcref"), 0x01, 4),
			append(encodeName("externref"), 0x01, 5),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0xd0, 0x00),       // ref.null 0
			encodeCodeBody(nil, 0xfb, 0x01, 0x00), // struct.new_default 0
			encodeCodeBody(nil, 0xd2, 0x03),       // ref.func 3
			// i32.const 0, struct.new_default 0, table.set 0,
			// i32.const 0, ref.func 3, table.set 1
			encodeCodeBody(nil, 0x41, 0x00, 0xfb, 0x01, 0x00, 0x26, 0x00, 0x41, 0x00, 0xd2, 0x03, 0x26, 0x01),
		})),
	)
}

// wasmFuncRefModule exports a function that returns a reference to the
// guest's answer function.
func wasmFuncRefModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtFuncRef}), encodeFuncType(nil, []byte{wtI32}), encodeFuncType([]byte{wtFuncRef}, []byte{wtFuncRef})})),
		encodeSection(3, []byte{3, 0, 1, 2}),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("get_ref"), 0x00, 0),
			append(encodeName("answer"), 0x00, 1),
			append(encodeName("echo_ref"), 0x00, 2),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0xd2, 1), // ref.func answer
			encodeCodeBody(nil, 0x41, 42),
			encodeCodeBody(nil, 0x20, 0x00),
		})),
	)
}

// wasmHostLoopModule exports "run", which calls the host's env.h forever.
func wasmHostLoopModule() []byte {
	imp := append(encodeName("env"), encodeName("h")...)
	imp = append(imp, 0x00, 0x00)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("run"), 0x00, 1)})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x03, 0x40, 0x10, 0x00, 0x0c, 0x00, 0x0b), // loop call 0 br 0 end
		})),
	)
}

// wasmHostCallModule exports "run", which calls the host's env.h once.
func wasmHostCallModule() []byte {
	imp := append(encodeName("env"), encodeName("h")...)
	imp = append(imp, 0x00, 0x00)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("run"), 0x00, 1)})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x10, 0x00), // call 0
		})),
	)
}

// wasmHostLoopStartModule calls the host's env.h forever from its start
// function and exports an empty "run".
func wasmHostLoopStartModule() []byte {
	imp := append(encodeName("env"), encodeName("h")...)
	imp = append(imp, 0x00, 0x00)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, nil)})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{2, 0, 0}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("run"), 0x00, 2)})),
		encodeSection(8, []byte{1}),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x03, 0x40, 0x10, 0x00, 0x0c, 0x00, 0x0b), // loop call 0 br 0 end
			encodeCodeBody(nil),
		})),
	)
}

// wasmAddsModule has n functions (i32, i32) -> i32 whose bodies chain k adds.
func wasmAddsModule(n, k int) []byte {
	types := encodeSection(1, encodeVec([][]byte{encodeFuncType([]byte{wtI32, wtI32}, []byte{wtI32})}))
	funcs := appendULEB(nil, uint32(n))
	bodies := make([][]byte, n)
	for i := range bodies {
		funcs = append(funcs, 0)
		instrs := []byte{0x20, 0x00}
		for range k {
			instrs = append(instrs, 0x20, 0x01, 0x6a)
		}
		bodies[i] = encodeCodeBody(nil, instrs...)
	}
	return assembleModule(types, encodeSection(3, funcs), encodeSection(10, encodeVec(bodies)))
}

// wasmInvalidModule fails validation: () -> i32 with an empty body.
func wasmInvalidModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtI32})})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(10, encodeVec([][]byte{encodeCodeBody(nil)})),
	)
}

// wasmGCModule builds a module with struct type 0 (one i32 field) that exports:
//   - "make": () -> (ref null struct), a new struct that holds 7
//   - "take": (ref null struct) -> i32, ref.is_null of its argument
//   - "get": (ref null 0) -> i32, the field of its argument
//   - table "tab" of (ref null struct), size 1
//   - mutable global "g" of (ref null 0), a new struct that holds 7
func wasmGCModule() []byte {
	newStruct := []byte{0x41, 0x07, 0xfb, 0x00, 0x00} // i32.const 7, struct.new 0
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			{0x5f, 0x01, wtI32, 0x00},             // (struct (field i32))
			{0x60, 0x00, 0x01, 0x63, 0x6b},        // () -> (ref null struct)
			{0x60, 0x01, 0x63, 0x6b, 0x01, wtI32}, // (ref null struct) -> i32
			{0x60, 0x01, 0x63, 0x00, 0x01, wtI32}, // (ref null 0) -> i32
		})),
		encodeSection(3, []byte{3, 1, 2, 3}),
		encodeSection(4, encodeVec([][]byte{{0x63, 0x6b, 0x00, 1}})),
		encodeSection(6, encodeVec([][]byte{append([]byte{0x63, 0x00, 0x01}, append(newStruct, 0x0b)...)})),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("make"), 0x00, 0),
			append(encodeName("take"), 0x00, 1),
			append(encodeName("get"), 0x00, 2),
			append(encodeName("tab"), 0x01, 0),
			append(encodeName("g"), 0x03, 0),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, newStruct...),
			encodeCodeBody(nil, 0x20, 0x00, 0xd1),                   // local.get 0, ref.is_null
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x02, 0x00, 0x00), // local.get 0, struct.get 0 0
		})),
	)
}

// wasmTypedReferenceModule builds a module with struct type 0 (one i32 field),
// struct type 1 (one i64 field), and function type 2 (() -> i32). It exports:
//   - "seven": () -> i32, which returns 7
//   - "make": () -> (ref 0), a new struct that holds 42
//   - "make_other": () -> (ref 1), a new struct that holds 1
//   - "func": () -> (ref 2), a reference to "seven"
//   - "get": (ref 0) -> i32, the field of its argument
//   - "call": (ref null 2) -> i32, the result of its argument
func wasmTypedReferenceModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			{0x5f, 0x01, wtI32, 0x00},             // (struct (field i32))
			{0x5f, 0x01, wtI64, 0x00},             // (struct (field i64))
			{0x60, 0x00, 0x01, wtI32},             // () -> i32
			{0x60, 0x00, 0x01, 0x64, 0x00},        // () -> (ref 0)
			{0x60, 0x00, 0x01, 0x64, 0x01},        // () -> (ref 1)
			{0x60, 0x00, 0x01, 0x64, 0x02},        // () -> (ref 2)
			{0x60, 0x01, 0x64, 0x00, 0x01, wtI32}, // (ref 0) -> i32
			{0x60, 0x01, 0x63, 0x02, 0x01, wtI32}, // (ref null 2) -> i32
		})),
		encodeSection(3, []byte{6, 2, 3, 4, 5, 6, 7}),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("seven"), 0x00, 0),
			append(encodeName("make"), 0x00, 1),
			append(encodeName("make_other"), 0x00, 2),
			append(encodeName("func"), 0x00, 3),
			append(encodeName("get"), 0x00, 4),
			append(encodeName("call"), 0x00, 5),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x41, 0x07),                         // i32.const 7
			encodeCodeBody(nil, 0x41, 0x2a, 0xfb, 0x00, 0x00),       // i32.const 42, struct.new 0
			encodeCodeBody(nil, 0x42, 0x01, 0xfb, 0x00, 0x01),       // i64.const 1, struct.new 1
			encodeCodeBody(nil, 0xd2, 0x00),                         // ref.func 0
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x02, 0x00, 0x00), // local.get 0, struct.get 0 0
			encodeCodeBody(nil, 0x20, 0x00, 0x14, 0x02),             // local.get 0, call_ref 2
		})),
	)
}

// wasmGCCallbackModule imports env.h: (ref null struct) -> i32 and exports:
//   - "take": (ref null struct) -> i32, ref.is_null of its argument
//   - "run": () -> i32, the result of env.h for a new struct that holds 7
//   - "get": (ref null 0) -> i32, the field of its argument
func wasmGCCallbackModule() []byte {
	imp := append(encodeName("env"), encodeName("h")...)
	imp = append(imp, 0x00, 1)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			{0x5f, 0x01, wtI32, 0x00},             // (struct (field i32))
			{0x60, 0x01, 0x63, 0x6b, 0x01, wtI32}, // (ref null struct) -> i32
			{0x60, 0x00, 0x01, wtI32},             // () -> i32
			{0x60, 0x01, 0x63, 0x00, 0x01, wtI32}, // (ref null 0) -> i32
		})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{3, 1, 2, 3}),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("take"), 0x00, 1),
			append(encodeName("run"), 0x00, 2),
			append(encodeName("get"), 0x00, 3),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x20, 0x00, 0xd1),                         // local.get 0, ref.is_null
			encodeCodeBody(nil, 0x41, 0x07, 0xfb, 0x00, 0x00, 0x10, 0x00), // i32.const 7, struct.new 0, call 0
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x02, 0x00, 0x00),       // local.get 0, struct.get 0 0
		})),
	)
}

// wasmGCPassModule imports env.h: (ref null struct) -> (ref null struct) and
// exports:
//   - "id": (ref null struct) -> (ref null struct), its argument
//   - "run": () -> i32, the field of env.h of a new struct that holds 7,
//     after a cast to its struct type
func wasmGCPassModule() []byte {
	imp := append(encodeName("env"), encodeName("h")...)
	imp = append(imp, 0x00, 1)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			{0x5f, 0x01, wtI32, 0x00},                  // (struct (field i32))
			{0x60, 0x01, 0x63, 0x6b, 0x01, 0x63, 0x6b}, // (ref null struct) -> (ref null struct)
			{0x60, 0x00, 0x01, wtI32},                  // () -> i32
		})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{2, 1, 2}),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("id"), 0x00, 1),
			append(encodeName("run"), 0x00, 2),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x20, 0x00), // local.get 0
			// i32.const 7, struct.new 0, call 0, ref.cast (ref 0),
			// struct.get 0 0
			encodeCodeBody(nil, 0x41, 0x07, 0xfb, 0x00, 0x00, 0x10, 0x00, 0xfb, 0x16, 0x00, 0xfb, 0x02, 0x00, 0x00),
		})),
	)
}

// wasmExternGCModule imports env.h: (externref) -> () and converts guest
// references to externrefs. It exports:
//   - "run": () -> (), env.h of a new struct that holds 7 as an externref
//   - "run_i31": (i32) -> (), env.h of an i31 of its argument as an externref
//   - "get_ext": (externref) -> i32, the field of the struct in its argument
//   - "roundtrip": (externref) -> externref, its argument after a conversion
//     to anyref and then to externref
func wasmExternGCModule() []byte {
	imp := append(encodeName("env"), encodeName("h")...)
	imp = append(imp, 0x00, 1)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			{0x5f, 0x01, wtI32, 0x00}, // (struct (field i32))
			encodeFuncType([]byte{wtExternRef}, nil),
			encodeFuncType(nil, nil),
			encodeFuncType([]byte{wtExternRef}, []byte{wtI32}),
			encodeFuncType([]byte{wtExternRef}, []byte{wtExternRef}),
			encodeFuncType([]byte{wtI32}, nil),
		})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{4, 2, 5, 3, 4}),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("run"), 0x00, 1),
			append(encodeName("run_i31"), 0x00, 2),
			append(encodeName("get_ext"), 0x00, 3),
			append(encodeName("roundtrip"), 0x00, 4),
		})),
		encodeSection(10, encodeVec([][]byte{
			// struct.new 0 (i32.const 7), extern.convert_any, call 0
			encodeCodeBody(nil, 0x41, 0x07, 0xfb, 0x00, 0x00, 0xfb, 0x1b, 0x10, 0x00),
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x1c, 0xfb, 0x1b, 0x10, 0x00), // ref.i31, extern.convert_any, call 0
			// any.convert_extern, ref.cast (ref 0), struct.get 0 0
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x1a, 0xfb, 0x16, 0x00, 0xfb, 0x02, 0x00, 0x00),
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x1a, 0xfb, 0x1b), // any.convert_extern, extern.convert_any
		})),
	)
}

// wasmNullTestModule tests nulls against type 0, () -> (), and exports:
//   - "test_fr": (funcref) -> i32, ref.test (ref null 0)
//   - "cast_fr": (funcref) -> i32, ref.is_null of ref.cast (ref null 0)
//   - "test_typed": ((ref null 0)) -> i32, ref.test (ref null 0)
//   - "test_ext": (externref) -> i32, ref.test (ref null noextern)
//   - "take_struct": ((ref null 4)) -> i32, ref.is_null, where 4 is a struct
//     type
func wasmNullTestModule() []byte {
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			encodeFuncType(nil, nil),
			encodeFuncType([]byte{wtFuncRef}, []byte{wtI32}),
			{0x60, 0x01, 0x63, 0x00, 0x01, wtI32}, // ((ref null 0)) -> i32
			encodeFuncType([]byte{wtExternRef}, []byte{wtI32}),
			{0x5f, 0x01, wtI32, 0x00},             // (struct (field i32))
			{0x60, 0x01, 0x63, 0x04, 0x01, wtI32}, // ((ref null 4)) -> i32
		})),
		encodeSection(3, []byte{5, 1, 1, 2, 3, 5}),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("test_fr"), 0x00, 0),
			append(encodeName("cast_fr"), 0x00, 1),
			append(encodeName("test_typed"), 0x00, 2),
			append(encodeName("test_ext"), 0x00, 3),
			append(encodeName("take_struct"), 0x00, 4),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x15, 0x00),       // ref.test (ref null 0)
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x17, 0x00, 0xd1), // ref.cast (ref null 0), ref.is_null
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x15, 0x00),       // ref.test (ref null 0)
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x15, 0x72),       // ref.test (ref null noextern)
			encodeCodeBody(nil, 0x20, 0x00, 0xd1),                   // ref.is_null
		})),
	)
}

// wasmTableReaderModule imports table "T"."tab" and exports "call0", which
// calls the () -> i32 function in slot 0.
func wasmTableReaderModule() []byte {
	imp := append(encodeName("T"), encodeName("tab")...)
	imp = append(imp, 0x01, wtFuncRef, 0x00, 1)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{encodeFuncType(nil, []byte{wtI32})})),
		encodeSection(2, encodeVec([][]byte{imp})),
		encodeSection(3, []byte{1, 0}),
		encodeSection(7, encodeVec([][]byte{append(encodeName("call0"), 0x00, 0)})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x41, 0x00, 0x11, 0x00, 0x00), // i32.const 0, call_indirect type 0 table 0
		})),
	)
}

// wasmI31Module imports env.h: () -> (ref null i31) and
// env.hx: (externref) -> (). It exports these functions:
//   - "mk": (i32) -> (ref i31), an i31 of its argument
//   - "get": (ref null i31) -> i32, i31.get_s of its argument
//   - "get_ext": (externref) -> i32, i31.get_s of its argument as an i31
//   - "call_h": () -> i32, i31.get_s of the result of env.h
//   - "call_hx": (i32) -> (), env.hx of an i31 of its argument as an
//     externref
func wasmI31Module() []byte {
	imp := append(encodeName("env"), encodeName("h")...)
	imp = append(imp, 0x00, 4)
	impx := append(encodeName("env"), encodeName("hx")...)
	impx = append(impx, 0x00, 6)
	return assembleModule(
		encodeSection(1, encodeVec([][]byte{
			{0x60, 0x01, wtI32, 0x01, 0x64, 0x6c}, // (i32) -> (ref i31)
			{0x60, 0x01, 0x63, 0x6c, 0x01, wtI32}, // (ref null i31) -> i32
			encodeFuncType([]byte{wtI32}, nil),
			encodeFuncType([]byte{wtExternRef}, []byte{wtI32}),
			{0x60, 0x00, 0x01, 0x63, 0x6c}, // () -> (ref null i31)
			encodeFuncType(nil, []byte{wtI32}),
			encodeFuncType([]byte{wtExternRef}, nil),
		})),
		encodeSection(2, encodeVec([][]byte{imp, impx})),
		encodeSection(3, []byte{5, 0, 1, 3, 5, 2}),
		encodeSection(7, encodeVec([][]byte{
			append(encodeName("mk"), 0x00, 2),
			append(encodeName("get"), 0x00, 3),
			append(encodeName("get_ext"), 0x00, 4),
			append(encodeName("call_h"), 0x00, 5),
			append(encodeName("call_hx"), 0x00, 6),
		})),
		encodeSection(10, encodeVec([][]byte{
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x1c), // ref.i31
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x1d), // i31.get_s
			// any.convert_extern, ref.cast (ref i31), i31.get_s
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x1a, 0xfb, 0x16, 0x6c, 0xfb, 0x1d),
			encodeCodeBody(nil, 0x10, 0x00, 0xfb, 0x1d), // call 0, i31.get_s
			// ref.i31, extern.convert_any, call 1
			encodeCodeBody(nil, 0x20, 0x00, 0xfb, 0x1c, 0xfb, 0x1b, 0x10, 0x01),
		})),
	)
}
