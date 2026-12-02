//go:build cgo && unix

// The dynamic-loading backend: what lets this port call a C extension.
//
// A Lua extension is a shared object exporting luaopen_<name> that calls
// the Lua C API.  On Unix it is built *without* linking liblua, and the
// loader resolves lua_* and luaL_* from the host binary -- so the host has
// to export them, and a Go binary can, but "can" takes a different amount
// of help on each platform:
//
//   - macOS exports every global symbol of an executable by default, and
//     the extension is compiled with -undefined dynamic_lookup so the
//     names stay unresolved until the loader finds them.  Nothing to do.
//
//   - ELF exports nothing an executable does not ask for, and asking is
//     the linker's --export-dynamic.  Go's own linker adds
//     --export-dynamic-symbol=<name> for each //export-ed Go function,
//     which is most of the API, but not for the four that are C: see
//     cdlbridge.c, and the #cgo LDFLAGS below.  Without it a PUC-Lua
//     shared object stops at "undefined symbol: lua_pushfstring".
//
// So the names below are the real lua_* and luaL_* names, and each is a
// thin forwarder onto the same State methods the rest of the port uses --
// nothing here reimplements anything.
//
// Two details shape the file:
//
//   - lua_State is an opaque handle C never dereferences: the address
//     of a malloc'd word holding an integer.  That integer names the
//     state in a weak registry.  No Go pointer lives in C memory (which
//     cgo forbids), and encoding the id in the pointer itself would
//     mean turning a uintptr into a pointer, which is the one thing
//     go vet will not let past.  A cgo.Handle would pin the state for
//     the life of the block, so a coroutine C had only looked at could
//     never be collected.
//
//   - Calling a C function pointer from Go normally goes through a
//     trampoline in cdlbridge.h (cgo). callCFunction abstracts that;
//     -tags golua_purego swaps in purego.SyscallN (still cgocall), and
//     -tags golua_fastc tries a raw Go-stack CALL (unsafe; breaks
//     //export re-entry — see internal/fastcall).
//
// This file carries the core of the API -- stack, types, conversion,
// push, get/set, call, and most of the auxiliary library.
// cdlopen_ext.go carries the rest: coroutines, hooks, the debug API,
// user values, lua_dump, and the auxiliary functions that go with them.
// Together they are every name in include/lua.h and include/lauxlib.h
// except the four that take '...', which cdlbridge.c has instead.
// cdlopen_api_test.go pins them all against PUC-Lua 5.3.4 where APIs overlap.
//
// On lua_error: PUC-Lua longjmps out of the extension's own frame. This
// port raises instead, and the panic unwinds through that frame -- which
// sounds wrong and is not, for two reasons that were measured before
// being relied on (cdlopen_api_test.go, TestCModuleErrors).
//
//   - A Go panic crosses a cgo frame: the runtime unwinds to the
//     recover in the call that was protecting the call, and the
//     extension's frame is left behind exactly as longjmp would leave
//     it. Three levels deep -- Lua -> C -> Lua -> C -> raise -- the
//     answer is PUC-Lua's, line for line.
//
//   - longjmp across the boundary is the thing that would be unsafe:
//     it would skip the runtime's own bookkeeping for the cgo call. So
//     there is no setjmp here on purpose.
//
// What is lost is the same as what longjmp loses: a C frame that holds
// something needing cleanup (a lock, a C++ destructor) does not get to
// clean it up. PUC-Lua does not either.
package core

/*
// The ELF half of "the host has to export lua_*": ask the linker to put
// *every* global symbol of the executable into its dynamic table, which
// is what dlopen searches.  A //export-ed Go function already gets there
// (Go's linker adds one --export-dynamic-symbol per name), but the four
// variadic functions are C -- see cdlbridge.c -- and nothing exports a
// plain C symbol of an executable without this.
//
// It is a link-time property of the final binary, so it travels with the
// package: #cgo LDFLAGS of an imported package reach the link of
// anything built against it (//go:cgo_ldflag).  Which is the point --
// the promise is that a .so written for PUC-Lua loads as it is, and it
// cannot be kept by asking whoever embeds this library to remember a
// flag.  macOS needs nothing, and -undefined dynamic_lookup is what the
// extension's own build carries there.
// -ldl is required on glibc before 2.34, where dlopen/dlsym/dlerror live
// in libdl rather than libc. Newer glibc keeps libdl as an empty stub,
// so the flag is harmless there.
#cgo linux LDFLAGS: -Wl,--export-dynamic -ldl

#include <dlfcn.h>

// cdlbridge.h holds every layout that has to agree with include/lua.h
// and include/lauxlib.h, the trampolines C has to provide, and the
// callbacks of the four variadic functions defined in cdlbridge.c.
#include "cdlbridge.h"

static void *cdl_sym(void *h, const char *s) { return dlsym(h, s); }
static const char *cdl_error(void) { return dlerror(); }
*/
import "C"

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

// ---------------------------------------------------------------------
// lua_State as an opaque handle
// ---------------------------------------------------------------------

// A `lua_State *` has to be an address C can hold, even though C never
// dereferences it: cgo will not let a Go pointer be left in C memory,
// and the state is not a C object to begin with. So each state gets one
// malloc'd word holding an integer that names it in a weak registry,
// and that address is what C carries around. Making the number up out
// of a Go address would answer the same question, but only by converting
// a uintptr to a pointer, which is exactly what the rules (and go vet)
// forbid. The registry does not keep the state alive: when Go drops it
// the block is freed, and Close frees every thread's block at once.
// luaExtraSpace is LUA_EXTRASPACE (luaconf.h): the bytes PUC-Lua keeps in
// front of every lua_State, which 'lua_getextraspace' hands to C.
const luaExtraSpace = unsafe.Sizeof(uintptr(0))

func (L *State) statePtr() *C.lua_State {
	if p := atomic.LoadPointer(&L.cstate); p != nil {
		return (*C.lua_State)(p)
	}
	return L.statePtrSlow()
}

//go:noinline
func (L *State) statePtrSlow() *C.lua_State {
	/* The block is LUA_EXTRASPACE bytes followed by struct lua_State:
	   'lua_getextraspace' hands C the bytes *before* the pointer it
	   was given, and PUC-Lua really does keep them there, so they
	   have to exist and be addressable. */
	size := unsafe.Sizeof(C.struct_lua_State{})
	base := C.malloc(C.size_t(luaExtraSpace) + C.size_t(size))
	if base == nil {
		panic("lua: out of memory for a lua_State handle")
	}
	C.memset(base, 0, C.size_t(luaExtraSpace)+C.size_t(size))
	if !L.isMain && L.g != nil && L.g.mainthread != nil && L.g.mainthread.cstateBase != nil {
		C.memcpy(base, L.g.mainthread.cstateBase, C.size_t(luaExtraSpace))
	}
	block := unsafe.Pointer(uintptr(base) + luaExtraSpace)
	tok := &cstateBlock{base: base, g: L.g}
	tok.id = registerState(L)
	cp := (*C.lua_State)(block)
	cp.id = C.uintptr_t(tok.id)
	if L.cBridge == nil {
		L.cBridge = &cBridgeCache{}
	}
	L.cstateBase = base
	L.cstateTok = tok
	atomic.StorePointer(&L.cstate, block)
	cstateLive.Add(1)
	L.g.trackCState(tok)
	runtime.AddCleanup(L, func(t *cstateBlock) { t.release() }, tok)
	return cp
}

func stateOfRaw(p *C.lua_State) *State {
	if p != nil {
		id := uintptr(p.id)
		if L := stateActiveCache[id&stateCacheMask].Load(); L != nil && atomic.LoadPointer(&L.cstate) == unsafe.Pointer(p) {
			return L
		}
	}
	return stateOfSlow(p)
}

func stateOf(p *C.lua_State) *State {
	L := stateOfRaw(p)
	if p != nil {
		if p.op_len > 0 {
			cdlFlushTape(L, p)
		} else if p.synced != 0 {
			p.synced = 0
		}
	}
	return L
}

//go:noinline
func stateOfSlow(p *C.lua_State) *State {
	if p == nil {
		panic("lua: C handed back a null lua_State")
	}
	id := *(*uintptr)(unsafe.Pointer(p))
	L := stateByID(id)
	if L == nil {
		panic("lua: C handed back an unknown lua_State")
	}
	if cgoIsBusy() {
		stateSlowDirty.Store(true)
		stateActiveCache[id&stateCacheMask].Store(L)
	}
	return L
}

// cgoReleaseState gives back every lua_State block of this global state.
// It is called from State.Close, which is in a file built either way,
// hence the indirection: without cgo there is no block and nothing to
// give back. Child threads are included: Close only runs on the main
// thread, and a thread C was shown would otherwise keep its block.
func cgoReleaseState(L *State) {
	if L == nil || L.g == nil {
		return
	}
	panicMu.Lock()
	delete(panicCPtr, L.g)
	panicMu.Unlock()
	L.g.releaseCStates()
	releaseCgoBufsOf(L.g)
}

// cFunc wraps a C function pointer as the GoFunc the VM calls: the VM
// sees an ordinary closure, and the closure crosses into C.
func cgoEnterState(L *State, p *C.lua_State) (uintptr, *State) {
	cgoEnter()
	slot := *(*uintptr)(unsafe.Pointer(p)) & stateCacheMask
	prev := stateActiveCache[slot].Load()
	if prev != nil && prev != L {
		stateSlowDirty.Store(true)
	}
	stateActiveCache[slot].Store(L)
	return slot, prev
}

func cdlLeaveCFunc(L *State, p *C.lua_State, slot uintptr, prev *State, wasActive C.int) {
	p.active = wasActive
	p.synced = 0
	p.no_mut = 0
	p.snap_count = 0
	p.iter_depth = 0
	if p.sub_cnt != 0 || p.sub_used != 0 {
		p.sub_cnt = 0
		p.sub_used = 0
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
		cdlClearLivePins(L.cBridge)
	}
	cgoLeaveFunc(L, slot, prev)
}

func cFunc(f unsafe.Pointer) GoFunc {
	return func(L *State) int {
		// Entering C from a synchronous coroutine has to happen on the
		// coroutine's own goroutine: lua_yieldk parks, and parking on
		// the resumer's goroutine deadlocks it. Panic before the cgo
		// call so the resume can migrate and retry this frame there.
		if L.co != nil && !L.isMain && L.co.sync && L.inResumeSync {
			panic(&migrateAbort{})
		}
		p := L.statePtr()
		slot, prev := cgoEnterState(L, p)
		wasActive := p.active
		p.active = 1
		cdlSyncOut(L, p)
		defer cdlLeaveCFunc(L, p, slot, prev, wasActive)
		n := callCFunction(f, p)
		if nops := p.op_len; nops > 0 {
			if nops == 1 && L.top < len(L.stack) {
				op := &p.tape[0]
				switch op.op {
				case C.CDL_OP_PUSHINT:
					p.op_len = 0
					setivalue(&L.stack[L.top], int64(op.i))
					L.top++
					if L.cBridge != nil {
						L.cBridge.slotN = 0
					}
					return n
				case C.CDL_OP_PUSHNUM:
					p.op_len = 0
					v := &L.stack[L.top]
					v.i = int64(op.i)
					v.tt = LUA_VNUMFLT
					if v.p != nil {
						v.p = nil
					}
					L.top++
					if L.cBridge != nil {
						L.cBridge.slotN = 0
					}
					return n
				case C.CDL_OP_PUSHBOOL:
					p.op_len = 0
					setbvalue(&L.stack[L.top], op.a != 0)
					L.top++
					if L.cBridge != nil {
						L.cBridge.slotN = 0
					}
					return n
				case C.CDL_OP_PUSHNIL:
					p.op_len = 0
					setnilvalue(&L.stack[L.top])
					L.top++
					if L.cBridge != nil {
						L.cBridge.slotN = 0
					}
					return n
				}
			}
			cdlFlushTape(L, p)
		}
		return n
	}
}

func cgoLeaveFunc(L *State, slot uintptr, prev *State) {
	if prev != nil && atomic.LoadPointer(&prev.cstate) == nil {
		prev = nil
	}
	if !stateActiveCache[slot].CompareAndSwap(L, prev) {
		stateSlowDirty.Store(true)
	}
	cgoLeave()
	runtime.KeepAlive(L)
}

func cBool(b bool) C.int {
	if b {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------
// stack & sync callbacks (fast paths live in cdlbridge.c)
// ---------------------------------------------------------------------

//export cdl_sync_cb
func cdl_sync_cb(p *C.lua_State) {
	L := stateOf(p)
	cdlSyncOut(L, p)
}

//export cdl_flush_sync_cb
func cdl_flush_sync_cb(p *C.lua_State) {
	L := stateOf(p)
	cdlSyncOut(L, p)
}

//export cdl_gettop_slow
func cdl_gettop_slow(p *C.lua_State) C.int { return C.int(stateOf(p).GetTop()) }
func lua_gettop(p *C.lua_State) C.int      { return cdl_gettop_slow(p) }

//export cdl_settop_slow
func cdl_settop_slow(p *C.lua_State, idx C.int) {
	L := stateOf(p)
	L.SetTop(int(idx))
	cdlSyncOut(L, p)
}
func lua_settop(p *C.lua_State, idx C.int) { cdl_settop_slow(p, idx) }

//export cdl_absindex_slow
func cdl_absindex_slow(p *C.lua_State, idx C.int) C.int { return C.int(stateOf(p).AbsIndex(int(idx))) }
func lua_absindex(p *C.lua_State, idx C.int) C.int      { return cdl_absindex_slow(p, idx) }

//export cdl_checkstack_slow
func cdl_checkstack_slow(p *C.lua_State, n C.int) C.int {
	L := stateOf(p)
	ok := cBool(L.CheckStack(int(n)))
	cdlSyncOut(L, p)
	return ok
}
func lua_checkstack(p *C.lua_State, n C.int) C.int { return cdl_checkstack_slow(p, n) }

//export cdl_rotate_slow
func cdl_rotate_slow(p *C.lua_State, idx, n C.int) {
	L := stateOf(p)
	L.Rotate(int(idx), int(n))
	cdlSyncOut(L, p)
}
func lua_rotate(p *C.lua_State, idx, n C.int) { cdl_rotate_slow(p, idx, n) }

//export cdl_copy_slow
func cdl_copy_slow(p *C.lua_State, from, to C.int) {
	L := stateOf(p)
	L.Copy(int(from), int(to))
	cdlSyncOut(L, p)
}
func lua_copy(p *C.lua_State, from, to C.int) { cdl_copy_slow(p, from, to) }

func lua_pop(p *C.lua_State, n C.int)      { cdl_settop_slow(p, -n-1) }
func lua_insert(p *C.lua_State, idx C.int) { cdl_rotate_slow(p, idx, 1) }
func lua_remove(p *C.lua_State, idx C.int) {
	L := stateOf(p)
	L.Rotate(int(idx), -1)
	L.Pop(1)
	cdlSyncOut(L, p)
}

// ---------------------------------------------------------------------
// types
// ---------------------------------------------------------------------

//export cdl_type_slow
func cdl_type_slow(p *C.lua_State, idx C.int) C.int { return C.int(stateOf(p).Type(idxInt(idx))) }
func lua_type(p *C.lua_State, idx C.int) C.int      { return cdl_type_slow(p, idx) }

func lua_typename(p *C.lua_State, tp C.int) *C.char { return internCStr(TypeName(int(tp))) }
func lua_isnil(p *C.lua_State, idx C.int) C.int     { return cBool(stateOf(p).IsNil(idxInt(idx))) }
func lua_isboolean(p *C.lua_State, idx C.int) C.int { return cBool(stateOf(p).IsBoolean(idxInt(idx))) }

//export cdl_isnumber_slow
func cdl_isnumber_slow(p *C.lua_State, idx C.int) C.int {
	return cBool(stateOf(p).IsNumber(idxInt(idx)))
}
func lua_isnumber(p *C.lua_State, idx C.int) C.int { return cdl_isnumber_slow(p, idx) }

func lua_isinteger(p *C.lua_State, idx C.int) C.int { return cBool(stateOf(p).IsInteger(idxInt(idx))) }
func lua_isstring(p *C.lua_State, idx C.int) C.int  { return cBool(stateOf(p).IsString(idxInt(idx))) }
func lua_istable(p *C.lua_State, idx C.int) C.int   { return cBool(stateOf(p).IsTable(idxInt(idx))) }
func lua_isthread(p *C.lua_State, idx C.int) C.int  { return cBool(stateOf(p).IsThread(idxInt(idx))) }
func lua_isuserdata(p *C.lua_State, idx C.int) C.int {
	return cBool(stateOf(p).IsUserData(idxInt(idx)))
}
func lua_islightuserdata(p *C.lua_State, idx C.int) C.int {
	return cBool(stateOf(p).IsLightUserData(idxInt(idx)))
}
func lua_isfunction(p *C.lua_State, idx C.int) C.int {
	return cBool(stateOf(p).IsFunction(idxInt(idx)))
}

//export cdl_iscfunction_slow
func cdl_iscfunction_slow(p *C.lua_State, idx C.int) C.int {
	return cBool(stateOf(p).IsGoFunction(idxInt(idx)))
}
func lua_iscfunction(p *C.lua_State, idx C.int) C.int { return cdl_iscfunction_slow(p, idx) }

func lua_isnone(p *C.lua_State, idx C.int) C.int { return cBool(stateOf(p).IsNone(idxInt(idx))) }
func lua_isnoneornil(p *C.lua_State, idx C.int) C.int {
	return cBool(stateOf(p).IsNoneOrNil(idxInt(idx)))
}

//export lua_rawequal
func lua_rawequal(p *C.lua_State, a, b C.int) C.int {
	L := stateOf(p)
	res := cBool(L.RawEqual(idxInt(a), idxInt(b)))
	cdlSyncOut(L, p)
	return res
}

func idxInt(i C.int) int { return int(i) }

// ---------------------------------------------------------------------
// conversion
// ---------------------------------------------------------------------

//export cdl_tonumberx_slow
func cdl_tonumberx_slow(p *C.lua_State, idx C.int, isnum *C.int) C.lua_Number {
	L := stateOf(p)
	n, ok := L.ToNumber(idxInt(idx))
	if isnum != nil {
		*isnum = cBool(ok)
	}
	cdlSyncOut(L, p)
	return C.lua_Number(n)
}
func lua_tonumberx(p *C.lua_State, idx C.int, isnum *C.int) C.lua_Number {
	return cdl_tonumberx_slow(p, idx, isnum)
}

//export cdl_tointegerx_slow
func cdl_tointegerx_slow(p *C.lua_State, idx C.int, isnum *C.int) C.lua_Integer {
	L := stateOf(p)
	n, ok := L.ToInteger(idxInt(idx))
	if isnum != nil {
		*isnum = cBool(ok)
	}
	cdlSyncOut(L, p)
	return C.lua_Integer(n)
}
func lua_tointegerx(p *C.lua_State, idx C.int, isnum *C.int) C.lua_Integer {
	return cdl_tointegerx_slow(p, idx, isnum)
}

//export cdl_toboolean_slow
func cdl_toboolean_slow(p *C.lua_State, idx C.int) C.int {
	L := stateOf(p)
	res := cBool(L.ToBoolean(idxInt(idx)))
	cdlSyncOut(L, p)
	return res
}
func lua_toboolean(p *C.lua_State, idx C.int) C.int { return cdl_toboolean_slow(p, idx) }

//export cdl_tolstring_slow
func cdl_tolstring_slow(p *C.lua_State, idx C.int, l *C.size_t) *C.char {
	L := stateOf(p)
	v := index2value(L, idxInt(idx))
	if !ttisstring(v) {
		if !cvt2str(v) {
			if l != nil {
				*l = 0
			}
			cdlSyncOut(L, p)
			return nil
		}
		luaO_tostring(L, v) /* as PUC-Lua does: the slot becomes a string */
	}
	ts := tsvalue(v)
	if l != nil {
		*l = C.size_t(len(ts.val))
	}
	ret := (*C.char)(tsCStr(ts))
	cdlSyncOut(L, p)
	return ret
}
func lua_tolstring(p *C.lua_State, idx C.int, l *C.size_t) *C.char {
	return cdl_tolstring_slow(p, idx, l)
}

// tsCStr answers a NUL-terminated copy of a Lua string, which is what C
// needs: a Go string carries no terminator, and C reads until it finds
// one. The copy is made once and kept with the string, because C holds on
// to the pointer -- lpeg keeps the name of a rule around while it builds
// the message it goes into. It is not freed from the finalizer itself:
// Go can collect the string while a .so is still inside a cgo call, and
// C.free at that moment is a use-after-free. The finalizer only detaches
// the pointer; cgoFree returns it once no such call is in progress.
func tsCStr(ts *TString) unsafe.Pointer {
	if p := atomic.LoadPointer(&ts.cstr); p != nil {
		return p
	}
	return tsCStrSlow(ts)
}

//go:noinline
func tsCStrSlow(ts *TString) unsafe.Pointer {
	p := unsafe.Pointer(C.CString(ts.val))
	if !atomic.CompareAndSwapPointer(&ts.cstr, nil, p) {
		C.free(p)
		return atomic.LoadPointer(&ts.cstr)
	}
	runtime.SetFinalizer(ts, freeTStringC)
	return p
}

func freeTStringC(t *TString) {
	p := atomic.SwapPointer(&t.cstr, nil)
	if p == nil {
		return
	}
	cstrDetached.Add(1)
	cgoFree(p)
}

func lua_tostring(p *C.lua_State, idx C.int) *C.char        { return cdl_tolstring_slow(p, idx, nil) }
func lua_tonumber(p *C.lua_State, idx C.int) C.lua_Number   { return cdl_tonumberx_slow(p, idx, nil) }
func lua_tointeger(p *C.lua_State, idx C.int) C.lua_Integer { return cdl_tointegerx_slow(p, idx, nil) }

//export cdl_rawlen_slow
func cdl_rawlen_slow(p *C.lua_State, idx C.int) C.size_t {
	L := stateOf(p)
	res := C.size_t(L.RawLen(idxInt(idx)))
	cdlSyncOut(L, p)
	return res
}
func lua_rawlen(p *C.lua_State, idx C.int) C.size_t { return cdl_rawlen_slow(p, idx) }

//export cdl_touserdata_slow
func cdl_touserdata_slow(p *C.lua_State, idx C.int) unsafe.Pointer {
	L := stateOf(p)
	v := index2value(L, idxInt(idx))
	var res unsafe.Pointer
	switch {
	case ttislightuserdata(v):
		res = pvalue(v)
	case ttisfulluserdata(v):
		u := uvalue(v)
		if p2, ok := u.val.(unsafe.Pointer); ok {
			res = p2
		} else {
			res = udataCBlock(L, u)
		}
	}
	cdlSyncOut(L, p)
	return res
}
func lua_touserdata(p *C.lua_State, idx C.int) unsafe.Pointer { return cdl_touserdata_slow(p, idx) }

//export lua_topointer
func lua_topointer(p *C.lua_State, idx C.int) unsafe.Pointer {
	L := stateOf(p)
	v := index2value(L, idxInt(idx))
	switch {
	case ttislightuserdata(v):
		return pvalue(v)
	case ttisfulluserdata(v):
		return lua_touserdata(p, idx)
	}
	return ptrOf(L.ToPointer(idxInt(idx)))
}

var (
	ptrMu   sync.Mutex
	ptrAddr = map[uintptr]unsafe.Pointer{}
)

// ptrOf answers the address lua_topointer hands back for a value. C uses
// it as an identity, not as something to dereference, but it still has
// to be an address rather than a number turned into one, so each
// distinct value gets a one-byte block that is then always answered for
// it. The blocks are never freed: there is no point at which C is known
// to have finished with one.
func ptrOf(v uintptr) unsafe.Pointer {
	if v == 0 {
		return nil /* as in C: no pointer to answer */
	}
	ptrMu.Lock()
	defer ptrMu.Unlock()
	p, ok := ptrAddr[v]
	if !ok {
		p = C.malloc(1)
		if p == nil {
			panic("lua: out of memory for a value's identity")
		}
		ptrAddr[v] = p
	}
	return p
}

// ---------------------------------------------------------------------
// push
// ---------------------------------------------------------------------

//export cdl_pushnil_slow
func cdl_pushnil_slow(p *C.lua_State) {
	L := stateOf(p)
	L.PushNil()
	cdlSyncOut(L, p)
}
func lua_pushnil(p *C.lua_State) { cdl_pushnil_slow(p) }

//export cdl_pushnumber_slow
func cdl_pushnumber_slow(p *C.lua_State, n C.lua_Number) {
	L := stateOf(p)
	L.PushNumber(float64(n))
	cdlSyncOut(L, p)
}
func lua_pushnumber(p *C.lua_State, n C.lua_Number) { cdl_pushnumber_slow(p, n) }

//export cdl_pushinteger_slow
func cdl_pushinteger_slow(p *C.lua_State, n C.lua_Integer) {
	L := stateOf(p)
	L.PushInteger(int64(n))
	cdlSyncOut(L, p)
}
func lua_pushinteger(p *C.lua_State, n C.lua_Integer) { cdl_pushinteger_slow(p, n) }

// cStrBytes returns a transient byte slice viewing a NUL-terminated C
// string without allocating on the Go heap or making a cgo call.
// Callers must never retain the returned slice past the call.
func cStrBytes(s *C.char) []byte {
	if s == nil {
		return nil
	}
	p := unsafe.Pointer(s)
	n := 0
	for *(*byte)(unsafe.Add(p, n)) != 0 {
		n++
	}
	return unsafe.Slice((*byte)(p), n)
}

// cStrTString looks up or interns a NUL-terminated C string in L's
// string table without allocating when a short string is already interned.
func cStrTString(L *State, s *C.char) *TString {
	b := cStrBytes(s)
	if len(b) == 0 {
		return luaS_newlstr(L, "")
	}
	return luaS_newlstrBytes(L, b)
}

// cStrGo converts a NUL-terminated C string to a Go string, reusing L's
// interned short-string table to avoid heap allocation when possible.
func cStrGo(L *State, s *C.char) string {
	b := cStrBytes(s)
	if len(b) == 0 {
		return ""
	}
	if len(b) <= LUAI_MAXSHORTLEN {
		return luaS_newlstrBytes(L, b).val
	}
	return string(b)
}

// cdlPushCBytes interns/creates a TString from b, pushes it onto L, and
// returns the NUL-terminated internal copy C may keep.
func cdlPushCBytes(L *State, b []byte) *C.char {
	var ts *TString
	if len(b) == 0 {
		ts = luaS_newlstr(L, "")
	} else {
		ts = luaS_newlstrBytes(L, b)
	}
	L.checkStack(1)
	setsvalue(&L.stack[L.top], ts)
	L.top++
	ret := (*C.char)(tsCStr(ts))
	if cp := (*C.lua_State)(atomic.LoadPointer(&L.cstate)); cp != nil {
		cdlCacheShortStr(L, cp, ts)
		cdlSyncOut(L, cp)
	}
	return ret
}

//export cdl_pushlstring_slow
func cdl_pushlstring_slow(p *C.lua_State, s *C.char, l C.size_t) *C.char {
	L := stateOf(p)
	if s == nil || l == 0 {
		return cdlPushCBytes(L, nil)
	}
	return cdlPushCBytes(L, unsafe.Slice((*byte)(unsafe.Pointer(s)), int(l)))
}
func lua_pushlstring(p *C.lua_State, s *C.char, l C.size_t) *C.char {
	return cdl_pushlstring_slow(p, s, l)
}

//export cdl_pushstring_slow
func cdl_pushstring_slow(p *C.lua_State, s *C.char) *C.char {
	L := stateOf(p)
	if s == nil {
		L.PushNil()
		cdlSyncOut(L, p)
		return nil
	}
	return cdlPushCBytes(L, cStrBytes(s))
}
func lua_pushstring(p *C.lua_State, s *C.char) *C.char { return cdl_pushstring_slow(p, s) }

//export cdl_pushboolean_slow
func cdl_pushboolean_slow(p *C.lua_State, b C.int) {
	L := stateOf(p)
	L.PushBoolean(b != 0)
	cdlSyncOut(L, p)
}
func lua_pushboolean(p *C.lua_State, b C.int) { cdl_pushboolean_slow(p, b) }

//export lua_pushcclosure
func lua_pushcclosure(p *C.lua_State, f C.lua_CFunction, n C.int) {
	L := stateOf(p)
	fp := unsafe.Pointer(f)
	cdlPushCClosurePtr(L, cFunc(fp), fp, int(n))
	cdlSyncOut(L, p)
}

//export cdl_pushlightuserdata_slow
func cdl_pushlightuserdata_slow(p *C.lua_State, ud unsafe.Pointer) {
	L := stateOf(p)
	L.PushLightUserData(ud)
	cdlSyncOut(L, p)
}
func lua_pushlightuserdata(p *C.lua_State, ud unsafe.Pointer) { cdl_pushlightuserdata_slow(p, ud) }

//export cdl_pushvalue_slow
func cdl_pushvalue_slow(p *C.lua_State, idx C.int) {
	L := stateOf(p)
	L.PushValue(idxInt(idx))
	cdlSyncOut(L, p)
}
func lua_pushvalue(p *C.lua_State, idx C.int) { cdl_pushvalue_slow(p, idx) }

//export lua_pushglobaltable
func lua_pushglobaltable(p *C.lua_State) {
	L := stateOf(p)
	L.PushGlobalTable()
	cdlSyncOut(L, p)
}

// ---------------------------------------------------------------------
// get and set
// ---------------------------------------------------------------------

//export cdl_getglobal_slow
func cdl_getglobal_slow(p *C.lua_State, name *C.char) C.int {
	L := stateOf(p)
	ts := cStrTString(L, name)
	cdlCacheShortStr(L, p, ts)
	gt := slotVal(luaH_getint(hvalue(&L.g.registry), LUA_RIDX_GLOBALS))
	tp := auxgetts(L, &gt, ts)
	if ttistable(&gt) && hvalue(&gt).metatable == nil && L.top > L.ci.funcIdx+1 {
		cdlCacheGlobal(L, p, ts, &L.stack[L.top-1])
	}
	cdlSyncOut(L, p)
	return C.int(tp)
}
func lua_getglobal(p *C.lua_State, name *C.char) C.int { return cdl_getglobal_slow(p, name) }

//export lua_gettable
func lua_gettable(p *C.lua_State, idx C.int) C.int {
	L := stateOf(p)
	tp := C.int(L.GetTable(idxInt(idx)))
	cdlSyncOut(L, p)
	return tp
}

//export cdl_getfield_slow
func cdl_getfield_slow(p *C.lua_State, idx C.int, k *C.char) C.int {
	L := stateOf(p)
	ts := cStrTString(L, k)
	cdlCacheShortStr(L, p, ts)
	tv := index2value(L, idxInt(idx))
	noMT := ttistable(tv) && hvalue(tv).metatable == nil
	tp := C.int(auxgetts(L, tv, ts))
	if noMT {
		cdlSnapshotTable(L, p, hvalue(tv))
		cdlSyncOutKeepSnaps(L, p)
	} else {
		cdlSyncOut(L, p)
	}
	return tp
}
func lua_getfield(p *C.lua_State, idx C.int, k *C.char) C.int { return cdl_getfield_slow(p, idx, k) }

//export lua_geti
func lua_geti(p *C.lua_State, idx C.int, n C.lua_Integer) C.int {
	L := stateOf(p)
	tp := C.int(L.GetI(idxInt(idx), int64(n)))
	cdlSyncOut(L, p)
	return tp
}

//export lua_rawget
func lua_rawget(p *C.lua_State, idx C.int) C.int {
	L := stateOf(p)
	tp := C.int(L.RawGet(idxInt(idx)))
	cdlSyncOut(L, p)
	return tp
}

//export cdl_rawgeti_slow
func cdl_rawgeti_slow(p *C.lua_State, idx C.int, n C.lua_Integer) C.int {
	L := stateOf(p)
	tv := index2value(L, idxInt(idx))
	tp := C.int(L.RawGetI(idxInt(idx), int64(n)))
	if ttistable(tv) {
		cdlSnapshotTable(L, p, hvalue(tv))
	}
	cdlSyncOutKeepSnaps(L, p)
	return tp
}
func lua_rawgeti(p *C.lua_State, idx C.int, n C.lua_Integer) C.int {
	return cdl_rawgeti_slow(p, idx, n)
}

//export cdl_getmetatable_slow
func cdl_getmetatable_slow(p *C.lua_State, idx C.int) C.int {
	L := stateOf(p)
	ok := cBool(L.GetMetaTable(idxInt(idx)))
	cdlSyncOut(L, p)
	return ok
}
func lua_getmetatable(p *C.lua_State, idx C.int) C.int { return cdl_getmetatable_slow(p, idx) }

//export cdl_createtable_slow
func cdl_createtable_slow(p *C.lua_State, narr, nrec C.int) {
	L := stateOf(p)
	L.CreateTable(int(narr), int(nrec))
	cdlSyncOut(L, p)
}
func lua_createtable(p *C.lua_State, narr, nrec C.int) { cdl_createtable_slow(p, narr, nrec) }
func lua_newtable(p *C.lua_State)                      { cdl_createtable_slow(p, 0, 0) }

//export cdl_setglobal_slow
func cdl_setglobal_slow(p *C.lua_State, name *C.char) {
	L := stateOf(p)
	ts := cStrTString(L, name)
	cdlCacheShortStr(L, p, ts)
	gt := slotVal(luaH_getint(hvalue(&L.g.registry), LUA_RIDX_GLOBALS))
	auxsetts(L, &gt, ts)
	cdlSyncOut(L, p)
}
func lua_setglobal(p *C.lua_State, name *C.char) { cdl_setglobal_slow(p, name) }

//export lua_settable
func lua_settable(p *C.lua_State, idx C.int) {
	L := stateOf(p)
	L.SetTable(idxInt(idx))
	cdlSyncOut(L, p)
}

//export cdl_setfield_slow
func cdl_setfield_slow(p *C.lua_State, idx C.int, k *C.char) {
	L := stateOf(p)
	ts := cStrTString(L, k)
	cdlCacheShortStr(L, p, ts)
	auxsetts(L, index2value(L, idxInt(idx)), ts)
	cdlSyncOut(L, p)
}
func lua_setfield(p *C.lua_State, idx C.int, k *C.char) { cdl_setfield_slow(p, idx, k) }

// cdlTestFillStatPtr is the C function behind TestCBridgeSetFieldCacheAlias.
func cdlTestFillStatPtr() unsafe.Pointer { return unsafe.Pointer(C.cdl_test_fill_stat) }

//export cdl_seti_slow
func cdl_seti_slow(p *C.lua_State, idx C.int, n C.lua_Integer) {
	L := stateOf(p)
	L.SetI(idxInt(idx), int64(n))
	cdlSyncOut(L, p)
}
func lua_seti(p *C.lua_State, idx C.int, n C.lua_Integer) { cdl_seti_slow(p, idx, n) }

//export cdl_rawset_slow
func cdl_rawset_slow(p *C.lua_State, idx C.int) {
	L := stateOf(p)
	L.RawSet(idxInt(idx))
	cdlSyncOut(L, p)
}
func lua_rawset(p *C.lua_State, idx C.int) { cdl_rawset_slow(p, idx) }

//export cdl_rawseti_slow
func cdl_rawseti_slow(p *C.lua_State, idx C.int, n C.lua_Integer) {
	L := stateOf(p)
	L.RawSetI(idxInt(idx), int64(n))
	cdlSyncOut(L, p)
}
func lua_rawseti(p *C.lua_State, idx C.int, n C.lua_Integer) { cdl_rawseti_slow(p, idx, n) }

//export lua_setmetatable
func lua_setmetatable(p *C.lua_State, idx C.int) C.int {
	L := stateOf(p)
	L.SetMetaTable(idxInt(idx))
	cdlSyncOut(L, p)
	return 1
}

//export cdl_next_slow
func cdl_next_slow(p *C.lua_State, idx C.int) C.int {
	wasSynced := p != nil && p.active != 0 && p.synced == 1
	minSlot := -1
	if wasSynced {
		minSlot = cdlTapePureStackMin(p)
	}
	L := stateOf(p)
	absIdx := L.AbsIndex(idxInt(idx))
	tv := index2value(L, absIdx)
	keyAbs := L.top - L.ci.funcIdx - 1
	var ok bool
	usedChunk := false
	if keyAbs > absIdx && ttistable(tv) && p != nil && p.active != 0 {
		if ok2, handled := cdlNextFillChunk(L, p, absIdx, keyAbs, hvalue(tv)); handled {
			ok = ok2
			usedChunk = true
		}
	}
	if !usedChunk {
		ok = L.Next(absIdx)
	}
	if wasSynced && minSlot >= 0 {
		if keyAbs-1 < minSlot {
			minSlot = keyAbs - 1
		}
		if minSlot < 0 {
			minSlot = 0
		}
		cdlSyncOutNextFast(L, p, minSlot, usedChunk && ok, keyAbs)
	} else {
		cdlSyncOutKeepSnaps(L, p)
	}
	return cBool(ok)
}
func lua_next(p *C.lua_State, idx C.int) C.int { return cdl_next_slow(p, idx) }

//export lua_len
func lua_len(p *C.lua_State, idx C.int) {
	L := stateOf(p)
	L.Len(idxInt(idx))
	cdlSyncOut(L, p)
}

//export lua_concat
func lua_concat(p *C.lua_State, n C.int) {
	L := stateOf(p)
	L.Concat(int(n))
	cdlSyncOut(L, p)
}

//export lua_compare
func lua_compare(p *C.lua_State, a, b, op C.int) C.int {
	L := stateOf(p)
	i, j := idxInt(a), idxInt(b)
	var res C.int
	switch op {
	case 0: /* LUA_OPEQ */
		res = cBool(L.Equal(i, j))
	case 1: /* LUA_OPLT */
		res = cBool(L.LessThan(i, j))
	case 2: /* LUA_OPLE */
		res = cBool(L.Equal(i, j) || L.LessThan(i, j))
	}
	cdlSyncOut(L, p)
	return res
}

//export lua_arith
func lua_arith(p *C.lua_State, op C.int) {
	L := stateOf(p)
	L.Arith(int(op))
	cdlSyncOut(L, p)
}

//export lua_newuserdata
func lua_newuserdata(p *C.lua_State, sz C.size_t) unsafe.Pointer {
	L := stateOf(p)
	blk := cgoNewUserBlock(L, int(sz))
	cdlSyncOut(L, p)
	return blk
}

// ---------------------------------------------------------------------
// load, call, error
// ---------------------------------------------------------------------

//export cdl_call_slow
func cdl_call_slow(p *C.lua_State, nargs, nresults C.int) {
	L := stateOf(p)
	L.Call(int(nargs), int(nresults))
	cdlSyncOut(L, p)
}
func lua_call(p *C.lua_State, nargs, nresults C.int) { cdl_call_slow(p, nargs, nresults) }

//export cdl_pcall_slow
func cdl_pcall_slow(p *C.lua_State, nargs, nresults, msgh C.int) C.int {
	L := stateOf(p)
	st := C.int(L.PCall(int(nargs), int(nresults), int(msgh)))
	cdlSyncOut(L, p)
	return st
}
func lua_pcall(p *C.lua_State, nargs, nresults, msgh C.int) C.int {
	return cdl_pcall_slow(p, nargs, nresults, msgh)
}

// C's never returns: it calls the message handler, then longjmps to the
// innermost *protected* setjmp -- not the innermost C frame -- and the
// extension's own frames are abandoned without running.  What that
// means for an extension, and all it means, is that no C code of its
// runs on the way out.
//
// This raises instead, and the raise is what the innermost PCall
// recovers.  The extension's frames are abandoned here too: Go's
// runtime does not try to unwind them, it unwinds the g0 stack the
// callback was running on -- which is where those frames live -- and
// gives the stack pointer back (runtime.unwindm).  So an extension
// cannot tell the two apart: the same frames are left, the same C code
// is skipped, and the stack comes back either way.
//
// A longjmp would buy nothing observable and would cost a setjmp in
// every call to C, a chain of jump buffers per thread, and a rule for
// which frames to cross -- one that has to know where Go's protection
// boundaries are, because the target is the innermost pcall and not the
// innermost C frame, and the two are not the same whenever an extension
// calls lua_pcall itself.  TestCModuleErrorStress is what keeps the one
// failure mode that matters honest: if abandoning those frames ever
// stopped giving the C stack back, 30 000 raises would run out of it.
//
//export lua_error
func lua_error(p *C.lua_State) C.int {
	stateOf(p).Error()
	return 0
}

//export lua_load
func lua_load(p *C.lua_State, reader C.lua_Reader, data unsafe.Pointer,
	chunkname, mode *C.char) C.int {
	L := stateOf(p)
	name := "?"
	if chunkname != nil {
		name = C.GoString(chunkname)
	}
	m := "bt"
	if mode != nil {
		m = C.GoString(mode)
	}
	if reader == nil { /* load from a string the caller put behind 'data' */
		src := C.GoString((*C.char)(data))
		return C.int(cdlLoadStatus(L, L.LoadBytesMode([]byte(src), name, m)))
	}
	return C.int(cdlLoadStatus(L, L.LoadStream(nil, func() []byte {
		var sz C.size_t
		cgoEnter()
		defer cgoLeave()
		cs := C.cdl_call_reader(reader, p, data, &sz)
		if cs == nil || sz == 0 {
			return nil
		}
		return []byte(C.GoStringN(cs, C.int(sz)))
	}, name, m)))
}

// ---------------------------------------------------------------------
// the auxiliary library
// ---------------------------------------------------------------------

//export luaL_checkversion_
func luaL_checkversion_(p *C.lua_State, ver C.lua_Number, sz C.size_t) {
	/* PUC-Lua (lauxlib.c): refuse a size/version mismatch instead of
	   letting a C module built for another core run silently. */
	stateOf(p).CheckVersion_(float64(ver), uintptr(sz))
}

//export cdl_checkinteger_slow
func cdl_checkinteger_slow(p *C.lua_State, arg C.int) C.lua_Integer {
	L := stateOf(p)
	res := C.lua_Integer(L.CheckInteger(int(arg)))
	cdlSyncOut(L, p)
	return res
}
func luaL_checkinteger(p *C.lua_State, arg C.int) C.lua_Integer { return cdl_checkinteger_slow(p, arg) }

//export cdl_optinteger_slow
func cdl_optinteger_slow(p *C.lua_State, arg C.int, def C.lua_Integer) C.lua_Integer {
	L := stateOf(p)
	res := C.lua_Integer(L.OptInteger(int(arg), int64(def)))
	cdlSyncOut(L, p)
	return res
}
func luaL_optinteger(p *C.lua_State, arg C.int, def C.lua_Integer) C.lua_Integer {
	return cdl_optinteger_slow(p, arg, def)
}

//export cdl_checknumber_slow
func cdl_checknumber_slow(p *C.lua_State, arg C.int) C.lua_Number {
	L := stateOf(p)
	res := C.lua_Number(L.CheckNumber(int(arg)))
	cdlSyncOut(L, p)
	return res
}
func luaL_checknumber(p *C.lua_State, arg C.int) C.lua_Number { return cdl_checknumber_slow(p, arg) }

//export cdl_optnumber_slow
func cdl_optnumber_slow(p *C.lua_State, arg C.int, def C.lua_Number) C.lua_Number {
	L := stateOf(p)
	res := C.lua_Number(L.OptNumber(int(arg), float64(def)))
	cdlSyncOut(L, p)
	return res
}
func luaL_optnumber(p *C.lua_State, arg C.int, def C.lua_Number) C.lua_Number {
	return cdl_optnumber_slow(p, arg, def)
}

//export cdl_checklstring_slow
func cdl_checklstring_slow(p *C.lua_State, arg C.int, l *C.size_t) *C.char {
	s := cdl_tolstring_slow(p, arg, l)
	if s == nil {
		stateOf(p).tagError(int(arg), LUA_TSTRING)
	}
	return s
}
func luaL_checklstring(p *C.lua_State, arg C.int, l *C.size_t) *C.char {
	return cdl_checklstring_slow(p, arg, l)
}

//export cdl_optlstring_slow
func cdl_optlstring_slow(p *C.lua_State, arg C.int, def *C.char, l *C.size_t) *C.char {
	L := stateOf(p)
	if L.IsNoneOrNil(int(arg)) {
		if l != nil {
			n := C.size_t(0)
			if def != nil {
				n = C.strlen(def)
			}
			*l = n
		}
		cdlSyncOut(L, p)
		return def
	}
	return cdl_checklstring_slow(p, arg, l)
}
func luaL_optlstring(p *C.lua_State, arg C.int, def *C.char, l *C.size_t) *C.char {
	return cdl_optlstring_slow(p, arg, def, l)
}

//export luaL_checktype
func luaL_checktype(p *C.lua_State, arg, t C.int) { stateOf(p).CheckType(int(arg), int(t)) }

//export luaL_checkany
func luaL_checkany(p *C.lua_State, arg C.int) { stateOf(p).CheckAny(int(arg)) }

//export luaL_checkstack
func luaL_checkstack(p *C.lua_State, sz C.int, msg *C.char) {
	stateOf(p).CheckStack2(int(sz), C.GoString(msg))
}

//export luaL_argerror
func luaL_argerror(p *C.lua_State, arg C.int, msg *C.char) C.int {
	stateOf(p).ArgError(int(arg), C.GoString(msg))
	return 0
}

//export luaL_typeerror
func luaL_typeerror(p *C.lua_State, arg C.int, tname *C.char) C.int {
	stateOf(p).TypeError(int(arg), C.GoString(tname))
	return 0
}

//export luaL_setfuncs
func luaL_setfuncs(p *C.lua_State, l *C.luaL_Reg, nup C.int) {
	L := stateOf(p)
	if l == nil {
		return
	}
	n := int(nup)
	type cReg struct {
		name string
		fn   GoFunc
		cptr unsafe.Pointer
	}
	var regs []cReg
	for i := 0; ; i++ {
		r := C.cdl_reg_at(l, C.int(i))
		if r == nil || r.name == nil {
			break
		}
		name := C.GoString(r.name)
		fn := unsafe.Pointer(C.cdl_reg_func(r))
		if fn == nil {
			L.PushBoolean(false)
			L.SetField(-(n + 2), name)
			continue
		}
		regs = append(regs, cReg{name: name, fn: cFunc(fn), cptr: fn})
	}
	L.checkStack(n)
	for _, r := range regs {
		for i := 0; i < n; i++ { /* copy the upvalues to the top */
			L.PushValue(-n)
		}
		cdlPushCClosurePtr(L, r.fn, r.cptr, n)
		L.SetField(-(n + 2), r.name)
	}
	L.Pop(n) /* remove the upvalues */
}

//export luaL_getsubtable
func luaL_getsubtable(p *C.lua_State, idx C.int, fname *C.char) C.int {
	L := stateOf(p)
	return cBool(L.GetSubTable(idxInt(idx), cStrGo(L, fname)))
}

//export luaL_ref
func luaL_ref(p *C.lua_State, t C.int) C.int { return C.int(stateOf(p).Ref(idxInt(t))) }

//export luaL_unref
func luaL_unref(p *C.lua_State, t, ref C.int) { stateOf(p).Unref(idxInt(t), idxInt(ref)) }

//export luaL_len
func luaL_len(p *C.lua_State, idx C.int) C.lua_Integer {
	return C.lua_Integer(stateOf(p).Len2(idxInt(idx)))
}

//export luaL_tolstring
func luaL_tolstring(p *C.lua_State, idx C.int, l *C.size_t) *C.char {
	L := stateOf(p)
	i := idxInt(idx)
	/* PUC-Lua leaves the string on the stack and answers a pointer into
	   it. That is not a detail: 'luaL_tolstring' is how an extension
	   spells 'tostring' in the middle of building a stack, and code
	   that pops what it pushed afterwards is the ordinary case --
	   lauxlib's own luaL_traceback does exactly that. Answering only a
	   pointer leaves the stack one short of what the caller expects,
	   and the next absolute index names the wrong value. */
	if L.CallMeta(i, "__tostring") {
		if !L.IsString(-1) {
			L.Error2("'__tostring' must return a string")
		}
	} else {
		switch L.Type(i) {
		case LUA_TNUMBER:
			s := L.ToStringX(i) /* as '%I' or '%f' would print it */
			L.PushString(s)
		case LUA_TSTRING:
			L.PushValue(i)
		case LUA_TBOOLEAN:
			if L.ToBoolean(i) {
				L.PushString("true")
			} else {
				L.PushString("false")
			}
		case LUA_TNIL:
			L.PushString("nil")
		default: /* as '%s: %p', with the '__name' metafield if there is one */
			kind := L.TypeName(i)
			tt := L.GetMetaField(i, "__name")
			if tt == LUA_TSTRING {
				if s, ok := L.ToString(-1); ok {
					kind = luaCStr(s) /* '%s' stops at the zero */
				}
			}
			L.PushString(fmt.Sprintf("%s: %p", kind, lua_topointer(p, idx)))
			if tt != LUA_TNIL {
				L.Remove(-2) /* remove '__name' */
			}
		}
	}
	return lua_tolstring(p, -1, l)
}

//export luaL_callmeta
func luaL_callmeta(p *C.lua_State, obj C.int, e *C.char) C.int {
	L := stateOf(p)
	return cBool(L.CallMeta(idxInt(obj), cStrGo(L, e)))
}

//export luaL_getmetafield
func luaL_getmetafield(p *C.lua_State, obj C.int, e *C.char) C.int {
	L := stateOf(p)
	return cBool(L.GetMetaField(idxInt(obj), cStrGo(L, e)) != LUA_TNIL)
}

//export luaL_where
func luaL_where(p *C.lua_State, lvl C.int) { stateOf(p).Where2(int(lvl)) }

//export luaL_loadstring
func luaL_loadstring(p *C.lua_State, s *C.char) C.int {
	L := stateOf(p)
	str := C.GoString(s)
	return C.int(cdlLoadStatus(L, L.LoadString(str, str)))
}

//export luaL_loadbufferx
func luaL_loadbufferx(p *C.lua_State, buff *C.char, sz C.size_t, name, mode *C.char) C.int {
	L := stateOf(p)
	m := "bt"
	if mode != nil {
		m = C.GoString(mode)
	}
	data := []byte(C.GoStringN(buff, C.int(sz)))
	cname := string(data)
	if name != nil {
		cname = C.GoString(name)
	}
	return C.int(cdlLoadStatus(L, L.LoadBytesMode(data, cname, m)))
}

//export luaL_traceback
func luaL_traceback(p *C.lua_State, l1 *C.lua_State, msg *C.char, level C.int) {
	L := stateOf(p)
	var from *State
	if l1 != nil {
		from = stateOf(l1)
	}
	m := ""
	if msg != nil {
		m = C.GoString(msg)
		L.Traceback(from, m, true, int(level))
		return
	}
	L.Traceback(from, "", false, int(level))
}

//export luaL_requiref
func luaL_requiref(p *C.lua_State, name *C.char, openf C.lua_CFunction, glb C.int) {
	L := stateOf(p)
	var f GoFunc
	if openf != nil {
		f = cFunc(unsafe.Pointer(openf))
	}
	L.RequireF(C.GoString(name), f, glb != 0)
}

// ---------------------------------------------------------------------
// the buffer API
// ---------------------------------------------------------------------

// The block behind a string buffer is C memory: luaL_prepbuffsize hands
// out its address and the extension writes into it after the call has
// returned, which rules out Go memory both by the cgo rules and because
// the collector may move it. These two are how lauxlib.go asks for one,
// having no C of its own.
func init() {
	reallocBlock = func(old unsafe.Pointer, sz int) unsafe.Pointer {
		if sz == 0 {
			if old != nil {
				C.free(old)
			}
			return nil
		}
		return C.realloc(old, C.size_t(sz)) /* nil when it cannot grow */
	}
	bufFree = func(b *Buffer) {
		if b.scratch != nil {
			p := b.scratch
			b.scratch = nil
			b.slen = 0
			cgoFree(p)
		}
	}
	releaseUdataBuf = releaseUdataBufID
}

var (
	cgoBufMu   sync.Mutex
	cgoBufs    = map[int]*Buffer{}
	cgoBufNext int
)

//export luaL_buffinit
func luaL_buffinit(p *C.lua_State, b *C.luaL_Buffer) {
	if b == nil {
		return
	}
	L := stateOf(p)
	buf := L.NewBuffer()
	buf.cblock = true /* C is about to be handed the address */
	/* Make sure there is a block from the start: 'b' and 'size' are the
	   buffer as far as an extension is concerned, and luaL_addchar is a
	   macro that writes into 'b[n]' once it has checked 'n < size'. */
	buf.room(0)
	cgoBufMu.Lock()
	cgoBufNext++
	id := cgoBufNext
	cgoBufs[id] = buf
	cgoBufMu.Unlock()
	/* The box is what keeps the buffer reachable while C uses it, and
	   what releases it once that userdata is gone. A pointer from the
	   buffer back to the box would pin both forever. */
	if L.top > 0 && ttisfulluserdata(&L.stack[L.top-1]) {
		u := uvalue(&L.stack[L.top-1])
		u.bufID = id
		setUdataFinalizer(L, u)
	}
	/* the visible fields are the extension's to read, and 'ref' lives at
	   the end of the struct that extension declared, so both are written
	   through C rather than by a Go field access */
	C.cdl_buf_init(b, p, (*C.char)(buf.scratch), C.size_t(buf.slen))
	*C.cdl_buf_refp(b) = C.int(id)
}

func bufOf(b *C.luaL_Buffer) *Buffer {
	if b == nil {
		return nil
	}
	cgoBufMu.Lock()
	buf := cgoBufs[int(*C.cdl_buf_refp(b))]
	cgoBufMu.Unlock()
	return buf
}

// bufEnter picks up what the extension did to the visible fields itself.
// luaL_addsize and luaL_buffsub are macros over 'n', and luaL_addchar's
// writes into 'b[n++]' without calling anything, so 'n' is not ours to
// keep: it is read here and written back by bufLeave.
func bufEnter(b *C.luaL_Buffer) *Buffer {
	buf := bufOf(b)
	if buf != nil {
		cdlInvalidateState(buf.L)
		buf.n = int(b.n)
	}
	return buf
}

func bufLeave(b *C.luaL_Buffer, buf *Buffer) {
	if buf == nil {
		return
	}
	b.n = C.size_t(buf.n)
	b.b = (*C.char)(buf.scratch)
	b.size = C.size_t(buf.slen)
}

//export luaL_prepbuffsize
func luaL_prepbuffsize(b *C.luaL_Buffer, sz C.size_t) *C.char {
	buf := bufEnter(b)
	if buf == nil {
		return nil
	}
	buf.room(int(sz)) /* the room, made if the block is too small */
	bufLeave(b, buf)
	if b.b == nil {
		return nil
	}
	return (*C.char)(unsafe.Add(unsafe.Pointer(b.b), uintptr(b.n)))
}

//export luaL_addchar_
func luaL_addchar_(b *C.luaL_Buffer, c C.char) {
	buf := bufEnter(b)
	if buf == nil {
		return
	}
	buf.AddChar(byte(c))
	bufLeave(b, buf)
}

//export luaL_addlstring
func luaL_addlstring(b *C.luaL_Buffer, s *C.char, l C.size_t) {
	buf := bufEnter(b)
	if buf == nil || s == nil || l == 0 {
		return
	}
	buf.AddBytes(unsafe.Slice((*byte)(unsafe.Pointer(s)), int(l)))
	bufLeave(b, buf)
}

//export luaL_addstring
func luaL_addstring(b *C.luaL_Buffer, s *C.char) {
	buf := bufEnter(b)
	if buf == nil || s == nil {
		return
	}
	buf.AddBytes(cStrBytes(s))
	bufLeave(b, buf)
}

//export luaL_addvalue
func luaL_addvalue(b *C.luaL_Buffer) {
	buf := bufEnter(b)
	if buf == nil {
		return
	}
	buf.AddValue()
	bufLeave(b, buf)
}

//export luaL_pushresult
func luaL_pushresult(b *C.luaL_Buffer) {
	buf := bufEnter(b)
	if buf == nil {
		return
	}
	L := buf.L
	/* PUC-Lua pushes 'B->b[0 .. B->n]' and takes the buffer's box off the
	   stack: one value appears where one value was. */
	L.checkStack(1)
	setsvalue(&L.stack[L.top], luaS_newlstrBytes(L, buf.bytes()))
	L.top++
	buf.n = 0
	/* PUC-Lua keeps the box directly under the top and removes it from
	   there. Not from a remembered index: an extension may lua_remove
	   something below it -- lpeg does, discarding old dynamic captures
	   -- and an absolute index would then be off by one, leaving the box
	   behind and the stack one deep for the lua_call that follows.
	   Remove it only if it is still there, so that a buffer used some
	   other way cannot lose a value. */
	if buf.boxPtr != 0 && L.top >= 2 {
		if v := &L.stack[L.top-2]; ttisfulluserdata(v) && uintptr(unsafe.Pointer(uvalue(v))) == buf.boxPtr {
			L.Remove(-2)
		}
	}
	bufLeave(b, buf)
	if b != nil {
		id := int(*C.cdl_buf_refp(b))
		*C.cdl_buf_refp(b) = 0
		releaseCgoBuf(id)
	}
}

// releaseCgoBuf drops one buffer and gives its block back. Calling it
// twice is harmless: the second time the id is already gone.
func releaseCgoBuf(id int) {
	if id == 0 {
		return
	}
	cgoBufMu.Lock()
	buf := cgoBufs[id]
	delete(cgoBufs, id)
	cgoBufMu.Unlock()
	if buf != nil && bufFree != nil {
		bufFree(buf)
	}
}

func releaseUdataBufID(u *Udata) {
	if u == nil || u.bufID == 0 {
		return
	}
	id := u.bufID
	u.bufID = 0
	releaseCgoBuf(id)
}

// releaseCgoBufsOf gives back the buffers that belong to g. Close uses
// it so a buffer whose box never became unreachable does not outlive
// the state.
func releaseCgoBufsOf(g *globalState) {
	cgoBufMu.Lock()
	var bufs []*Buffer
	for id, buf := range cgoBufs {
		if buf != nil && buf.L != nil && buf.L.g == g {
			delete(cgoBufs, id)
			bufs = append(bufs, buf)
		}
	}
	cgoBufMu.Unlock()
	for _, buf := range bufs {
		if bufFree != nil {
			bufFree(buf)
		}
	}
}

func cgoBufCount() int {
	cgoBufMu.Lock()
	n := len(cgoBufs)
	cgoBufMu.Unlock()
	return n
}

//export luaL_pushresultsize
func luaL_pushresultsize(b *C.luaL_Buffer, sz C.size_t) {
	/* PUC-Lua's is luaL_addsize followed by luaL_pushresult, and the size
	   is the part an extension relies on: luaL_buffinitsize hands out
	   room, the extension fills it directly, and this is where it says
	   how much it wrote. */
	if b != nil {
		b.n += sz
	}
	luaL_pushresult(b)
}

// ---------------------------------------------------------------------
// lsys_load / lsys_sym: what loadlib.go calls
// ---------------------------------------------------------------------

// cdlHandles remembers the dlopen handles so a library is never unloaded
// while its functions are still reachable.
var cdlHandles sync.Map // path -> unsafe.Pointer

// cgoLoadSym is lsys_load and lsys_sym together.  It opens 'path', finds
// 'sym' in it, and leaves the function on the stack; with sym == "*" the
// library is only opened and true is left instead, as in loadlib.c.
//
// It answers pkErrLib when the library will not open and pkErrFunc when
// the symbol is not in it, and in both cases leaves dlerror's message --
// which is what PUC-Lua pushes, so the two agree word for word.
func cgoLoadSym(L *State, path, sym string) int {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	/* '*' means "load only the library", and that is the one case in
	   which loadlib.c opens it RTLD_GLOBAL: the symbols are meant to be
	   visible to libraries loaded afterwards. */
	global := sym == "*"
	var h unsafe.Pointer
	if global {
		h = unsafe.Pointer(C.cdl_dlopen_global(cpath))
	} else {
		h = unsafe.Pointer(C.cdl_dlopen(cpath))
	}
	if h == nil {
		L.PushString(cdlErrMsg())
		return pkErrLib
	}
	cdlHandles.Store(path, h)
	if global {
		L.PushBoolean(true)
		return 0
	}
	csym := C.CString(sym)
	defer C.free(unsafe.Pointer(csym))
	fp := C.cdl_sym(h, csym)
	if fp == nil {
		L.PushString(cdlErrMsg())
		return pkErrFunc
	}
	L.PushGoFunc(cFunc(fp))
	return 0
}

// cdlErrMsg is the last dlopen/dlsym message, which is what loadlib.c
// puts in the error: "dlopen(x, 0x0006): tried: ...".
func cdlErrMsg() string {
	if msg := C.cdl_error(); msg != nil {
		return C.GoString(msg)
	}
	return "unknown dynamic loading error"
}

// init puts the loader where loadlib.go looks for it.  With cgo -- which
// this whole file requires -- an extension resolves lua_* and luaL_*
// against this binary, so require can find a C module in cpath.
func init() {
	pkDynLoadSym = cgoLoadSym
	releaseCState = cgoReleaseState
}
