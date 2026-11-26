//go:build cgo && unix

// The rest of the C API: coroutines, hooks, the debug API, userdata
// values, lua_dump, and the pieces of the auxiliary library that an
// ordinary extension reaches for -- metatables and type names, options,
// loading a file, and the two 'result' helpers.
//
// cdlopen.go carries the core (stack, types, conversion, push, get/set,
// call, and the rest of luaL_*); this file carries what an extension
// needs less often but still resolves at load time, because the loader
// opens with RTLD_NOW and a name it cannot find keeps the whole
// library from loading.
//
// The four variadic functions are not here or in cdlopen.go -- neither
// direction of the cgo boundary can express '...' -- but in
// cdlbridge.c, which reaches back through the callbacks at the bottom
// of this file.

package core

/*
#include "cdlbridge.h"
*/
import "C"

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

// The lua_gc options and the version number, which PUC-Lua defines in
// lua.h.  There is no lua.h on the Go side, so they live here next to
// the one function that switches on them.
const (
	luaGCStop       = 0
	luaGCRestart    = 1
	luaGCCollect    = 2
	luaGCCount      = 3
	luaGCCountB     = 4
	luaGCStep       = 5
	luaGCSetPause   = 6
	luaGCSetStepMul = 7
	luaGCIsRunning  = 9
	/* 5.3.4: no LUA_GCGEN / LUA_GCINC (those are 5.4). */

	luaVersionNum = 503
)

// ---------------------------------------------------------------------
// states and threads
// ---------------------------------------------------------------------

//export lua_close
func lua_close(p *C.lua_State) { stateOf(p).Close() }

//export lua_newthread
func lua_newthread(p *C.lua_State) *C.lua_State { return stateOf(p).NewThread().statePtr() }

//export lua_atpanic
func lua_atpanic(p *C.lua_State, f C.lua_CFunction) C.lua_CFunction {
	L := stateOf(p)
	/* C answers the previous panic function, and an extension installs
	   its own precisely so that it can put the host's back when it is
	   done. The state holds a Go value, which C cannot name, so the
	   pointer each state's handler came from is remembered here; when
	   the handler did not come from C the answer is NULL, which is also
	   what a state that never had one answers. */
	panicMu.Lock()
	prev := panicCPtr[L.g]
	if unsafe.Pointer(f) != nil {
		panicCPtr[L.g] = unsafe.Pointer(f)
	} else {
		delete(panicCPtr, L.g)
	}
	panicMu.Unlock()
	L.AtPanic(cFunc(unsafe.Pointer(f)))
	return C.lua_CFunction(prev)
}

var (
	panicMu   sync.Mutex
	panicCPtr = map[*globalState]unsafe.Pointer{}
)

// luaVersionNumStorage is what lua_version returns a pointer to (lua.h 5.3.4:
// const lua_Number *lua_version). Kept immortal so C may keep the pointer.
var luaVersionNumStorage = C.lua_Number(luaVersionNum)

//export lua_version
func lua_version(p *C.lua_State) *C.lua_Number {
	/* the version is a constant in PUC-Lua too; the state is not asked */
	return &luaVersionNumStorage
}

//export lua_newstate
func lua_newstate(f C.lua_Alloc, ud unsafe.Pointer) *C.lua_State {
	/* an extension that builds its own state is asking for a second
	   interpreter inside this one; there is nothing sensible to answer */
	return nil
}

//export luaL_newstate
func luaL_newstate() *C.lua_State { return nil }

// ---------------------------------------------------------------------
// stack, access, get and set
// ---------------------------------------------------------------------

//export lua_tocfunction
func lua_tocfunction(p *C.lua_State, idx C.int) C.lua_CFunction {
	L := stateOf(p)
	v := index2value(L, idxInt(idx))
	if ttisCclosure(v) && clCvalue(v).cFuncPtr != nil {
		return C.lua_CFunction(clCvalue(v).cFuncPtr)
	}
	return nil
}

//export lua_tothread
func lua_tothread(p *C.lua_State, idx C.int) *C.lua_State {
	L := stateOf(p).ToThread(idxInt(idx))
	if L == nil {
		return nil
	}
	return L.statePtr()
}

//export lua_stringtonumber
func lua_stringtonumber(p *C.lua_State, s *C.char) C.size_t {
	L := stateOf(p)
	src := C.GoString(s)
	if !strStringToNumber(L, src) {
		return 0 /* not a number: nothing pushed, as in C */
	}
	/* C answers one more than the characters it used, because 0 means
	   "not a number" and a numeral is never empty.  This port's parser
	   takes the whole string or nothing, so every character was used. */
	return C.size_t(len(src) + 1)
}

//export lua_rawgetp
func lua_rawgetp(p *C.lua_State, idx C.int, k unsafe.Pointer) C.int {
	return C.int(stateOf(p).RawGetP(idxInt(idx), k))
}

//export lua_rawsetp
func lua_rawsetp(p *C.lua_State, idx C.int, k unsafe.Pointer) {
	stateOf(p).RawSetP(idxInt(idx), k)
}

//export lua_getuservalue
func lua_getuservalue(p *C.lua_State, idx C.int) C.int {
	return C.int(stateOf(p).GetUserValue(idxInt(idx), 1))
}

//export lua_setuservalue
func lua_setuservalue(p *C.lua_State, idx C.int) {
	stateOf(p).SetUserValue(idxInt(idx), 1)
}

//export lua_pushthread
func lua_pushthread(p *C.lua_State) C.int { return cBool(stateOf(p).PushThread()) }

// ---------------------------------------------------------------------
// calls, coroutines, dumps
// ---------------------------------------------------------------------

//export lua_callk
func lua_callk(p *C.lua_State, nargs, nresults C.int, ctx C.lua_KContext, k C.lua_KFunction) {
	L := stateOf(p)
	/* C's lua_callk: a continuation is only possible in a thread that
	   can yield, and asking for one is what makes the call yieldable.
	   It is saved on the caller's own frame, because that is the frame
	   the continuation belongs to. */
	if k != nil && L.IsYieldable() {
		ci := L.ci
		ci.cK = unsafe.Pointer(k)
		ci.cCtx = int64(ctx)
		L.CallK(int(nargs), int(nresults))
		ci.cK = nil
		cdlSyncOut(L, p)
		return
	}
	L.Call(int(nargs), int(nresults))
	cdlSyncOut(L, p)
}

//export lua_pcallk
func lua_pcallk(p *C.lua_State, nargs, nresults, msgh C.int, ctx C.lua_KContext,
	k C.lua_KFunction) C.int {
	L := stateOf(p)
	if k != nil && L.IsYieldable() {
		/* C's lua_pcallk with a continuation: the call is already
		   protected by 'resume', so it is made yieldable and left
		   unprotected -- an error is recovered right here, which is
		   what ldo.c's 'findpcall' + 'finishpcallk' do for the same
		   case.  C never comes back from the yield; here it does, and
		   the C function calls the continuation itself with the status
		   this returns. */
		ci := L.ci
		if int(nresults) > int(nargs)+1 {
			L.checkStack(int(nresults) - (int(nargs) + 1))
		}
		funcIdx := L.top - (int(nargs) + 1)
		var ef int
		if msgh != 0 {
			ef = L.indexToStack(int(msgh))
			if ef <= L.ci.funcIdx || ef >= L.top {
				panic("invalid stack index for error handler")
			}
		}
		ci.cK = unsafe.Pointer(k)
		ci.cCtx = int64(ctx)
		ci.oldErrFunc = L.errfunc
		L.errfunc = ef
		setoah(&ci.callstatus, L.allowhook)
		ci.callstatus |= CIST_YPCALL
		ci.ypcall = true
		status := LUA_OK
		n0 := L.nYields
		savedLocal := L.nCcalls - L.baseCcalls
		func() {
			L.errorJmp++ /* C: resume's errorJmp covers this unprotected call */
			defer func() {
				L.errorJmp--
				r := recover()
				if r == nil {
					return
				}
				switch x := r.(type) {
				case *yieldAbort, *migrateAbort, *closeSignal:
					panic(x)
				case *luaError:
					L.nCcalls = L.baseCcalls + savedLocal
					status = x.status
					if L.top >= len(L.stack) {
						L.reallocStack(len(L.stack) + EXTRA_STACK)
					}
					L.stack[L.top] = x.value
					L.top++
				default:
					L.nCcalls = L.baseCcalls + savedLocal
					status = LUA_ERRRUN
					if L.top >= len(L.stack) {
						L.reallocStack(len(L.stack) + EXTRA_STACK)
					}
					var v Value
					setsvalue(&v, luaS_newlstr(L, fmt.Sprintf("%v", r)))
					L.stack[L.top] = v
					L.top++
				}
			}()
			luaD_call(L, funcIdx, int(nresults))
		}()
		ci.ypcall = false
		ci.callstatus &^= CIST_YPCALL
		L.errfunc = ci.oldErrFunc
		if status == LUA_OK && L.nYields != n0 {
			/* C's finishpcallk: the call was interrupted by a yield,
			   and that is the status the continuation hears about --
			   even though the callee then went on to finish normally. */
			status = LUA_YIELD
		}
		if status != LUA_OK && status != LUA_YIELD {
			/* ldo.c finishpcall: unwind to this frame, close upvalues,
			   leave the error object where results would have been. */
			L.ci = ci
			L.allowhook = getoah(ci.callstatus)
			L.nny = 0
			luaF_close(L, funcIdx)
			luaD_seterrorobj(L, status, funcIdx)
			L.shrinkStack()
		} else {
			ci.cK = nil /* the call did not yield */
		}
		adjustresults(L, int(nresults))
		cdlSyncOut(L, p)
		return C.int(status)
	}
	st := C.int(L.PCall(int(nargs), int(nresults), int(msgh)))
	cdlSyncOut(L, p)
	return st
}

//export lua_yieldk
func lua_yieldk(p *C.lua_State, nresults C.int, ctx C.lua_KContext, k C.lua_KFunction) C.int {
	L := stateOf(p)
	if k != nil {
		L.ci.cK = unsafe.Pointer(k)
		L.ci.cCtx = int64(ctx)
	} else {
		L.ci.cK = nil
	}
	/* (*State).Yield parks cgo depth via yieldParkHook only after passing
	   all yieldability checks. */
	return C.int(L.Yield(int(nresults)))
}

//export lua_yield
func lua_yield(p *C.lua_State, nresults C.int) C.int {
	L := stateOf(p)
	L.ci.cK = nil
	return C.int(L.Yield(int(nresults)))
}

func init() {
	/* The only place a C function pointer can be called from. */
	callContinuation = func(L *State, ci *CallInfo, status int) int {
		k := C.lua_KFunction(ci.cK)
		p := L.statePtr()
		slot, prev := cgoEnterState(L, p)
		wasActive := p.active
		p.active = 1
		cdlSyncOut(L, p)
		defer func() {
			p.active = wasActive
			p.synced = 0
			cgoLeaveFunc(L, slot, prev)
		}()
		n := int(C.cdl_call_kfunction(k, p, C.int(status),
			C.lua_KContext(ci.cCtx)))
		if p.op_len > 0 {
			cdlFlushTape(L, p)
		}
		return n
	}
	cgoOnQuiet = func() {
		if !cgoArDirty.Load() {
			return
		}
		cgoArMu.Lock()
		clear(cgoArs)
		cgoArDirty.Store(false)
		cgoArMu.Unlock()
	}
}

//export lua_resume
func lua_resume(p *C.lua_State, from *C.lua_State, nargs C.int) C.int {
	L := stateOf(p)
	var f *State
	if from != nil {
		f = stateOf(from)
	}
	/* Lua 5.3.4: results stay on L; callers use lua_gettop. No nresults out-param. */
	return C.int(L.Resume(f, int(nargs)))
}

//export lua_status
func lua_status(p *C.lua_State) C.int {
	return C.int(stateOf(p).Status())
}

//export lua_isyieldable
func lua_isyieldable(p *C.lua_State) C.int { return cBool(stateOf(p).IsYieldable()) }

//export lua_xmove
func lua_xmove(from, to *C.lua_State, n C.int) {
	stateOf(to).XMove(stateOf(from), int(n))
}

//export lua_dump
func lua_dump(p *C.lua_State, writer C.lua_Writer, data unsafe.Pointer, strip C.int) C.int {
	L := stateOf(p)
	if writer == nil {
		return 1 /* nowhere to write: as C, which would crash instead */
	}
	status := luaDump(L, func(_ *State, b []byte) int {
		if len(b) == 0 {
			return 0
		}
		cbytes := C.CBytes(b)
		defer C.free(cbytes)
		cgoEnter()
		defer cgoLeave()
		return int(C.cdl_call_writer(writer, p, cbytes, C.size_t(len(b)), data))
	}, strip != 0)
	/* C pops nothing; the function stays on the stack */
	return C.int(status)
}

// ---------------------------------------------------------------------------
// hooks and the debug API
// ---------------------------------------------------------------------

//export lua_sethook
func lua_sethook(p *C.lua_State, f C.lua_Hook, mask, count C.int) {
	L := stateOf(p)
	if f == nil || mask == 0 {
		L.cHook = nil
		L.SetHook(nil, int(mask), int(count))
		return
	}
	L.SetHook(func(L *State, ar *dbAr) {
		var cAr C.lua_Debug
		putAr(&cAr, ar)
		fillDebug(&cAr, ar)
		p := L.statePtr()
		slot, prev := cgoEnterState(L, p)
		wasActive := p.active
		p.active = 1
		cdlSyncOut(L, p)
		defer func() {
			if p.op_len > 0 {
				cdlFlushTape(L, p)
			}
			p.active = wasActive
			p.synced = 0
			cgoArMu.Lock()
			delete(cgoArs, uintptr(unsafe.Pointer(&cAr)))
			cgoArMu.Unlock()
			cgoLeaveFunc(L, slot, prev)
			runtime.KeepAlive(&cAr)
		}()
		C.cdl_call_hook(f, p, &cAr)
	}, int(mask), int(count))
	L.cHook = unsafe.Pointer(f)
}

//export lua_gethook
func lua_gethook(p *C.lua_State) C.lua_Hook {
	L := stateOf(p)
	if !L.hookExternal || L.cHook == nil {
		return nil
	}
	return C.lua_Hook(L.cHook)
}

//export lua_gethookmask
func lua_gethookmask(p *C.lua_State) C.int { return C.int(stateOf(p).GetHookMask()) }

//export lua_gethookcount
func lua_gethookcount(p *C.lua_State) C.int { return C.int(stateOf(p).GetHookCount()) }

// cgoArs ties a C lua_Debug to the port's own activation record. C
// hands the same pointer to lua_getstack and then to lua_getinfo and
// lua_getlocal, so the address of the record is the key.
var (
	cgoArMu    sync.Mutex
	cgoArs     = map[uintptr]*dbAr{}
	cgoArDirty atomic.Bool
)

func putAr(c *C.lua_Debug, ar *dbAr) {
	cgoArMu.Lock()
	cgoArs[uintptr(unsafe.Pointer(c))] = ar
	cgoArDirty.Store(true)
	cgoArMu.Unlock()
}

func getAr(c *C.lua_Debug) *dbAr {
	if c == nil {
		return nil
	}
	cgoArMu.Lock()
	ar := cgoArs[uintptr(unsafe.Pointer(c))]
	cgoArMu.Unlock()
	return ar
}

// fillDebug copies the port's activation record into the fields of a C
// lua_Debug, which is what an extension reads.
func fillDebug(c *C.lua_Debug, ar *dbAr) {
	if c == nil || ar == nil {
		return
	}
	c.event = C.int(ar.event)
	if ar.namewhat == "" {
		c.name = nil
	} else {
		c.name = keepCStr(ar.name)
	}
	c.namewhat = keepCStr(ar.namewhat)
	c.what = keepCStr(ar.what)
	c.source = keepCStr(ar.source)
	c.currentline = C.int(ar.currentline)
	c.linedefined = C.int(ar.linedefined)
	c.lastlinedefined = C.int(ar.lastlinedefined)
	c.nups = C.uchar(ar.nups)
	c.nparams = C.uchar(ar.nparams)
	c.isvararg = boolChar(ar.isvararg)
	c.istailcall = boolChar(ar.istailcall)
	copyCStr(&c.short_src[0], ar.shortSrc, CDL_IDSIZE)
	/* i_ci is private to the host. The activation record is found from
	   the address of the lua_Debug C passed in, not from a handle that
	   would pin ar for the rest of the process. */
	c.i_ci = nil
}

// keepCStr answers a NUL-terminated copy of s. Debug records point at it
// and C may keep the pointer, so equal strings share one immortal copy
// instead of allocating a fresh one on every hook event.
func keepCStr(s string) *C.char { return internCStr(s) }

func boolChar(b bool) C.char {
	if b {
		return 1
	}
	return 0
}

func copyCStr(dst *C.char, s string, size int) {
	cs := C.CString(s)
	defer C.free(unsafe.Pointer(cs))
	C.cdl_copy_str(dst, cs, C.size_t(len(s)), C.size_t(size))
}

//export lua_getstack
func lua_getstack(p *C.lua_State, level C.int, ar *C.lua_Debug) C.int {
	if ar == nil {
		return 0
	}
	var db dbAr
	if !dbGetStack(stateOf(p), int(level), &db) {
		return 0
	}
	putAr(ar, &db)
	fillDebug(ar, &db)
	return 1
}

//export lua_getinfo
func lua_getinfo(p *C.lua_State, what *C.char, ar *C.lua_Debug) C.int {
	if ar == nil || what == nil {
		return 0
	}
	w := C.GoString(what)
	db := getAr(ar)
	var localDB dbAr
	if db == nil {
		if len(w) > 0 && w[0] == '>' {
			db = &localDB
		} else {
			return 0
		}
	}
	if !dbGetInfo(stateOf(p), w, db) {
		return 0
	}
	fillDebug(ar, db)
	return 1
}

//export lua_getlocal
func lua_getlocal(p *C.lua_State, ar *C.lua_Debug, n C.int) *C.char {
	L := stateOf(p)
	if ar == nil {
		name := L.GetLocal(nil, int(n))
		if name == "" {
			return nil
		}
		return keepCStr(name)
	}
	db := getAr(ar)
	if db == nil {
		return nil
	}
	/* dbGetLocal pushes the value and answers its name */
	name := dbGetLocal(L, db, int(n))
	if name == "" {
		return nil
	}
	return keepCStr(name)
}

//export lua_setlocal
func lua_setlocal(p *C.lua_State, ar *C.lua_Debug, n C.int) *C.char {
	db := getAr(ar)
	if db == nil {
		return nil
	}
	name := dbSetLocal(stateOf(p), db, int(n))
	if name == "" {
		return nil
	}
	return keepCStr(name)
}

//export lua_upvalueid
func lua_upvalueid(p *C.lua_State, fidx, n C.int) unsafe.Pointer {
	L := stateOf(p)
	v := dbUpvalueID(L, idxInt(fidx), int(n))
	if v == nil {
		return nil
	}
	return ptrOf(ptrID(v))
}

//export lua_upvaluejoin
func lua_upvaluejoin(p *C.lua_State, fidx1, n1, fidx2, n2 C.int) {
	L := stateOf(p)
	dbUpValueJoin2(L, idxInt(fidx1), int(n1), idxInt(fidx2), int(n2))
}

// ---------------------------------------------------------------------
// the rest of the auxiliary library
// ---------------------------------------------------------------------

//export luaL_checkoption
func luaL_checkoption(p *C.lua_State, arg C.int, def *C.char, lst **C.char) C.int {
	L := stateOf(p)
	var list []string
	if lst != nil {
		/* the list is NULL-terminated, as in C */
		for i := 0; ; i++ {
			entry := C.cdl_lst_at(lst, C.int(i))
			if entry == nil || *entry == nil {
				break
			}
			list = append(list, C.GoString(*entry))
		}
	}
	var name string
	if def != nil {
		name = L.OptString(int(arg), C.GoString(def))
	} else {
		name = L.CheckString(int(arg))
	}
	cname := luaCStr(name)
	for i, s := range list {
		if s == cname {
			return C.int(i)
		}
	}
	return C.int(L.ArgError(int(arg), fmt.Sprintf("invalid option '%s'", cname)))
}

//export luaL_checkudata
func luaL_checkudata(p *C.lua_State, arg C.int, tname *C.char) unsafe.Pointer {
	L := stateOf(p)
	return cdlTestUserData(L, int(arg), cStrTString(L, tname), true)
}

//export luaL_testudata
func luaL_testudata(p *C.lua_State, arg C.int, tname *C.char) unsafe.Pointer {
	L := stateOf(p)
	return cdlTestUserData(L, int(arg), cStrTString(L, tname), false)
}

//export luaL_newmetatable
func luaL_newmetatable(p *C.lua_State, tname *C.char) C.int {
	L := stateOf(p)
	ts := cStrTString(L, tname)
	if auxgetts(L, &L.g.registry, ts) != LUA_TNIL {
		return 0 /* name already in use */
	}
	L.Pop(1)
	L.CreateTable(0, 2)
	L.checkStack(1)
	setsvalue(&L.stack[L.top], ts)
	L.top++
	L.SetField(-2, "__name")
	L.PushValue(-1)
	auxsetts(L, &L.g.registry, ts)
	return 1
}

//export luaL_setmetatable
func luaL_setmetatable(p *C.lua_State, tname *C.char) {
	L := stateOf(p)
	auxgetts(L, &L.g.registry, cStrTString(L, tname))
	L.SetMetaTable(-2)
}

//export luaL_getmetatable
func luaL_getmetatable(p *C.lua_State, tname *C.char) {
	L := stateOf(p)
	auxgetts(L, &L.g.registry, cStrTString(L, tname))
}

//export luaL_loadfilex
func luaL_loadfilex(p *C.lua_State, filename, mode *C.char) C.int {
	L := stateOf(p)
	m := "bt"
	if mode != nil {
		m = C.GoString(mode)
	}
	var err error
	if filename == nil {
		var data []byte
		if data, err = baseReadStdin(); err == nil {
			err = L.LoadBytesMode(skipFileComment(data), "=stdin", m)
		} else {
			err = &LuaError{Status: LUA_ERRFILE, Message: ioFileError("read", "stdin", err)}
		}
	} else {
		err = L.LoadFileMode(C.GoString(filename), m)
	}
	return C.int(cdlLoadStatus(L, err))
}

//export luaL_loadfile
func luaL_loadfile(p *C.lua_State, filename *C.char) C.int {
	return luaL_loadfilex(p, filename, nil)
}

//export luaL_fileresult
func luaL_fileresult(p *C.lua_State, stat C.int, fname *C.char) C.int {
	en := int(C.cdl_get_errno())
	L := stateOf(p)
	if stat != 0 {
		L.PushBoolean(true)
		return 1
	}
	L.PushNil()
	errStr := "unknown error"
	if en != 0 {
		if cs := C.cdl_strerror(C.int(en)); cs != nil {
			errStr = C.GoString(cs)
		}
	}
	if fname != nil {
		L.PushString(C.GoString(fname) + ": " + errStr)
	} else {
		L.PushString(errStr)
	}
	L.PushInteger(int64(en))
	return 3
}

//export luaL_execresult
func luaL_execresult(p *C.lua_State, stat C.int) C.int {
	L := stateOf(p)
	var code C.int
	kind := int(C.cdl_decode_waitstatus(stat, &code))
	what := "exit"
	if kind == 2 {
		what = "signal"
	}
	if kind == 0 {
		L.PushBoolean(true)
	} else {
		L.PushNil()
	}
	L.PushString(what)
	L.PushInteger(int64(code))
	return 3
}

//export luaL_gsub
func luaL_gsub(p *C.lua_State, s, patt, repl *C.char) *C.char {
	L := stateOf(p)
	L.GSub(C.GoString(s), C.GoString(patt), C.GoString(repl))
	return lua_tolstring(p, -1, nil)
}

//export luaL_openlib
func luaL_openlib(p *C.lua_State, libname *C.char, l *C.luaL_Reg, nup C.int) {
	L := stateOf(p)
	if libname != nil {
		name := C.GoString(libname)
		L.GetSubTable(LUA_REGISTRYINDEX, pkLoadedTable)
		L.GetField(-1, name)
		if !L.IsTable(-1) {
			L.Pop(1)
			L.PushGlobalTable()
			if L.GetField(-1, name) != LUA_TTABLE {
				L.Pop(2)
				L.NewTable()
				L.PushGlobalTable()
				L.PushValue(-2)
				L.SetField(-2, name)
				L.Pop(1)
			} else {
				L.Remove(-2)
			}
			L.PushValue(-1)
			L.SetField(-3, name)
		}
		L.Remove(-2)
		L.Insert(-(int(nup) + 1))
	}
	luaL_setfuncs(p, l, nup)
}

//export luaL_openlibs
func luaL_openlibs(p *C.lua_State) { stateOf(p).OpenLibs() }

// The luaopen_* of the standard libraries.  They belong to the exported
// surface for the same reason luaL_openlibs does: an extension that is
// linked into the host instead of dlopen'd, or a host that opens one
// library by hand with luaL_requiref, reaches them by name.  Each one
// is the Go opener of the same library, which is what OpenLibs calls.
//
//export luaopen_base
func luaopen_base(p *C.lua_State) C.int { return C.int(OpenBase(stateOf(p))) }

//export luaopen_coroutine
func luaopen_coroutine(p *C.lua_State) C.int { return C.int(OpenCoroutine(stateOf(p))) }

//export luaopen_table
func luaopen_table(p *C.lua_State) C.int { return C.int(OpenTable(stateOf(p))) }

//export luaopen_io
func luaopen_io(p *C.lua_State) C.int { return C.int(OpenIO(stateOf(p))) }

//export luaopen_os
func luaopen_os(p *C.lua_State) C.int { return C.int(OpenOS(stateOf(p))) }

//export luaopen_string
func luaopen_string(p *C.lua_State) C.int { return C.int(OpenString(stateOf(p))) }

//export luaopen_utf8
func luaopen_utf8(p *C.lua_State) C.int { return C.int(OpenUTF8(stateOf(p))) }

//export luaopen_bit32
func luaopen_bit32(p *C.lua_State) C.int { return C.int(OpenBit32(stateOf(p))) }

//export luaopen_math
func luaopen_math(p *C.lua_State) C.int { return C.int(OpenMath(stateOf(p))) }

//export luaopen_debug
func luaopen_debug(p *C.lua_State) C.int { return C.int(OpenDebug(stateOf(p))) }

//export luaopen_package
func luaopen_package(p *C.lua_State) C.int { return C.int(OpenPackage(stateOf(p))) }

// ---------------------------------------------------------------------
// the callbacks cdlbridge.c uses: the four variadic functions, once
// their arguments have been collected
// ---------------------------------------------------------------------

//export cdl_pushlstring_cb
func cdl_pushlstring_cb(p *C.lua_State, s *C.char, n C.size_t) *C.char {
	L := stateOf(p)
	if s == nil || n == 0 {
		return cdlPushCBytes(L, nil)
	}
	/* The pointer C keeps is the string's own copy, not the scratch
	   buffer lua_pushfstring formatted into. */
	return cdlPushCBytes(L, unsafe.Slice((*byte)(unsafe.Pointer(s)), int(n)))
}

//export cdl_error_prepare_cb
func cdl_error_prepare_cb(p *C.lua_State, s *C.char) {
	L := stateOf(p)
	L.Where2(1)
	L.PushString(C.GoString(s))
	L.Concat(2)
}

//export cdl_error_prepare_len_cb
func cdl_error_prepare_len_cb(p *C.lua_State, s *C.char, n C.size_t) {
	L := stateOf(p)
	L.Where2(1)
	L.PushString(C.GoStringN(s, C.int(n)))
	L.Concat(2)
}

//export cdl_error_badopt_cb
func cdl_error_badopt_cb(p *C.lua_State, opt C.int) {
	L := stateOf(p)
	L.Where2(1)
	ts := pushfString(L, "invalid option '%%%c' to 'lua_pushfstring'", int(opt))
	L.checkStack(1)
	setsvalue(&L.stack[L.top], ts)
	L.top++
	L.Concat(2)
}

//export cdl_error_throw_cb
func cdl_error_throw_cb(p *C.lua_State) C.int {
	stateOf(p).Error()
	return 0
}

//export cdl_runerror_cb
func cdl_runerror_cb(p *C.lua_State, s *C.char) C.int {
	/* luaG_runerror for the "invalid option" of lua_pushfstring */
	stateOf(p).Error2("%s", C.GoString(s))
	return 0
}

//export cdl_badopt_cb
func cdl_badopt_cb(p *C.lua_State, opt C.int) C.int {
	luaG_runerror(stateOf(p), "invalid option '%%%c' to 'lua_pushfstring'", int(opt))
	return 0
}

//export cdl_gc_cb
func cdl_gc_cb(p *C.lua_State, what, a1, a2, a3 C.int) C.int {
	L := stateOf(p)
	if L.g.gcInFinalizer {
		if what == luaGCIsRunning {
			return 0
		}
		return -1
	}
	switch what {
	case luaGCStop:
		L.g.gcStopped = true
		return 0
	case luaGCRestart:
		L.g.gcStopped = false
		return 0
	case luaGCCollect:
		L.fullCollect()
		return 0
	case luaGCCount:
		return C.int(gcCount())
	case luaGCCountB:
		/* the fractional part of "count", in bytes */
		return C.int(uint64(gcCount()*1024) % 1024)
	case luaGCStep:
		L.gcCycle()
		/* Whether the step ended a cycle, which here it always does:
		   see baseCollectGarbage for the split -- a basic step, the
		   one with no data, answers 0 in C and answers 0 here. */
		return cBool(a1 != 0)
	case luaGCSetPause:
		prev := L.g.gcPause
		L.g.gcPause = int(a1) /* a 0 is a value, as in C */
		return C.int(prev)
	case luaGCSetStepMul:
		prev := L.g.gcStepMul
		v := int(a1)
		if v < 40 {
			v = 40
		}
		L.g.gcStepMul = v
		return C.int(prev)
	case luaGCIsRunning:
		return cBool(!L.g.gcStopped)
	default:
		return -1 /* invalid option (lua_gc 5.3.4) */
	}
}

// ---------------------------------------------------------------------
// the rest of lua.h: allocator, upvalues
// ---------------------------------------------------------------------

//export lua_getallocf
func lua_getallocf(p *C.lua_State, ud *unsafe.Pointer) C.lua_Alloc {
	L := stateOf(p)
	if ud != nil {
		*ud = L.callocUD
	}
	if L.callocF != nil { /* one set by lua_setallocf */
		return C.lua_Alloc(L.callocF)
	}
	/* The state itself has no allocator -- the Go heap is it -- but one
	   has to be handed out all the same, because an extension calls the
	   pointer it gets: lpeg compiles a pattern through it. cdl_alloc is
	   PUC-Lua's own l_alloc, written in C so that it can be called. */
	return C.lua_Alloc(C.cdl_allocfn())
}

//export lua_setallocf
func lua_setallocf(p *C.lua_State, f C.lua_Alloc, ud unsafe.Pointer) {
	L := stateOf(p)
	L.callocF = unsafe.Pointer(f)
	L.callocUD = ud
}

//export lua_getupvalue
func lua_getupvalue(p *C.lua_State, funcindex, n C.int) *C.char {
	name, ok := dbGetUpvalue(stateOf(p), idxInt(funcindex), int(n))
	if !ok {
		return nil
	}
	/* C answers "" for a C closure, which has no upvalue names */
	return keepCStr(name)
}

//export lua_setupvalue
func lua_setupvalue(p *C.lua_State, funcindex, n C.int) *C.char {
	name, ok := dbSetUpvalue(stateOf(p), idxInt(funcindex), int(n))
	if !ok {
		return nil
	}
	return keepCStr(name)
}

// ---------------------------------------------------------------------
// the rest of lauxlib.h: luaL_addgsub and luaL_buffinitsize
// ---------------------------------------------------------------------

//export luaL_addgsub
func luaL_addgsub(b *C.luaL_Buffer, s, patt, repl *C.char) {
	buf := bufEnter(b)
	if buf == nil {
		return
	}
	buf.AddGSub(C.GoString(s), C.GoString(patt), C.GoString(repl))
	bufLeave(b, buf)
}

//export luaL_buffinitsize
func luaL_buffinitsize(p *C.lua_State, b *C.luaL_Buffer, sz C.size_t) *C.char {
	luaL_buffinit(p, b)
	if b == nil {
		return nil
	}
	return luaL_prepbuffsize(b, sz) /* the block to copy into */
}
