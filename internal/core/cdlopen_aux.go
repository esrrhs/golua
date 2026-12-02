//go:build cgo && unix

// The few C API pieces that are not a straight forwarder onto an existing
// State method, plus the allocation rule for userdata.
package core

/*
#include <stdlib.h>
#include <string.h>
#include "cdlbridge.h"
*/
import "C"

import (
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

// ---------------------------------------------------------------------
// lua_newuserdata: memory C can write to
// ---------------------------------------------------------------------

// A C extension expects lua_newuserdata to hand back a block it can write
// through directly (`struct foo *p = lua_newuserdata(...); p->x = 1;`).
// A pointer into Go memory would break two cgo rules at once, so the block
// comes from C.malloc and the userdata keeps the pointer.
//
// The block is freed when the userdata is: C.malloc is not memory the Go
// collector knows about, so without this an extension that makes
// userdata in a loop grows without bound.
//
// The freeing goes through setUdataFinalizer rather than being a
// finalizer of its own, because Go allows one finalizer per object and a
// userdata can also have a '__gc' -- lpeg's patterns do. One finalizer
// serves both, and when a '__gc' is waiting the block is freed after the
// metamethod has run, so that a C '__gc' still sees its own memory.
func cgoNewUserBlock(L *State, sz int) unsafe.Pointer {
	allocSz := sz
	if allocSz <= 0 {
		allocSz = 1
	}
	block := C.malloc(C.size_t(allocSz))
	if block == nil {
		L.Error2("not enough memory")
		return nil
	}
	C.memset(block, 0, C.size_t(allocSz))
	/* 5.3.4: one uservalue; val holds the C block pointer for ToUserData. */
	u := luaS_newudata(L, unsafe.Pointer(block))
	u.cblock = block
	u.len = sz /* lua_rawlen: the extension reads its size back */
	L.checkStack(1)
	setuvalue(&L.stack[L.top], u)
	L.top++
	setUdataFinalizer(L, u)
	return block
}

// udataCBlock is what lua_touserdata answers for a userdata that has no
// C block of its own -- one made in Go, which is what a file handle is.
//
// C is never given NULL for a full userdata, and an extension relies on
// that: LuaFileSystem takes a file handle, casts it to a luaL_Stream and
// reads 'closef' out of it, which is a read of 8 bytes past the pointer
// it was handed.  Given NULL it does not fail, it dies.  So every
// userdata gets a block to stand for it, made the first time C asks.
//
// It is not the object: it is zeroed, and nothing of the Go value is in
// it.  It exists so that the pointer C is given is one C may read.
func udataCBlock(L *State, u *Udata) unsafe.Pointer {
	if u.cblock != nil {
		return u.cblock
	}
	block := C.malloc(C.size_t(udataBlockSize))
	if block == nil {
		return nil
	}
	C.memset(block, 0, C.size_t(udataBlockSize))
	u.cblock = block
	setUdataFinalizer(L, u) /* the block is freed with the userdata */
	if udataBlockFill != nil {
		udataBlockFill(u, block) /* a file handle: put a FILE* in it */
	}
	return block
}

// udataBlockFill is called on a block that was just made for a userdata,
// before C is given it.  It is the one chance to put something in it,
// and it is nil without cgo.  See liolib_cgo.go, where a file handle
// gets the FILE* an extension expects to find.
var udataBlockFill func(u *Udata, block unsafe.Pointer)

// udataBlockSize is how much C may read through the pointer it is given
// for a userdata made in Go: a luaL_Stream is a FILE* and a close
// function, and reading those two is the commonest thing an extension
// does with a file handle it did not make.
const udataBlockSize = 2 * 8

// cdlUserFrees counts the userdata blocks that have been freed. It is
// here so the test can see that the finalizer runs at all.
var cdlUserFrees atomic.Uint64

func init() {
	freeUdataCBlock = func(u *Udata) {
		if u.cblock == nil {
			return
		}
		p := u.cblock
		u.cblock = nil
		cdlUserFrees.Add(1)
		/* Not C.free: a .so may still be inside the call that dropped
		   the userdata, holding the pointer it was given. */
		cgoFree(p)
	}
}

// ---------------------------------------------------------------------
// luaL_typeerror
// ---------------------------------------------------------------------

// TypeError raises "bad argument #arg to 'name' (tname expected, got X)"
// (luaL_typeerror, lauxlib.c:206).
func (L *State) TypeError(arg int, tname string) int {
	var typearg string
	if L.GetMetaField(arg, "__name") == LUA_TSTRING {
		/* 'luaL_typeerror' reads the name as a 'const char *' for '%s',
		   which is where a __name with a zero byte in it is cut short. */
		typearg = luaCStr(L.ToStringX(-1))
	} else if L.Type(arg) == LUA_TLIGHTUSERDATA {
		typearg = "light userdata"
	} else {
		typearg = L.TypeName(arg)
	}
	return L.ArgError(arg, tname+" expected, got "+typearg)
}

// cdlLoadStatus pushes the error object onto L's stack (matching C's
// lua_load / luaL_loadfilex / luaL_loadbufferx contract) and returns the
// exact Lua error status (LUA_ERRSYNTAX, LUA_ERRFILE, LUA_ERRRUN, ...).
func cdlLoadStatus(L *State, err error) int {
	if err == nil {
		return LUA_OK
	}
	if le, ok := err.(*LuaError); ok {
		if le.HasValue {
			L.checkStack(1)
			L.stack[L.top] = le.Value
			L.top++
		} else {
			L.PushString(le.Message)
		}
		if le.Status != 0 {
			return le.Status
		}
	} else {
		L.PushString(err.Error())
	}
	return LUA_ERRSYNTAX
}

func cdlStatus(err error) int {
	if err == nil {
		return LUA_OK
	}
	if le, ok := err.(*LuaError); ok && le.Status != 0 {
		return le.Status
	}
	return LUA_ERRSYNTAX
}

// ---------------------------------------------------------------------
// luaL_checkudata / luaL_testudata
// ---------------------------------------------------------------------

// CDL_IDSIZE is LUA_IDSIZE: the size of lua_Debug's short_src, which
// include/lua.h declares as 60 and cdlbridge.h has to match.
const CDL_IDSIZE = 60

// cdlTestUserData is luaL_testudata (lauxlib.c:245): it answers the
// userdata at 'arg' when it carries the metatable registered under
// 'tname', and nil otherwise; with 'check' it raises instead.
func cdlTestUserData(L *State, arg int, tname *TString, check bool) unsafe.Pointer {
	p := L.ToUserData(arg)
	if p == nil || !L.GetMetaTable(arg) {
		if check {
			L.TypeError(arg, tname.val)
		}
		return nil
	}
	auxgetts(L, &L.g.registry, tname) /* the registered metatable */
	if !L.RawEqual(-1, -2) {
		L.Pop(2)
		if check {
			L.TypeError(arg, tname.val)
		}
		return nil
	}
	L.Pop(2)
	if block, ok := p.(unsafe.Pointer); ok {
		return block /* it was made by lua_newuserdata: C's own block */
	}
	return udataCBlock(L, uvalue(index2value(L, arg))) /* made in Go */
}

// dbUpValueJoin2 is dbUpValueJoin for lua_upvaluejoin, which takes the
// two functions and the two upvalue numbers as arguments rather than
// reading them from the stack.
func dbUpValueJoin2(L *State, f1, n1, f2, n2 int) {
	va := index2value(L, f1)
	vb := index2value(L, f2)
	if !ttisLclosure(va) || !ttisLclosure(vb) {
		return
	}
	a := clLvalue(va)
	b := clLvalue(vb)
	if a == nil || b == nil {
		return
	}
	if n1 < 1 || n1 > len(a.upvals) || n2 < 1 || n2 > len(b.upvals) {
		return
	}
	a.upvals[n1-1] = b.upvals[n2-1]
}

// ---------------------------------------------------------------------
// identity of a C function
// ---------------------------------------------------------------------

// cdlPushCClosure pushes 'f' as a C closure with 'nup' upvalues, always
// allocating one -- even when there are no upvalues.
//
// PUC-Lua's lua_pushcclosure uses a *light* C function when n is 0,
// whose identity is the C function pointer, so two different extension
// functions are two different addresses.  A Go func value has no such
// identity: every closure cFunc makes is the same code address, so all
// of them would compare equal, and 'luaL_argerror' -- which finds the
// name of the running function by searching package.loaded for it --
// would keep answering the same one.  Wrapping each in a closure of its
// own gives it the identity C gets from the address of its function.
var cFuncZeroCache sync.Map // unsafe.Pointer -> *CClosure

func cdlPushCClosure(L *State, f GoFunc, nup int) {
	cdlPushCClosurePtr(L, f, nil, nup)
}

func cdlPushCClosurePtr(L *State, f GoFunc, cptr unsafe.Pointer, nup int) {
	if nup < 0 || nup > MAXUPVAL {
		panic("upvalue index too large")
	}
	if nup > L.GetTop() {
		panic("not enough elements in the stack")
	}
	if nup == 0 && cptr != nil {
		var cl *CClosure
		if v, ok := cFuncZeroCache.Load(cptr); ok {
			cl = v.(*CClosure)
		} else {
			created := &CClosure{nupvalues: 0, f: f, cFuncPtr: cptr}
			actual, _ := cFuncZeroCache.LoadOrStore(cptr, created)
			cl = actual.(*CClosure)
		}
		L.checkStack(1)
		setclCvalue(&L.stack[L.top], cl)
		L.top++
		return
	}
	cl := luaF_newCclosure(L, nup)
	cl.f = f
	cl.cFuncPtr = cptr
	L.checkStack(1)
	L.top -= nup
	for i := 0; i < nup; i++ {
		cl.upvalue[i] = L.stack[L.top+i]
	}
	setclCvalue(&L.stack[L.top], cl)
	L.top++
}

// ---------------------------------------------------------------------
// C-side virtual stack & batched write-ops tape sync/flush
// ---------------------------------------------------------------------

var cdlEmptyKeys [cdlStrCacheSize]*TString

func cdlStrHash(b []byte) uint32 {
	h := uint32(len(b)) ^ 0x811c9dc5
	for i := 0; i < len(b); i++ {
		h ^= uint32(b[i])
		h *= 0x01000193
	}
	return h
}

func cdlStrSlotHolds(cb *cBridgeCache, p *C.lua_State, slot int, ts *TString, h uint32) bool {
	e := &p.str_cache[slot]
	if e.valid == 0 || uint32(e.hash) != h || int(e.len) != len(ts.val) {
		return false
	}
	cur := cb.strObjs[slot]
	return cur == ts || (cur != nil && cur.val == ts.val)
}

func cdlCacheShortStr(L *State, p *C.lua_State, ts *TString) {
	if L.cBridge == nil || p == nil || ts == nil || len(ts.val) > LUAI_MAXSHORTLEN {
		return
	}
	b := unsafe.Slice(unsafe.StringData(ts.val), len(ts.val))
	h := cdlStrHash(b)
	primary := int(h & (cdlStrCacheSize - 1))
	alt := primary ^ 1
	cb := L.cBridge
	slot := primary
	switch {
	case cdlStrSlotHolds(cb, p, primary, ts, h):
		slot = primary
	case cdlStrSlotHolds(cb, p, alt, ts, h):
		slot = alt
	case p.str_cache[primary].valid == 0:
		slot = primary
	case p.str_cache[alt].valid == 0:
		slot = alt
	}
	cstr := (*C.char)(tsCStr(ts))
	cb.strObjs[slot] = ts
	ce := &p.str_cache[slot]
	ce.cstr = cstr
	ce.len = C.size_t(len(ts.val))
	ce.hash = C.uint(h)
	ce.valid = 1
}

func cdlCacheGlobal(L *State, p *C.lua_State, ts *TString, v *Value) {
	if L.cBridge == nil || p == nil || ts == nil || len(ts.val) > LUAI_MAXSHORTLEN {
		return
	}
	cnt := L.cBridge.glbCount
	for g := 0; g < cnt; g++ {
		if L.cBridge.glbKeys[g] == ts || (L.cBridge.glbKeys[g] != nil && L.cBridge.glbKeys[g].val == ts.val) {
			L.cBridge.glbKeys[g] = ts
			L.cBridge.glbVals[g] = *v
			cdlFillSlot(v, &p.glb_cache[g].slot)
			p.glb_cache[g].valid = 1
			return
		}
	}
	var idx int
	if cnt < cdlGlbCacheSize {
		idx = cnt
		L.cBridge.glbCount = cnt + 1
	} else {
		idx = L.cBridge.glbNext & (cdlGlbCacheSize - 1)
		L.cBridge.glbNext++
	}
	L.cBridge.glbKeys[idx] = ts
	L.cBridge.glbVals[idx] = *v
	p.glb_cache[idx].name = (*C.char)(tsCStr(ts))
	p.glb_cache[idx].len = C.size_t(len(ts.val))
	cdlFillSlot(v, &p.glb_cache[idx].slot)
	p.glb_cache[idx].valid = 1
}

func cdlFillSlot(v *Value, cs *C.cdl_Slot) {
	tt := v.tt
	cs.tt = C.uchar(tt)
	cs.i = C.longlong(v.i)
	if tt == LUA_VNUMINT || tt == LUA_VNUMFLT || tt == LUA_VNIL || tt == LUA_TBOOLEAN {
		cs.flags = 0
		return
	}
	cs.ptr = nil
	cs.slen = 0
	cs.flags = 0
	switch ttypetag(v) {
	case LUA_VSHRSTR, LUA_VLNGSTR:
		ts := tsvalue(v)
		cs.slen = C.size_t(len(ts.val))
		cp := atomic.LoadPointer(&ts.cstr)
		if cp == nil {
			cp = tsCStr(ts)
		}
		cs.ptr = cp
		cs.flags = C.CDL_SLOT_HAS_PTR
	case LUA_VLIGHTUSERDATA:
		cs.ptr = pvalue(v)
		cs.flags = C.CDL_SLOT_HAS_PTR
	case LUA_VUSERDATA:
		u := uvalue(v)
		cs.slen = C.size_t(u.len)
		if p2, ok := u.val.(unsafe.Pointer); ok {
			cs.ptr = p2
			cs.flags = C.CDL_SLOT_HAS_PTR
		} else if u.cblock != nil {
			cs.ptr = u.cblock
			cs.flags = C.CDL_SLOT_HAS_PTR
		}
		if u.metatable == nil {
			cs.flags |= C.CDL_SLOT_NO_MT
		}
	case LUA_VTABLE:
		t := hvalue(v)
		cs.i = C.longlong(uintptr(unsafe.Pointer(t)))
		var fl C.uchar
		if t.metatable == nil {
			fl = C.CDL_SLOT_NO_MT
		}
		if t.sizearray == 0 && isdummy(t) {
			fl |= C.CDL_SLOT_EMPTY_TBL
		}
		cs.flags = fl
	}
}

func cdlClearSnaps(L *State, p *C.lua_State) {
	if p != nil && (p.snap_count != 0 || p.iter_depth != 0 || p.sub_cnt != 0 || p.sub_used != 0 || p.no_mut != 0) {
		p.snap_count = 0
		p.iter_depth = 0
		p.sub_cnt = 0
		p.sub_used = 0
		p.no_mut = 0
		if p.sub_pool != nil {
			C.memset(unsafe.Pointer(&p.sub_pool.hdrs[0]), 0, C.size_t(unsafe.Sizeof(p.sub_pool.hdrs)))
		}
	}
	if L.cBridge != nil {
		if L.cBridge.snapCount > 0 {
			L.cBridge.clearSnaps()
		}
		if L.cBridge.iterBuf != nil && (L.cBridge.iterBuf.used > 0 || L.cBridge.iterBuf.subUsed > 0) {
			L.cBridge.clearIterBuf()
		}
	}
}

// cdlTapePureStackMin returns the lowest 0-based virtual stack slot modified by
// queued tape ops if every op is a pure stack manipulation (no table/global/upval
// mutation, no CREATETABLE/PUSHLNGSTR). Returns -1 otherwise.
func cdlTapePureStackMin(p *C.lua_State) int {
	nops := int(p.op_len)
	if nops == 0 {
		return int(p.top)
	}
	minSlot := int(p.top)
	curTop := int(p.top)
	ops := unsafe.Slice(&p.tape[0], nops)
	for i := 0; i < nops; i++ {
		op := &ops[i]
		switch op.op {
		case C.CDL_OP_SETTOP:
			nt := int(op.a)
			if nt < 0 {
				nt = curTop + nt + 1
			}
			if nt < 0 {
				return -1
			}
			if nt < curTop {
				if nt < minSlot {
					minSlot = nt
				}
			} else if curTop < minSlot {
				minSlot = curTop
			}
			curTop = nt
		case C.CDL_OP_CHECKSTACK:
			// no-op on slot values
		case C.CDL_OP_PUSHNIL, C.CDL_OP_PUSHBOOL, C.CDL_OP_PUSHINT, C.CDL_OP_PUSHNUM,
			C.CDL_OP_PUSHLIGHTUD, C.CDL_OP_PUSHCACHEDSTR, C.CDL_OP_PUSHVALUE,
			C.CDL_OP_PUSHSNAPKEY, C.CDL_OP_PUSHSNAPVAL,
			C.CDL_OP_PUSHITERKEY, C.CDL_OP_PUSHITERVAL,
			C.CDL_OP_PUSHSUBKEY, C.CDL_OP_PUSHSUBVAL:
			if curTop < minSlot {
				minSlot = curTop
			}
			curTop++
		default:
			return -1
		}
	}
	return minSlot
}

// cdlSyncOutNextFast is the incremental sync-out for cdl_next_slow when
// p.synced was 1 and queued tape ops only touched stack slots >= minSlot.
func cdlSyncOutNextFast(L *State, p *C.lua_State, minSlot int, chunkHit bool, keyAbs int) {
	p.op_len = 0
	p.str_used = 0
	base := L.ci.funcIdx + 1
	n := L.top - base
	cb := L.cBridge
	if n < 0 || n > C.CDL_VSTACK_MAX {
		p.synced = 0
		if cb != nil {
			clear(cb.slotLive[:cb.slotN])
			cb.slotN = 0
		}
		return
	}
	p.top = C.int(n)
	if minSlot < 0 {
		minSlot = 0
	}
	oldN := 0
	if cb != nil {
		oldN = cb.slotN
		if oldN < minSlot {
			minSlot = oldN
		}
	}
	keySlot := keyAbs - 1
	var chunkPtr *C.cdl_IterChunk
	if chunkHit && p.iter_chunks != nil && p.iter_depth > 0 {
		chunks := unsafe.Slice(p.iter_chunks, cdlIterMax)
		chunkPtr = &chunks[int(p.iter_depth)-1]
	}
	for k := minSlot; k < n; k++ {
		v := &L.stack[base+k]
		if chunkPtr != nil && k == keySlot && keySlot+1 < n {
			p.slots[k] = chunkPtr.keys[0]
			p.slots[k+1] = chunkPtr.vals[0]
			if cb != nil {
				cdlStoreStackStamp(cb, k, v)
				cdlStoreStackStamp(cb, k+1, &L.stack[base+k+1])
			}
			k++
			continue
		}
		if cb != nil && k < oldN && cdlStackStampMatch(cb, k, v) {
			continue
		}
		cdlWriteSlot(v, &p.slots[k])
		if cb != nil {
			cdlStoreStackStamp(cb, k, v)
		}
	}
	if cb != nil {
		if n < oldN {
			clear(cb.slotLive[n:oldN])
		}
		cb.slotN = n
	}
	p.synced = 1
}

// cdlPrefetchSubTable prefetches small non-weak child sub-tables into the flat
// C-side sub-table pool so nested lua_next calls stay in pure C.
func cdlPrefetchSubTable(L *State, p *C.lua_State, sub *Table, depth int) {
	if sub == nil || sub.syncWeakMode() != 0 {
		return
	}
	if int(p.sub_cnt) >= cdlSubTables || int(p.sub_used) >= cdlSubEntries {
		return
	}
	asize := int(sub.sizearray)
	hsize := allocsizenode(sub)
	if (asize == 0 && hsize == 0) || asize+hsize > 32 {
		return
	}
	tid := C.longlong(uintptr(unsafe.Pointer(sub)))
	u := uint64(tid)
	h := int((u>>4)^(u>>10)) & (cdlSubTables - 1)
	sp := p.sub_pool
	hslot := -1
	for probe := 0; probe < 4; probe++ {
		idx := (h + probe) & (cdlSubTables - 1)
		cur := sp.hdrs[idx].tbl_id
		if cur == tid {
			return // already prefetched
		}
		if cur == 0 {
			hslot = idx
			break
		}
	}
	if hslot < 0 {
		return
	}
	ib := L.cBridge.iterBuf
	off := int(p.sub_used)
	n := 0
	for i := 0; i < asize; i++ {
		v := &sub.array[i]
		if !ttisnil(v) {
			if off+n >= cdlSubEntries {
				if n > 0 {
					clear(ib.subKeys[off : off+n])
					clear(ib.subVals[off : off+n])
				}
				return
			}
			var kv Value
			setivalue(&kv, int64(i)+1)
			ib.subKeys[off+n] = kv
			ib.subVals[off+n] = *v
			sp.keys[off+n].tt = C.CDL_VNUMINT
			sp.keys[off+n].i = C.longlong(i + 1)
			sp.keys[off+n].flags = 0
			cdlFillSlot(v, &sp.vals[off+n])
			n++
		}
	}
	for j := 0; j < hsize; j++ {
		nd := &sub.nodes[j]
		if !ttisnil(&nd.val) {
			var nk Value
			getnodekey(&nk, nd)
			if ttisnil(&nk) || ttisdeadkey(&nk) {
				continue
			}
			if off+n >= cdlSubEntries {
				if n > 0 {
					clear(ib.subKeys[off : off+n])
					clear(ib.subVals[off : off+n])
				}
				return
			}
			ib.subKeys[off+n] = nk
			ib.subVals[off+n] = nd.val
			cdlFillSlot(&nk, &sp.keys[off+n])
			cdlFillSlot(&nd.val, &sp.vals[off+n])
			n++
		}
	}
	sp.hdrs[hslot].tbl_id = tid
	sp.hdrs[hslot].off = C.int(off)
	sp.hdrs[hslot].count = C.int(n)
	p.sub_cnt++
	p.sub_used = C.int(off + n)
	ib.subUsed = off + n
	if depth > 1 && int(p.sub_cnt) < cdlSubTables && int(p.sub_used) < cdlSubEntries {
		for k := off; k < off+n; k++ {
			if ib.subVals[k].tt == ctb(LUA_VTABLE) {
				child := hvalue(&ib.subVals[k])
				if child != sub {
					cdlPrefetchSubTable(L, p, child, depth-1)
				}
			}
		}
	}
}

// cdlNextFillChunk streams up to cdlIterChunk entries of non-weak table t
// into a dedicated LIFO C-side iterator chunk so lua_next runs in pure C across
// arbitrary table counts, sizes, and nesting depths up to CDL_ITER_MAX.
func cdlNextFillChunk(L *State, p *C.lua_State, absIdx, keyAbs int, t *Table) (ok bool, handled bool) {
	cb := L.cBridge
	if cb == nil || p == nil || p.active == 0 || t == nil || t.syncWeakMode() != 0 {
		return false, false
	}
	i := findIndex(L, t, &L.stack[L.top-1])
	for p.iter_depth > 0 && int(p.iter_stack[p.iter_depth-1].key_abs) >= keyAbs {
		p.iter_depth--
	}
	if p.iter_depth >= C.CDL_ITER_MAX {
		return false, false
	}
	if cb.iterBuf == nil {
		cb.iterBuf = &cdlIterGoBuf{}
	}
	if p.iter_chunks == nil {
		mem := C.calloc(C.CDL_ITER_MAX, C.sizeof_cdl_IterChunk)
		if mem == nil {
			return false, false
		}
		p.iter_chunks = (*C.cdl_IterChunk)(mem)
	}
	if p.sub_pool == nil {
		if sp := C.calloc(1, C.sizeof_cdl_SubPool); sp != nil {
			p.sub_pool = (*C.cdl_SubPool)(sp)
		}
	}
	// Reset sub_pool when no active iter frame references it (tape is already empty).
	if p.sub_cnt > 0 || p.sub_used > 0 || cb.iterBuf.subUsed > 0 {
		subActive := false
		for k := 0; k < int(p.iter_depth); k++ {
			if p.iter_stack[k].snap_idx == -2 {
				subActive = true
				break
			}
		}
		if !subActive {
			p.sub_cnt = 0
			p.sub_used = 0
			if p.sub_pool != nil {
				C.memset(unsafe.Pointer(&p.sub_pool.hdrs[0]), 0, C.size_t(unsafe.Sizeof(p.sub_pool.hdrs)))
			}
			if cb.iterBuf.subUsed > 0 {
				clear(cb.iterBuf.subKeys[:cb.iterBuf.subUsed])
				clear(cb.iterBuf.subVals[:cb.iterBuf.subUsed])
				cb.iterBuf.subUsed = 0
			}
		}
	}
	d := int(p.iter_depth)
	chunks := unsafe.Slice(p.iter_chunks, cdlIterMax)
	ch := &chunks[d]
	goKeys := &cb.iterBuf.keys[d]
	goVals := &cb.iterBuf.vals[d]

	cnt := 0
	eof := C.int(1)
	asize := t.sizearray
	for ; i < asize; i++ {
		v := &t.array[i]
		if !ttisnil(v) {
			if cnt >= cdlIterChunk {
				eof = 0
				break
			}
			var kv Value
			setivalue(&kv, int64(i)+1)
			goKeys[cnt] = kv
			goVals[cnt] = *v
			ch.keys[cnt].tt = C.CDL_VNUMINT
			ch.keys[cnt].i = C.longlong(i + 1)
			ch.keys[cnt].flags = 0
			cdlFillSlot(v, &ch.vals[cnt])
			cnt++
		}
	}
	if eof != 0 {
		j := 0
		if i > asize {
			j = int(i - asize)
		}
		hsize := allocsizenode(t)
		for ; j < hsize; j++ {
			nd := &t.nodes[j]
			if !ttisnil(&nd.val) {
				var nk Value
				getnodekey(&nk, nd)
				if ttisnil(&nk) || ttisdeadkey(&nk) {
					continue
				}
				if cnt >= cdlIterChunk {
					eof = 0
					break
				}
				goKeys[cnt] = nk
				goVals[cnt] = nd.val
				cdlFillSlot(&nk, &ch.keys[cnt])
				cdlFillSlot(&nd.val, &ch.vals[cnt])
				cnt++
			}
		}
	}
	if cnt == 0 {
		L.top--
		return false, true
	}
	if prev := cb.iterBuf.frameLen[d]; cnt < prev {
		clear(goKeys[cnt:prev])
		clear(goVals[cnt:prev])
	}
	cb.iterBuf.frameLen[d] = cnt
	if d+1 > cb.iterBuf.used {
		cb.iterBuf.used = d + 1
	}
	keyIdx := L.top - 1
	L.checkStack(1)
	L.stack[keyIdx] = goKeys[0]
	L.stack[keyIdx+1] = goVals[0]
	L.top = keyIdx + 2
	fr := &p.iter_stack[d]
	fr.tbl_id = C.longlong(uintptr(unsafe.Pointer(t)))
	fr.tbl_abs = C.int(absIdx)
	fr.key_abs = C.int(keyAbs)
	fr.snap_idx = -1
	fr.sub_off = 0
	fr.count = C.int(cnt)
	fr.next_pos = 1
	fr.eof = eof
	p.iter_depth = C.int(d + 1)

	if p.sub_pool != nil && int(p.sub_cnt) < cdlSubTables && int(p.sub_used) < cdlSubEntries {
		for k := 0; k < cnt; k++ {
			if goVals[k].tt == ctb(LUA_VTABLE) {
				sub := hvalue(&goVals[k])
				if sub != t {
					cdlPrefetchSubTable(L, p, sub, 2)
				}
			}
		}
	}
	return true, true
}

func cdlSnapshotTable(L *State, p *C.lua_State, t *Table) int {
	cb := L.cBridge
	if cb == nil || p == nil || t == nil || t.syncWeakMode() != 0 {
		return -1
	}
	if p.snap_count == 0 && cb.snapCount > 0 {
		cb.clearSnaps()
	}
	tid := C.longlong(uintptr(unsafe.Pointer(t)))
	for s := 0; s < cb.snapCount; s++ {
		if p.snaps[s].tbl_id == tid {
			return s
		}
	}
	if cb.snapCount >= cdlSnapSlots {
		return -1
	}
	asize := int(t.sizearray)
	hsize := allocsizenode(t)
	if asize+hsize > 32 {
		return -1
	}
	s := cb.snapCount
	sn := &p.snaps[s]
	cnt := 0
	dense := 0
	stillDense := true
	for i := 0; i < asize; i++ {
		v := &t.array[i]
		if !ttisnil(v) {
			if cnt >= cdlSnapEntries {
				return -1
			}
			var kv Value
			setivalue(&kv, int64(i)+1)
			cb.snapKeys[s][cnt] = kv
			cb.snapVals[s][cnt] = *v
			sn.keys[cnt].tt = C.CDL_VNUMINT
			sn.keys[cnt].i = C.longlong(i + 1)
			sn.keys[cnt].flags = 0
			cdlFillSlot(v, &sn.vals[cnt])
			cnt++
			if stillDense {
				dense++
			}
		} else {
			stillDense = false
		}
	}
	for j := 0; j < hsize; j++ {
		nd := &t.nodes[j]
		if !ttisnil(&nd.val) {
			var nk Value
			getnodekey(&nk, nd)
			if ttisnil(&nk) || ttisdeadkey(&nk) {
				continue
			}
			if cnt >= cdlSnapEntries {
				return -1
			}
			cb.snapKeys[s][cnt] = nk
			cb.snapVals[s][cnt] = nd.val
			cdlFillSlot(&nk, &sn.keys[cnt])
			cdlFillSlot(&nd.val, &sn.vals[cnt])
			if nk.tt == shrstrKeytt {
				cdlCacheShortStr(L, p, tsvalue(&nk))
			}
			cnt++
		}
	}
	cb.snapTbls[s] = t
	cb.snapCount = s + 1
	p.snap_count = C.int(s + 1)
	sn.tbl_id = tid
	sn.count = C.int(cnt)
	sn.dense_prefix = C.int(dense)
	if t.metatable == nil {
		sn.no_mt = 1
	} else {
		sn.no_mt = 0
	}
	return s
}

func cdlSyncOut(L *State, p *C.lua_State) {
	cdlClearSnaps(L, p)
	cdlSyncOutKeepSnaps(L, p)
	if p != nil && p.synced == 1 {
		p.no_mut = 1
		if p.top == 1 {
			v := &L.stack[L.ci.funcIdx+1]
			if v.tt == ctb(LUA_VTABLE) {
				cdlSnapshotTable(L, p, hvalue(v))
			}
		}
	}
}

func cdlLiveObj(v *Value) *Table {
	if v.tt == ctb(LUA_VTABLE) {
		return hvalue(v)
	}
	return nil
}

func cdlClearLivePins(cb *cBridgeCache) {
	if cb.slotN > 0 {
		clear(cb.slotLive[:cb.slotN])
	}
	if cb.upN > 0 {
		clear(cb.upLive[:cb.upN])
	}
	cb.syncClLive = nil
}

func cdlMTBit(v *Value) uint8 {
	switch ttypetag(v) {
	case LUA_VTABLE:
		if hvalue(v).metatable != nil {
			return 1
		}
	case LUA_VUSERDATA:
		if uvalue(v).metatable != nil {
			return 1
		}
	}
	return 0
}

func cdlStoreStackStamp(cb *cBridgeCache, k int, v *Value) {
	cb.slotTT[k] = int32(v.tt)
	cb.slotI[k] = v.i
	cb.slotP[k] = uintptr(v.p)
	cb.slotMT[k] = cdlMTBit(v)
	cb.slotLive[k] = cdlLiveObj(v)
}

func cdlStackStampMatch(cb *cBridgeCache, k int, v *Value) bool {
	return cb.slotTT[k] == int32(v.tt) && cb.slotI[k] == v.i && cb.slotP[k] == uintptr(v.p) && cb.slotMT[k] == cdlMTBit(v)
}

func cdlStoreUpStamp(cb *cBridgeCache, k int, v *Value) {
	cb.upTT[k] = int32(v.tt)
	cb.upI[k] = v.i
	cb.upP[k] = uintptr(v.p)
	cb.upMT[k] = cdlMTBit(v)
	cb.upLive[k] = cdlLiveObj(v)
}

func cdlUpStampMatch(cb *cBridgeCache, k int, v *Value) bool {
	return cb.upTT[k] == int32(v.tt) && cb.upI[k] == v.i && cb.upP[k] == uintptr(v.p) && cb.upMT[k] == cdlMTBit(v)
}

func cdlWriteSlot(v *Value, cs *C.cdl_Slot) {
	tt := v.tt
	if tt == LUA_VNUMINT || tt == LUA_VNUMFLT || tt == LUA_VNIL || tt == LUA_TBOOLEAN {
		cs.tt = C.uchar(tt)
		cs.i = C.longlong(v.i)
		cs.flags = 0
		return
	}
	cdlFillSlot(v, cs)
}

func cdlNoteTableWrite(L *State, t *Table) {
	if L != nil && L.cBridge != nil && L.cBridge.glbTable == t {
		L.cBridge.glbClean = false
	}
}

func cdlGlobalsTable(L *State) *Table {
	reg := hvalue(&L.g.registry)
	if reg.sizearray >= LUA_RIDX_GLOBALS {
		gs := &reg.array[LUA_RIDX_GLOBALS-1]
		if gs.tt == ctb(LUA_VTABLE) {
			return hvalue(gs)
		}
		return nil
	}
	gtSlot := slotVal(luaH_getint(reg, LUA_RIDX_GLOBALS))
	if ttistable(&gtSlot) {
		return hvalue(&gtSlot)
	}
	return nil
}

// cdlSyncOutKeepSnaps mirrors L's current C-frame stack, upvalues, and cached
// globals into C-visible p.slots while preserving valid table snapshots.
// Slots, upvalues, and globals that still match the last copy are left as they
// are: C already has them.
func cdlSyncOutKeepSnaps(L *State, p *C.lua_State) {
	if p == nil || p.active == 0 {
		return
	}
	p.op_len = 0
	p.str_used = 0
	funcIdx := L.ci.funcIdx
	base := funcIdx + 1
	n := L.top - base
	cb := L.cBridge
	if n < 0 || n > C.CDL_VSTACK_MAX {
		p.synced = 0
		if cb != nil {
			cb.slotN = 0
		}
		return
	}
	p.top = C.int(n)
	if n == 1 {
		v := &L.stack[base]
		tt := v.tt
		prim := tt == LUA_VNUMINT || tt == LUA_VNUMFLT || tt == LUA_VNIL || tt == LUA_TBOOLEAN
		same := cb != nil && cb.slotN >= 1 && cb.slotTT[0] == int32(tt) && cb.slotI[0] == v.i && cb.slotP[0] == uintptr(v.p) &&
			(prim || cb.slotMT[0] == cdlMTBit(v))
		if !same && prim {
			p.slots[0].tt = C.uchar(tt)
			p.slots[0].i = C.longlong(v.i)
			p.slots[0].flags = 0
			if cb != nil {
				// opt97: stamp + slotN=1 so next SyncOut can stamp-match
				if cb.slotN > 1 {
					for i := 1; i < cb.slotN; i++ {
						cb.slotLive[i] = nil
					}
				}
				cb.slotTT[0] = int32(tt)
				cb.slotI[0] = v.i
				cb.slotP[0] = uintptr(v.p)
				cb.slotMT[0] = 0
				cb.slotLive[0] = nil
				cb.slotN = 1
			}
		} else if !same {
			cdlFillSlot(v, &p.slots[0])
			if cb != nil {
				if cb.slotN > 1 {
					for i := 1; i < cb.slotN; i++ {
						cb.slotLive[i] = nil
					}
				}
				cdlStoreStackStamp(cb, 0, v)
				cb.slotN = 1
			}
		} else if cb != nil {
			cb.slotLive[0] = cdlLiveObj(v)
		}
	} else if n > 1 {
		oldN := 0
		if cb != nil {
			oldN = cb.slotN
		}
		for k := 0; k < n; k++ {
			v := &L.stack[base+k]
			// opt133: stamp-match keeps prior LiveObj pin (same identity).
			if cb != nil && k < oldN && cdlStackStampMatch(cb, k, v) {
				continue
			}
			cdlWriteSlot(v, &p.slots[k])
			if cb != nil {
				cdlStoreStackStamp(cb, k, v)
			}
		}
		if cb != nil {
			// opt136: bulk clear shrunk live-pin tail (*Table, not Value).
			if n < oldN {
				clear(cb.slotLive[n:oldN])
			}
			cb.slotN = n
		}
	} else if cb != nil {
		clear(cb.slotLive[:cb.slotN])
		cb.slotN = 0
	}
	fv := &L.stack[funcIdx]
	if fv.tt == ctb(LUA_VCCL) {
		cl := clCvalue(fv)
		nup := cl.nupvalues
		if nup > C.CDL_UPVAL_MAX {
			nup = C.CDL_UPVAL_MAX
		}
		p.nupvals = C.int(nup)
		clPtr := unsafe.Pointer(cl)
		if cb != nil && cb.syncCl == clPtr && cb.upN == nup {
			cb.syncClLive = cl
			for k := 0; k < nup; k++ {
				v := &cl.upvalue[k]
				if cdlUpStampMatch(cb, k, v) {
					cb.upLive[k] = cdlLiveObj(v)
					continue
				}
				cdlFillSlot(v, &p.upvals[k])
				cdlStoreUpStamp(cb, k, v)
			}
		} else {
			for k := 0; k < nup; k++ {
				cdlFillSlot(&cl.upvalue[k], &p.upvals[k])
				if cb != nil {
					cdlStoreUpStamp(cb, k, &cl.upvalue[k])
				}
			}
			if cb != nil {
				cb.syncCl = clPtr
				cb.syncClLive = cl
				cb.upN = nup
			}
		}
	} else {
		p.nupvals = 0
		if cb != nil {
			if cb.upN > 0 {
				clear(cb.upLive[:cb.upN])
			}
			cb.syncCl = nil
			cb.syncClLive = nil
			cb.upN = 0
		}
	}
	if cb != nil {
		if cb.glbClean && cb.glbTable != nil && cb.glbTable.metatable == nil {
			reg := hvalue(&L.g.registry)
			if reg.sizearray >= LUA_RIDX_GLOBALS {
				gs := &reg.array[LUA_RIDX_GLOBALS-1]
				if gs.tt == ctb(LUA_VTABLE) && hvalue(gs) == cb.glbTable {
					p.globals_nomt = 1
					p.synced = 1
					return
				}
			}
		}
		gt := cdlGlobalsTable(L)
		if gt != nil && gt.metatable == nil {
			p.globals_nomt = 1
			if !cb.glbClean || cb.glbTable != gt {
				cnt := cb.glbCount
				for g := 0; g < cnt; g++ {
					key := cb.glbKeys[g]
					val := *luaH_getshortstr(gt, key)
					prev := &cb.glbVals[g]
					if val.tt != prev.tt || val.i != prev.i || val.p != prev.p {
						*prev = val
						cdlFillSlot(&val, &p.glb_cache[g].slot)
					}
					p.glb_cache[g].valid = 1
				}
				cb.glbTable = gt
				cb.glbClean = true
			}
		} else {
			p.globals_nomt = 0
			cb.glbClean = false
			cb.glbTable = gt
			cnt := cb.glbCount
			for g := 0; g < cnt; g++ {
				p.glb_cache[g].valid = 0
			}
		}
	}
	p.synced = 1
}

func cdlInternArenaStr(L *State, p *C.lua_State, off, length int) *TString {
	if length == 0 || p.str_arena == nil {
		ts := luaS_newlstr(L, "")
		cdlCacheShortStr(L, p, ts)
		return ts
	}
	b := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(p.str_arena), off)), length)
	ts := luaS_newlstrBytes(L, b)
	if length <= LUAI_MAXSHORTLEN {
		cdlCacheShortStr(L, p, ts)
	}
	return ts
}

func cdlSetFieldNoMT(L *State, t *Table, ts *TString, val *Value) {
	if ts.tt == LUA_VSHRSTR {
		luaH_setShortStrNoMT(L, t, ts, val)
		return
	}
	slot := luaH_getstr(L, t, ts)
	if slot != &luaO_nilobject {
		*slot = *val
		return
	}
	var kv Value
	setsvalue(&kv, ts)
	*luaH_newkey(L, t, &kv) = *val
	invalidateTMcache(t)
}

func cdlDecodePurePush(_ *State, op *C.cdl_Op, dst *Value, keys *[cdlStrCacheSize]*TString) bool {
	switch op.op {
	case C.CDL_OP_PUSHINT:
		dst.i = int64(op.i)
		dst.tt = LUA_VNUMINT
		dst.p = nil
		return true
	case C.CDL_OP_PUSHNUM:
		dst.i = int64(op.i)
		dst.tt = LUA_VNUMFLT
		dst.p = nil
		return true
	case C.CDL_OP_PUSHBOOL:
		if op.a != 0 {
			dst.i = 1
		} else {
			dst.i = 0
		}
		dst.tt = LUA_TBOOLEAN
		dst.p = nil
		return true
	case C.CDL_OP_PUSHNIL:
		dst.i = 0
		dst.tt = LUA_TNIL
		dst.p = nil
		return true
	case C.CDL_OP_PUSHLIGHTUD:
		dst.p = op.p
		dst.tt = LUA_VLIGHTUSERDATA
		dst.i = 0
		return true
	case C.CDL_OP_PUSHCACHEDSTR:
		ts := keys[int(op.a)&(cdlStrCacheSize-1)]
		setsvalue(dst, ts)
		return true
	}
	return false
}

//go:noinline
func cdlFlushTape(L *State, p *C.lua_State) {
	nops := int(p.op_len)
	if nops == 0 {
		p.synced = 0
		return
	}
	p.op_len = 0
	p.synced = 0
	// Arena interning overwrites a short-string cache slot. Ops already
	// on this tape named the previous string, so the first intern copies
	// the cache into cBridge.strSnap and later reads use that copy.
	// st_mode and st_ctime share a slot; without the copy the later key
	// is stored under the earlier name. The copy lives on the bridge so
	// a flush does not allocate. Tapes that never intern read strObjs.
	keys := &cdlEmptyKeys
	pinned := false
	if L.cBridge != nil {
		keys = &L.cBridge.strObjs
	}
	ops := unsafe.Slice(&p.tape[0], nops)
	for idx := 0; idx < nops; idx++ {
		op := &ops[idx]
		switch op.op {
		case C.CDL_OP_SETTOP:
			L.SetTop(int(op.a))
		case C.CDL_OP_PUSHNIL:
			L.checkStack(1)
			setnilvalue(&L.stack[L.top])
			L.top++
		case C.CDL_OP_PUSHBOOL:
			L.checkStack(1)
			setbvalue(&L.stack[L.top], op.a != 0)
			L.top++
		case C.CDL_OP_PUSHINT:
			L.checkStack(1)
			setivalue(&L.stack[L.top], int64(op.i))
			L.top++
		case C.CDL_OP_PUSHNUM:
			L.checkStack(1)
			v := &L.stack[L.top]
			v.i = int64(op.i)
			v.tt = LUA_VNUMFLT
			if v.p != nil {
				v.p = nil
			}
			L.top++
		case C.CDL_OP_PUSHLIGHTUD:
			L.checkStack(1)
			setpvalue(&L.stack[L.top], op.p)
			L.top++
		case C.CDL_OP_PUSHCACHEDSTR:
			ts := (*keys)[int(op.a)&(cdlStrCacheSize-1)]
			L.checkStack(1)
			setsvalue(&L.stack[L.top], ts)
			L.top++
		case C.CDL_OP_PUSHSNAPKEY:
			L.checkStack(1)
			L.stack[L.top] = L.cBridge.snapKeys[int(op.a)&(cdlSnapSlots-1)][int(op.i)&(cdlSnapEntries-1)]
			L.top++
		case C.CDL_OP_PUSHSNAPVAL:
			L.checkStack(1)
			L.stack[L.top] = L.cBridge.snapVals[int(op.a)&(cdlSnapSlots-1)][int(op.i)&(cdlSnapEntries-1)]
			L.top++
		case C.CDL_OP_PUSHITERKEY:
			L.checkStack(1)
			L.stack[L.top] = L.cBridge.iterBuf.keys[int(op.a)&(cdlIterMax-1)][int(op.i)&(cdlIterChunk-1)]
			L.top++
		case C.CDL_OP_PUSHITERVAL:
			L.checkStack(1)
			L.stack[L.top] = L.cBridge.iterBuf.vals[int(op.a)&(cdlIterMax-1)][int(op.i)&(cdlIterChunk-1)]
			L.top++
		case C.CDL_OP_PUSHSUBKEY:
			L.checkStack(1)
			L.stack[L.top] = L.cBridge.iterBuf.subKeys[int(op.i)&(cdlSubEntries-1)]
			L.top++
		case C.CDL_OP_PUSHSUBVAL:
			L.checkStack(1)
			L.stack[L.top] = L.cBridge.iterBuf.subVals[int(op.i)&(cdlSubEntries-1)]
			L.top++
		case C.CDL_OP_PUSHLNGSTR:
			blk := op.p
			op.p = nil
			slen := int(op.len)
			ts := luaS_createlngstrobj(L, string(unsafe.Slice((*byte)(blk), slen)))
			atomic.StorePointer(&ts.cstr, blk)
			runtime.SetFinalizer(ts, freeTStringC)
			L.checkStack(1)
			setsvalue(&L.stack[L.top], ts)
			L.top++
		case C.CDL_OP_PUSHVALUE:
			L.PushValue(int(op.a))
		case C.CDL_OP_CREATETABLE:
			L.CreateTable(int(op.a), int(op.i))
			t := hvalue(&L.stack[L.top-1])
			// C absolute index of the new table: one value per slot above ci.func.
			tblAbsIdx := L.top - L.ci.funcIdx - 1
			for idx+2 < nops {
				op2 := &ops[idx+2]
				if int(op2.a) == tblAbsIdx {
					var fv Value
					if op2.op == C.CDL_OP_SETFIELD_CACHED && cdlDecodePurePush(L, &ops[idx+1], &fv, keys) {
						ts := (*keys)[int(op2.i)&(cdlStrCacheSize-1)]
						luaH_setShortStrNoMT(L, t, ts, &fv)
						idx += 2
						continue
					}
					if op2.op == C.CDL_OP_SETFIELD_ARENA && cdlDecodePurePush(L, &ops[idx+1], &fv, keys) {
						if L.cBridge != nil && !pinned {
							L.cBridge.strSnap = L.cBridge.strObjs
							keys = &L.cBridge.strSnap
							pinned = true
						}
						ts := cdlInternArenaStr(L, p, int(op2.i), int(op2.len))
						luaH_setShortStrNoMT(L, t, ts, &fv)
						idx += 2
						continue
					}
					if (op2.op == C.CDL_OP_RAWSETI || op2.op == C.CDL_OP_SETI) && cdlDecodePurePush(L, &ops[idx+1], &fv, keys) {
						n := int64(op2.i)
						if uint64(n)-1 < uint64(t.sizearray) {
							t.array[n-1] = fv
							cdlNoteTableWrite(L, t)
						} else {
							luaH_setint(L, t, n, &fv)
						}
						idx += 2
						continue
					}
				}
				if idx+3 < nops && ops[idx+1].op == C.CDL_OP_PUSHCACHEDSTR &&
					ops[idx+3].op == C.CDL_OP_RAWSET && int(ops[idx+3].a) == tblAbsIdx {
					var fv Value
					if cdlDecodePurePush(L, &ops[idx+2], &fv, keys) {
						ts := (*keys)[int(ops[idx+1].a)&(cdlStrCacheSize-1)]
						luaH_setShortStrNoMT(L, t, ts, &fv)
						idx += 3
						continue
					}
				}
				break
			}
		case C.CDL_OP_RAWSET:
			L.RawSet(int(op.a))
		case C.CDL_OP_RAWSETI:
			tv := &L.stack[L.ci.funcIdx+int(op.a)]
			t := hvalue(tv)
			n := int64(op.i)
			val := &L.stack[L.top-1]
			if t.metatable == nil && uint64(n)-1 < uint64(t.sizearray) {
				t.array[n-1] = *val
				cdlNoteTableWrite(L, t)
			} else {
				luaH_setint(L, t, n, val)
			}
			L.top--
		case C.CDL_OP_SETFIELD_CACHED:
			ts := (*keys)[int(op.i)&(cdlStrCacheSize-1)]
			t := hvalue(&L.stack[L.ci.funcIdx+int(op.a)])
			cdlSetFieldNoMT(L, t, ts, &L.stack[L.top-1])
			L.top--
		case C.CDL_OP_SETFIELD_ARENA:
			if L.cBridge != nil && !pinned {
				L.cBridge.strSnap = L.cBridge.strObjs
				keys = &L.cBridge.strSnap
				pinned = true
			}
			ts := cdlInternArenaStr(L, p, int(op.i), int(op.len))
			t := hvalue(&L.stack[L.ci.funcIdx+int(op.a)])
			cdlSetFieldNoMT(L, t, ts, &L.stack[L.top-1])
			L.top--
		case C.CDL_OP_SETI:
			L.SetI(int(op.a), int64(op.i))
		case C.CDL_OP_SETGLOBAL_CACHED:
			ts := (*keys)[int(op.i)&(cdlStrCacheSize-1)]
			gt := L.rawGetRegistryGlobals()
			cdlSetFieldNoMT(L, gt, ts, &L.stack[L.top-1])
			L.top--
		case C.CDL_OP_SETGLOBAL_ARENA:
			if L.cBridge != nil && !pinned {
				L.cBridge.strSnap = L.cBridge.strObjs
				keys = &L.cBridge.strSnap
				pinned = true
			}
			ts := cdlInternArenaStr(L, p, int(op.i), int(op.len))
			gt := L.rawGetRegistryGlobals()
			cdlSetFieldNoMT(L, gt, ts, &L.stack[L.top-1])
			L.top--
		case C.CDL_OP_GETGLOBAL_HIT:
			L.checkStack(1)
			L.stack[L.top] = L.cBridge.glbVals[int(op.a)&(cdlGlbCacheSize-1)]
			L.top++
		case C.CDL_OP_COPY:
			L.Copy(int(op.a), int(op.i))
		case C.CDL_OP_ROTATE:
			L.Rotate(int(op.a), int(op.i))
		case C.CDL_OP_CHECKSTACK:
			L.CheckStack(int(op.a))
		}
	}
	p.str_used = 0
	if L.cBridge != nil {
		L.cBridge.slotN = 0
	}
}

func cdlInvalidateState(L *State) {
	if L == nil {
		return
	}
	if cp := (*C.lua_State)(atomic.LoadPointer(&L.cstate)); cp != nil {
		if cp.op_len > 0 {
			cdlFlushTape(L, cp)
		} else {
			cp.synced = 0
		}
	}
}
