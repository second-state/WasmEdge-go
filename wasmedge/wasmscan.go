package wasmedge

import (
	"errors"
	"math"
)

// The binding scans the binary of a module that [Executor.Instantiate] or
// [Executor.Register] instantiates and that imports something that can hold
// or receive references. The scan tells whether the module can put a
// reference anywhere other than in itself. The module can do this if one or
// more of these conditions are true:
//   - It writes a table or a global that it imports.
//   - It places an element segment in an imported table.
//   - It exports something that it imports.
//   - It calls a function with a parameter of a reference type, and the
//     function can belong to another module. Such a function is an
//     imported function, or a function that the module calls through a
//     table or a function reference.
//   - It uses GC or exception instructions, which the scan does not follow.
//   - It can get a reference from another module and pass it to other
//     modules. It can get a reference through an imported function, table,
//     global of a reference type, or tag. It can pass a reference through an
//     exported table, global of a reference type, or function with a result
//     of a reference type.
//
// If the module cannot do this, the binding deletes it natively when the
// module closes. The reason is that no other module can then refer to its
// functions or objects. This is also true for the functions and objects of a
// module that only it keeps alive. A module that the scan does not
// understand counts as one that can put a reference anywhere other than in
// itself.

// errUnknownWasm reports an encoding that the scan does not understand.
var errUnknownWasm = errors.New("wasmedge: unknown WebAssembly encoding")

// storesReferencesOutside reports whether the module in wasm can put a
// reference anywhere other than in itself. It also returns true if the scan
// does not understand the module.
func storesReferencesOutside(wasm []byte) bool {
	return storesReferencesOutsideAs(wasm, false)
}

// storesReferencesOutsideAs is storesReferencesOutside for a binary that a
// loader parsed. Pass true for legacyElements if the loader did not have bulk
// memory or reference types. See moduleScan.legacyElements.
func storesReferencesOutsideAs(wasm []byte, legacyElements bool) bool {
	stores, err := scanModuleAs(wasm, legacyElements)
	return stores || err != nil
}

// wasmReader reads a WebAssembly binary.
type wasmReader struct {
	b   []byte
	pos int
}

func (r *wasmReader) byte() (byte, error) {
	if r.pos >= len(r.b) {
		return 0, errUnknownWasm
	}
	b := r.b[r.pos]
	r.pos++
	return b, nil
}

func (r *wasmReader) peek() (byte, error) {
	if r.pos >= len(r.b) {
		return 0, errUnknownWasm
	}
	return r.b[r.pos], nil
}

func (r *wasmReader) skip(n int) error {
	if n < 0 || n > len(r.b)-r.pos {
		return errUnknownWasm
	}
	r.pos += n
	return nil
}

// leb reads a LEB128 number of at most maxBytes bytes. Signed numbers keep
// their raw bits, which the scan only skips or compares with small indices.
func (r *wasmReader) leb(maxBytes int) (uint64, error) {
	var v uint64
	for i := range maxBytes {
		b, err := r.byte()
		if err != nil {
			return 0, err
		}
		v |= uint64(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return v, nil
		}
	}
	return 0, errUnknownWasm
}

func (r *wasmReader) u32() (uint32, error) {
	v, err := r.leb(5)
	if err != nil || v > math.MaxUint32 {
		return 0, errUnknownWasm
	}
	return uint32(v), nil
}

// count reads a vector length, which cannot exceed the bytes left.
func (r *wasmReader) count() (int, error) {
	n, err := r.u32()
	if err != nil || int(n) > len(r.b)-r.pos {
		return 0, errUnknownWasm
	}
	return int(n), nil
}

func (r *wasmReader) name() error {
	n, err := r.count()
	if err != nil {
		return err
	}
	return r.skip(n)
}

// valType reads a value type and reports whether it is a reference type.
func (r *wasmReader) valType() (bool, error) {
	b, err := r.byte()
	if err != nil {
		return false, err
	}
	switch {
	case b >= 0x7b && b <= 0x7f: // v128, f64, f32, i64, i32
		return false, nil
	case b >= 0x69 && b <= 0x74: // the abbreviated reference types
		return true, nil
	case b == 0x63 || b == 0x64: // (ref null ht), (ref ht)
		_, err := r.leb(5)
		return true, err
	}
	return false, errUnknownWasm
}

func (r *wasmReader) blockType() error {
	b, err := r.peek()
	if err != nil {
		return err
	}
	switch {
	case b == 0x40:
		r.pos++
		return nil
	case b > 0x40 && b < 0x80:
		_, err := r.valType()
		return err
	}
	_, err = r.leb(5) // a type index
	return err
}

func (r *wasmReader) limits() error {
	flags, err := r.byte()
	if err != nil {
		return err
	}
	if flags&^0x07 != 0 { // maximum, shared, 64-bit
		return errUnknownWasm
	}
	if _, err := r.leb(10); err != nil {
		return err
	}
	if flags&0x01 != 0 {
		_, err = r.leb(10)
	}
	return err
}

func (r *wasmReader) memArg() error {
	align, err := r.u32()
	if err != nil {
		return err
	}
	if align&0x40 != 0 { // a memory index follows
		if _, err := r.u32(); err != nil {
			return err
		}
	}
	_, err = r.leb(10)
	return err
}

// moduleScan holds what the scan needs from the sections before the code.
type moduleScan struct {
	// refParams reports for each type index whether it is a function type
	// with a parameter of a reference type. In the same way, refResults
	// reports a function type with a result of a reference type.
	refParams       []bool
	refResults      []bool
	importedFuncs   []uint32 // the type index of each imported function
	importedTables  uint32
	importedGlobals uint32
	importedTags    uint32
	// importsRefs reports a module that can get a reference from another
	// module. It can get one through an imported table, global of a
	// reference type, or tag. It can also make a reference to an imported
	// function with ref.func.
	importsRefs bool
	funcTypes   []uint32 // the type index of each function of the module
	globalRefs  []bool   // whether each global of the module holds references
	// legacyElements reports a binary that a loader without bulk memory or
	// reference types parsed. Such a loader reads the first u32 of an element
	// segment as the index of a table. It then replaces this index with 0.
	// For this reason, every segment is an active segment of function indices
	// in table 0.
	legacyElements bool
}

// scanModule reports whether the module in wasm can put a reference anywhere
// other than in itself.
func scanModule(wasm []byte) (bool, error) {
	return scanModuleAs(wasm, false)
}

func scanModuleAs(wasm []byte, legacyElements bool) (bool, error) {
	r := &wasmReader{b: wasm}
	if len(wasm) < 8 || string(wasm[:8]) != "\x00asm\x01\x00\x00\x00" {
		return false, errUnknownWasm
	}
	r.pos = 8
	m := moduleScan{legacyElements: legacyElements}
	for r.pos < len(r.b) {
		id, err := r.byte()
		if err != nil {
			return false, err
		}
		size, err := r.count()
		if err != nil {
			return false, err
		}
		section := &wasmReader{b: r.b[r.pos : r.pos+size]}
		r.pos += size
		var stores bool
		switch id {
		case 1:
			err = m.types(section)
		case 2:
			err = m.imports(section)
		case 3:
			err = m.functions(section)
		case 6:
			stores, err = m.globals(section)
		case 7:
			stores, err = m.exports(section)
		case 9:
			stores, err = m.elements(section)
		case 10:
			stores, err = m.code(section)
		case 0, 4, 5, 8, 11, 12, 13:
			// The scan skips custom sections, and the tables, memories,
			// start, data, data count, and tags of the module itself. Their
			// initializers put no reference outside the module.
		default:
			return false, errUnknownWasm
		}
		if stores || err != nil {
			return stores, err
		}
	}
	return false, nil
}

func (m *moduleScan) types(r *wasmReader) error {
	n, err := r.count()
	if err != nil {
		return err
	}
	for range n {
		form, err := r.byte()
		if err != nil {
			return err
		}
		if form != 0x4e { // rec
			if err := m.subType(r, form); err != nil {
				return err
			}
			continue
		}
		members, err := r.count()
		if err != nil {
			return err
		}
		for range members {
			form, err := r.byte()
			if err != nil {
				return err
			}
			if err := m.subType(r, form); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *moduleScan) subType(r *wasmReader, form byte) error {
	if form == 0x50 || form == 0x4f { // sub, sub final
		supers, err := r.count()
		if err != nil {
			return err
		}
		for range supers {
			if _, err := r.u32(); err != nil {
				return err
			}
		}
		if form, err = r.byte(); err != nil {
			return err
		}
	}
	switch form {
	case 0x60: // func
		var refs [2]bool // parameters, results
		for results := range 2 {
			n, err := r.count()
			if err != nil {
				return err
			}
			for range n {
				ref, err := r.valType()
				if err != nil {
					return err
				}
				refs[results] = refs[results] || ref
			}
		}
		m.refParams = append(m.refParams, refs[0])
		m.refResults = append(m.refResults, refs[1])
	case 0x5f: // struct
		n, err := r.count()
		if err != nil {
			return err
		}
		for range n {
			if err := fieldType(r); err != nil {
				return err
			}
		}
		m.refParams = append(m.refParams, false)
		m.refResults = append(m.refResults, false)
	case 0x5e: // array
		if err := fieldType(r); err != nil {
			return err
		}
		m.refParams = append(m.refParams, false)
		m.refResults = append(m.refResults, false)
	default:
		return errUnknownWasm
	}
	return nil
}

func fieldType(r *wasmReader) error {
	b, err := r.peek()
	if err != nil {
		return err
	}
	if b == 0x78 || b == 0x77 { // i8, i16
		r.pos++
	} else if _, err := r.valType(); err != nil {
		return err
	}
	_, err = r.byte() // mutability
	return err
}

// hasRefParams reports whether type index t is a function type with a
// parameter of a reference type.
func (m *moduleScan) hasRefParams(t uint32) (bool, error) {
	if uint64(t) >= uint64(len(m.refParams)) {
		return false, errUnknownWasm
	}
	return m.refParams[t], nil
}

// hasRefResults reports whether type index t is a function type with a
// result of a reference type.
func (m *moduleScan) hasRefResults(t uint32) (bool, error) {
	if uint64(t) >= uint64(len(m.refResults)) {
		return false, errUnknownWasm
	}
	return m.refResults[t], nil
}

func (m *moduleScan) functions(r *wasmReader) error {
	n, err := r.count()
	if err != nil {
		return err
	}
	for range n {
		t, err := r.u32()
		if err != nil {
			return err
		}
		m.funcTypes = append(m.funcTypes, t)
	}
	return nil
}

// globals records which globals of the module hold references. Their
// initializers can read globals, but they cannot write anything.
func (m *moduleScan) globals(r *wasmReader) (bool, error) {
	n, err := r.count()
	if err != nil {
		return false, err
	}
	for range n {
		ref, err := r.valType()
		if err != nil {
			return false, err
		}
		if _, err := r.byte(); err != nil { // mutability
			return false, err
		}
		if stores, err := m.expr(r); stores || err != nil {
			return stores, err
		}
		m.globalRefs = append(m.globalRefs, ref)
	}
	return false, nil
}

func (m *moduleScan) imports(r *wasmReader) error {
	n, err := r.count()
	if err != nil {
		return err
	}
	for range n {
		if err := r.name(); err != nil {
			return err
		}
		if err := r.name(); err != nil {
			return err
		}
		kind, err := r.byte()
		if err != nil {
			return err
		}
		switch kind {
		case 0x00:
			t, err := r.u32()
			if err != nil {
				return err
			}
			m.importedFuncs = append(m.importedFuncs, t)
			m.importsRefs = true
		case 0x01:
			if _, err := r.valType(); err != nil {
				return err
			}
			if err := r.limits(); err != nil {
				return err
			}
			m.importedTables++
			m.importsRefs = true
		case 0x02:
			if err := r.limits(); err != nil {
				return err
			}
		case 0x03:
			ref, err := r.valType()
			if err != nil {
				return err
			}
			if _, err := r.byte(); err != nil {
				return err
			}
			m.importedGlobals++
			m.importsRefs = m.importsRefs || ref
		case 0x04:
			if _, err := r.byte(); err != nil { // attribute
				return err
			}
			if _, err := r.u32(); err != nil {
				return err
			}
			m.importedTags++
			m.importsRefs = true
		default:
			return errUnknownWasm
		}
	}
	return nil
}

// exports reports a module that exports something that it imports. Through
// such an export, other modules can reach the provider of the import. In
// addition, exports reports a module that can get references from other
// modules and pass them to other modules. The module can pass them in an
// exported table or global, or as the result of an exported function. A
// memory holds no references.
func (m *moduleScan) exports(r *wasmReader) (bool, error) {
	n, err := r.count()
	if err != nil {
		return false, err
	}
	for range n {
		if err := r.name(); err != nil {
			return false, err
		}
		kind, err := r.byte()
		if err != nil {
			return false, err
		}
		index, err := r.u32()
		if err != nil {
			return false, err
		}
		switch kind {
		case 0x00:
			if uint64(index) < uint64(len(m.importedFuncs)) {
				return true, nil
			}
			if m.importsRefs {
				own := uint64(index) - uint64(len(m.importedFuncs))
				if own >= uint64(len(m.funcTypes)) {
					return false, errUnknownWasm
				}
				if refs, err := m.hasRefResults(m.funcTypes[own]); refs || err != nil {
					return refs, err
				}
			}
		case 0x01:
			if index < m.importedTables || m.importsRefs {
				return true, nil
			}
		case 0x02:
		case 0x03:
			if index < m.importedGlobals {
				return true, nil
			}
			if m.importsRefs {
				own := index - m.importedGlobals
				if uint64(own) >= uint64(len(m.globalRefs)) {
					return false, errUnknownWasm
				}
				if m.globalRefs[own] {
					return true, nil
				}
			}
		case 0x04:
			if index < m.importedTags {
				return true, nil
			}
		default:
			return false, errUnknownWasm
		}
	}
	return false, nil
}

// elements reports an active element segment in an imported table.
func (m *moduleScan) elements(r *wasmReader) (bool, error) {
	n, err := r.count()
	if err != nil {
		return false, err
	}
	for range n {
		flags, err := r.u32()
		if err != nil {
			return false, err
		}
		if m.legacyElements {
			flags = 0
		}
		if flags > 7 {
			return false, errUnknownWasm
		}
		inactive, tableIndex, exprs := flags&1 != 0, flags&2 != 0, flags&4 != 0
		if !inactive {
			var table uint32
			if tableIndex {
				if table, err = r.u32(); err != nil {
					return false, err
				}
			}
			if stores, err := m.expr(r); stores || err != nil {
				return stores, err
			}
			if table < m.importedTables {
				return true, nil
			}
		}
		if inactive || tableIndex {
			if exprs {
				_, err = r.valType()
			} else {
				_, err = r.byte() // elemkind
			}
			if err != nil {
				return false, err
			}
		}
		items, err := r.count()
		if err != nil {
			return false, err
		}
		for range items {
			if exprs {
				if stores, err := m.expr(r); stores || err != nil {
					return stores, err
				}
			} else if _, err := r.u32(); err != nil {
				return false, err
			}
		}
	}
	return false, nil
}

func (m *moduleScan) code(r *wasmReader) (bool, error) {
	n, err := r.count()
	if err != nil {
		return false, err
	}
	for range n {
		size, err := r.count()
		if err != nil {
			return false, err
		}
		body := &wasmReader{b: r.b[r.pos : r.pos+size]}
		r.pos += size
		groups, err := body.count()
		if err != nil {
			return false, err
		}
		for range groups {
			if _, err := body.u32(); err != nil {
				return false, err
			}
			if _, err := body.valType(); err != nil {
				return false, err
			}
		}
		if stores, err := m.expr(body); stores || err != nil {
			return stores, err
		}
		if body.pos != len(body.b) {
			return false, errUnknownWasm
		}
	}
	return false, nil
}

// expr reads instructions up to the end of the current expression. It
// reports whether they can put a reference outside the module.
func (m *moduleScan) expr(r *wasmReader) (bool, error) {
	var depth int
	for {
		op, err := r.byte()
		if err != nil {
			return false, err
		}
		var stores bool
		switch {
		case op == 0x0b: // end
			if depth == 0 {
				return false, nil
			}
			depth--
		case op == 0x02 || op == 0x03 || op == 0x04: // block, loop, if
			err = r.blockType()
			depth++
		case op <= 0x01 || op == 0x05 || op == 0x0f || op == 0x1a || op == 0x1b ||
			(op >= 0x45 && op <= 0xc4) || op == 0xd1 || op == 0xd3 || op == 0xd4:
			// Instructions without immediates.
		case op == 0x0c || op == 0x0d || op == 0xd5 || op == 0xd6 || // br, br_if, br_on_null, br_on_non_null
			(op >= 0x20 && op <= 0x23) || op == 0x25 || // locals, global.get, table.get
			op == 0x3f || op == 0x40 || op == 0xd2: // memory.size, memory.grow, ref.func
			_, err = r.u32()
		case op == 0x0e: // br_table
			var n int
			if n, err = r.count(); err == nil {
				for range n + 1 {
					if _, err = r.u32(); err != nil {
						break
					}
				}
			}
		case op == 0x10 || op == 0x12: // call, return_call
			var f uint32
			if f, err = r.u32(); err == nil && uint64(f) < uint64(len(m.importedFuncs)) {
				stores, err = m.hasRefParams(m.importedFuncs[f])
			}
		case op == 0x11 || op == 0x13: // call_indirect, return_call_indirect
			var t uint32
			if t, err = r.u32(); err == nil {
				if _, err = r.u32(); err == nil {
					stores, err = m.hasRefParams(t)
				}
			}
		case op == 0x14 || op == 0x15: // call_ref, return_call_ref
			var t uint32
			if t, err = r.u32(); err == nil {
				stores, err = m.hasRefParams(t)
			}
		case op == 0x1c: // select t*
			var n int
			if n, err = r.count(); err == nil {
				for range n {
					if _, err = r.valType(); err != nil {
						break
					}
				}
			}
		case op == 0x24: // global.set
			var g uint32
			if g, err = r.u32(); err == nil {
				stores = g < m.importedGlobals
			}
		case op == 0x26: // table.set
			var t uint32
			if t, err = r.u32(); err == nil {
				stores = t < m.importedTables
			}
		case op >= 0x28 && op <= 0x3e: // loads and stores
			err = r.memArg()
		case op == 0x41: // i32.const
			_, err = r.leb(5)
		case op == 0x42: // i64.const
			_, err = r.leb(10)
		case op == 0x43: // f32.const
			err = r.skip(4)
		case op == 0x44: // f64.const
			err = r.skip(8)
		case op == 0xd0: // ref.null
			_, err = r.leb(5)
		case op == 0xfc:
			stores, err = m.miscInstr(r)
		case op == 0xfd:
			err = simdInstr(r)
		case op == 0xfe:
			err = atomicInstr(r)
		default:
			// The exception instructions (0x06 to 0x0a, 0x18, 0x19, 0x1f)
			// can move references in ways that the scan does not follow.
			// This is also true for the GC instructions (0xfb). The scan
			// does not know other opcodes.
			return true, nil
		}
		if stores || err != nil {
			return stores, err
		}
	}
}

func (m *moduleScan) miscInstr(r *wasmReader) (bool, error) {
	op, err := r.u32()
	if err != nil {
		return false, err
	}
	switch {
	case op <= 7: // saturating truncations
		return false, nil
	case op == 9 || op == 11 || op == 13 || op == 16: // data.drop, memory.fill, elem.drop, table.size
		_, err = r.u32()
		return false, err
	case op == 8 || op == 10: // memory.init, memory.copy
		if _, err = r.u32(); err == nil {
			_, err = r.u32()
		}
		return false, err
	case op == 12: // table.init elem table
		var table uint32
		if _, err = r.u32(); err == nil {
			table, err = r.u32()
		}
		return table < m.importedTables, err
	case op == 14: // table.copy dst src
		var dst uint32
		if dst, err = r.u32(); err == nil {
			_, err = r.u32()
		}
		return dst < m.importedTables, err
	case op == 15 || op == 17: // table.grow, table.fill
		var table uint32
		table, err = r.u32()
		return table < m.importedTables, err
	}
	return false, errUnknownWasm
}

func simdInstr(r *wasmReader) error {
	op, err := r.u32()
	if err != nil {
		return err
	}
	switch {
	case op <= 0x0b || op == 0x5c || op == 0x5d: // loads and stores
		return r.memArg()
	case op == 0x0c || op == 0x0d: // v128.const, i8x16.shuffle
		return r.skip(16)
	case op >= 0x15 && op <= 0x22: // extract and replace lane
		return r.skip(1)
	case op >= 0x54 && op <= 0x5b: // load and store lane
		if err := r.memArg(); err != nil {
			return err
		}
		return r.skip(1)
	case op <= 0x113: // the other SIMD and relaxed SIMD instructions
		return nil
	}
	return errUnknownWasm
}

func atomicInstr(r *wasmReader) error {
	op, err := r.u32()
	if err != nil {
		return err
	}
	switch {
	case op == 0x03: // atomic.fence
		return r.skip(1)
	case op <= 0x02 || (op >= 0x10 && op <= 0x4e):
		return r.memArg()
	}
	return errUnknownWasm
}
