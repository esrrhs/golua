// Translation of ldblib.c (PUC-Lua 5.3.4): the debug library.
//
// C calls the debug API of ldebug.c / lapi.c (lua_getstack, lua_getinfo,
// lua_getlocal, ...); counterparts are translated here (dbGetStack,
// dbGetInfo, ...) on top of currentLine, luaG_getfuncline,
// luaF_getlocalname, luaO_chunkid, upvalValue.
//
// 5.3.4 surface: 16 dblib entries (no setcstacklimit); getinfo default
// "flnStu"; no option 'r' / transfer info. Hooks, name/namewhat, and
// debug.debug are implemented. collectvalidlines / get|setupvalue use
// Proto sizelineinfo / sizeupvalues (not len(slice)). See
// align-wip-534-review/ldblib/NOTES.md for intentional diffs.
package core

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"unsafe"
)

// dbHookKey's address is the registry key of the hook table (C: static const int HOOKKEY = 0;
// only the address matters; used with RawGetP/RawSetP like lua_rawgetp/rawsetp).
var dbHookKey int

// hook masks (lua.h)
const (
	dbMaskCall  = 1 << 0 // LUA_MASKCALL
	dbMaskRet   = 1 << 1 // LUA_MASKRET
	dbMaskLine  = 1 << 2 // LUA_MASKLINE
	dbMaskCount = 1 << 3 // LUA_MASKCOUNT

	LUA_MASKCALL  = dbMaskCall
	LUA_MASKRET   = dbMaskRet
	LUA_MASKLINE  = dbMaskLine
	LUA_MASKCOUNT = dbMaskCount
)

// hook events (lua.h)
const (
	hookCall = iota
	hookRet
	hookLine
	hookCount
	hookTailCall

	LUA_HOOKCALL     = hookCall
	LUA_HOOKRET      = hookRet
	LUA_HOOKLINE     = hookLine
	LUA_HOOKCOUNT    = hookCount
	LUA_HOOKTAILCALL = hookTailCall
)

// Debug collects the fields of lua_Debug that the library fills in.
type Debug struct {
	event           int
	source          string
	shortSrc        string
	linedefined     int
	lastlinedefined int
	what            string
	currentline     int
	nups            int
	nparams         int
	isvararg        bool
	name            string
	namewhat        string
	istailcall      bool
	ci              *CallInfo
}

type dbAr = Debug

// ---------------------------------------------------------------------
// counterparts of the debug API (ldebug.c / lapi.c)
// ---------------------------------------------------------------------

// dbGetThread checks for an optional thread as the function's first
// argument (getthread).
func dbGetThread(L *State, arg *int) *State {
	if L.IsThread(1) {
		*arg = 1
		return L.ToThread(1)
	}
	*arg = 0
	return L /* function will operate over current thread */
}

// dbCheckStack is the 'checkstack' of ldblib.c: L1 may be in any state,
// so pushes on it must be checked.
func dbCheckStack(L, L1 *State, n int) {
	if L != L1 && !L1.CheckStack(n) {
		L.Error2("stack overflow")
	}
}

// dbGetStack is lua_getstack: it fills 'ar' with the frame at 'level'.
func dbGetStack(L *State, level int, ar *dbAr) bool {
	if level < 0 {
		return false /* invalid (negative) level */
	}
	ci := L.ci
	for level > 0 && ci != &L.baseCI {
		level--
		ci = ci.prev
	}
	if level == 0 && ci != &L.baseCI { /* level found? */
		ar.ci = ci
		return true
	}
	return false /* no such level */
}

// dbPush pushes a value that is not reachable through an API index
// (there is no lua_pushvalue for a *Value in this port).
func dbPush(L *State, v *Value) {
	L.checkStack(1)
	L.stack[L.top] = *v
	L.top++
}

// dbFindLocal is luaG_findlocal: it returns the name and the stack slot
// of the local variable at index 'n' (1-based) of a frame. An empty name
// means "no such variable".
//
// Uses currentpc = savedpc-1 like C currentpc(ci). ci.next nil-guard is defensive
// (C assumes ci->next when ci != L->ci).
func dbFindLocal(L *State, ci *CallInfo, n int) (string, int) {
	/* 5.3.4 findlocal/findvararg: varargs sit between func and base. */
	if isLua(ci) && n < 0 { /* access to vararg values? */
		cl := clLvalue(&L.stack[ci.funcIdx])
		nparams := int(cl.p.numparams)
		maxVararg := (ci.base - ci.funcIdx) - nparams
		if maxVararg <= 0 || -uint64(n) >= uint64(maxVararg) {
			return "", 0 /* no such vararg */
		}
		vn := int(-uint64(n)) /* 1-based vararg index */
		return "(*vararg)", ci.funcIdx + nparams + vn
	}
	base := ci.funcIdx + 1
	if isLua(ci) {
		base = ci.base
	}
	var name string
	if isLua(ci) {
		cl := clLvalue(&L.stack[ci.funcIdx])
		name = luaF_getlocalname(cl.p, n, ci.savedpc-1)
	}
	if name == "" { /* no 'standard' name? */
		limit := L.top
		if ci != L.ci && ci.next != nil {
			limit = ci.next.funcIdx
		}
		if limit-base >= n && n > 0 { /* is 'n' inside 'ci' stack? */
			return "(*temporary)", base + (n - 1)
		}
		return "", 0 /* no name */
	}
	return name, base + (n - 1)
}

// dbGetLocal is lua_getlocal(L, ar, n): it pushes the value of the local
// variable and returns its name ("" when there is no such variable).
func dbGetLocal(L *State, ar *dbAr, n int) string {
	ci := ar.ci
	name, slot := dbFindLocal(L, ci, n)
	if name == "" {
		return ""
	}
	dbPush(L, &L.stack[slot])
	return name
}

// dbSetLocal is lua_setlocal(L, ar, n): it pops a value from the stack
// and stores it in the local variable, returning its name.
func dbSetLocal(L *State, ar *dbAr, n int) string {
	ci := ar.ci
	name, slot := dbFindLocal(L, ci, n)
	if name == "" {
		return ""
	}
	L.stack[slot] = L.stack[L.top-1]
	L.top-- /* pop value */
	return name
}

// dbFuncInfo is funcinfo: it fills the source information of 'ar'.
func dbFuncInfo(ar *dbAr, fv *Value) {
	if fv == nil || !ttisLclosure(fv) {
		ar.source = "=[C]"
		ar.linedefined = -1
		ar.lastlinedefined = -1
		ar.what = "C"
	} else {
		p := clLvalue(fv).p
		if p.source != nil {
			ar.source = p.source.val
		} else {
			ar.source = "=?"
		}
		ar.linedefined = p.linedefined
		ar.lastlinedefined = p.lastlinedefined
		if ar.linedefined == 0 {
			ar.what = "main"
		} else {
			ar.what = "Lua"
		}
	}
	/* C: luaO_chunkid(ar->short_src, ar->source, LUA_IDSIZE). */
	ar.shortSrc = luaO_chunkid(ar.source)
}

// dbCollectValidLines is collectvalidlines: it pushes a table with the
// active lines of a function (or nil for a non-Lua function).
//
// 5.3.4 stores absolute lines in lineinfo (no abslineinfo / nextline).
func dbCollectValidLines(L *State, fv *Value) {
	if fv == nil || !ttisLclosure(fv) {
		L.PushNil()
		return
	}
	p := clLvalue(fv).p
	L.NewTable()
	/* C: for (i = 0; i < f->l.p->sizelineinfo; i++) table[lineinfo[i]] = true.
	   Use sizelineinfo (not len(lineinfo)): luac may zero sizelineinfo while
	   leaving the slice (strip debug). */
	for i := 0; i < p.sizelineinfo; i++ {
		L.PushBoolean(true)
		L.SetI(-2, int64(p.lineinfo[i]))
	}
}

// dbAuxGetInfo is auxgetinfo: it fills 'ar' according to 'what'.
func dbAuxGetInfo(L *State, what string, ar *dbAr, fv *Value, ci *CallInfo) bool {
	status := true
	for i := 0; i < len(what); i++ {
		switch what[i] {
		case 'S':
			dbFuncInfo(ar, fv)
		case 'l':
			if ci != nil && isLua(ci) {
				ar.currentline = currentLine(L, ci)
			} else {
				ar.currentline = -1
			}
		case 'u':
			ar.nups = 0
			if fv != nil {
				if ttisLclosure(fv) {
					ar.nups = clLvalue(fv).nupvalues
				} else if ttisCclosure(fv) {
					ar.nups = clCvalue(fv).nupvalues
				}
			}
			if fv == nil || !ttisLclosure(fv) {
				ar.isvararg = true
				ar.nparams = 0
			} else {
				p := clLvalue(fv).p
				ar.isvararg = p.isVararg != 0
				ar.nparams = int(p.numparams)
			}
		case 't':
			ar.istailcall = ci != nil && ci.callstatus&CIST_TAIL != 0
		case 'n':
			var name string
			ar.namewhat = getFuncName(L, ci, &name)
			if ar.namewhat == "" { /* not found */
				ar.namewhat = ""
				ar.name = ""
			} else {
				ar.name = name
			}
		case 'L', 'f': /* handled by dbGetInfo */
		default:
			status = false /* invalid option */
		}
	}
	return status
}

// dbGetInfo is lua_getinfo. With a leading '>' the function is taken
// from (and popped off) the top of the stack; otherwise it is the
// function of the frame in 'ar'.
func dbGetInfo(L *State, what string, ar *dbAr) bool {
	var fv *Value
	var ci *CallInfo
	if len(what) > 0 && what[0] == '>' {
		if L.top <= L.ci.funcIdx+1 {
			return false
		}
		ci = nil
		fv = &L.stack[L.top-1] /* get function from stack */
		what = what[1:]        /* skip the '>' */
		L.top--                /* pop function */
	} else {
		ci = ar.ci
		fv = &L.stack[ci.funcIdx]
	}
	status := dbAuxGetInfo(L, what, ar, fv, ci)
	if strings.ContainsRune(what, 'f') {
		dbPush(L, fv)
	}
	if strings.ContainsRune(what, 'L') {
		dbCollectValidLines(L, fv)
	}
	return status
}

// dbGetUpvalue is lua_getupvalue: it pushes the value of upvalue 'n' of
// the closure at 'idx' and returns its name.
func dbGetUpvalue(L *State, idx, n int) (string, bool) {
	fv := index2value(L, idx)
	switch {
	case ttisCclosure(fv):
		f := clCvalue(fv)
		if n < 1 || n > f.nupvalues {
			return "", false
		}
		dbPush(L, &f.upvalue[n-1])
		return "", true /* C closures have no upvalue names */
	case ttisLclosure(fv):
		f := clLvalue(fv)
		p := f.p
		if n < 1 || n > p.sizeupvalues { /* C: p->sizeupvalues */
			return "", false
		}
		name := "(*no name)"
		if p.upvalues[n-1].name != nil {
			name = p.upvalues[n-1].name.val
		}
		dbPush(L, upvalValue(f.upvals[n-1]))
		return name, true
	}
	return "", false /* not a closure */
}

// dbSetUpvalue is lua_setupvalue: it pops a value from the stack and
// stores it in upvalue 'n' of the closure at 'idx'.
func dbSetUpvalue(L *State, idx, n int) (string, bool) {
	fv := index2value(L, idx)
	val := L.stack[L.top-1]
	switch {
	case ttisCclosure(fv):
		f := clCvalue(fv)
		if n < 1 || n > f.nupvalues {
			return "", false
		}
		f.upvalue[n-1] = val
		L.top--
		return "", true
	case ttisLclosure(fv):
		f := clLvalue(fv)
		p := f.p
		if n < 1 || n > p.sizeupvalues { /* C: p->sizeupvalues */
			return "", false
		}
		name := "(*no name)"
		if p.upvalues[n-1].name != nil {
			name = p.upvalues[n-1].name.val
		}
		*upvalValue(f.upvals[n-1]) = val
		L.top--
		return name, true
	}
	return "", false /* not a closure */
}

// dbUpvalueID is lua_upvalueid: it returns an identity for an upvalue
// (a light userdata in C, any pointer here).
func dbUpvalueID(L *State, idx, n int) unsafe.Pointer {
	fv := index2value(L, idx)
	switch {
	case ttisCclosure(fv):
		f := clCvalue(fv)
		if n < 1 || n > f.nupvalues {
			return nil
		}
		return unsafe.Pointer(&f.upvalue[n-1])
	case ttisLclosure(fv):
		f := clLvalue(fv)
		if n < 1 || n > f.p.sizeupvalues { /* C getupvalref: p->sizeupvalues */
			return nil
		}
		return unsafe.Pointer(f.upvals[n-1])
	}
	return nil
}

// ---------------------------------------------------------------------
// library functions
// ---------------------------------------------------------------------

func dbGetRegistry(L *State) int {
	L.PushValue(LUA_REGISTRYINDEX)
	return 1
}

func dbGetMetaTable(L *State) int {
	L.CheckAny(1)
	if !L.GetMetaTable(1) {
		L.PushNil() /* no metatable */
	}
	return 1
}

func dbSetMetaTable(L *State) int {
	t := L.Type(2)
	L.ArgCheck(t == LUA_TNIL || t == LUA_TTABLE, 2, "nil or table expected")
	L.SetTop(2)
	L.SetMetaTable(1)
	return 1 /* return 1st argument */
}

func dbGetUserValue(L *State) int {
	/* ldblib.c 5.3.4: one uservalue, return it (or nil). */
	if L.Type(1) != LUA_TUSERDATA {
		L.PushNil()
		return 1
	}
	L.GetUserValue(1, 1)
	return 1
}

func dbSetUserValue(L *State) int {
	/* ldblib.c 5.3.4: setuservalue; leave userdata as the result. */
	L.CheckType(1, LUA_TUSERDATA)
	L.CheckAny(2)
	L.SetTop(2)
	L.SetUserValue(1, 1)
	return 1
}

// dbSetTabSS is settabss: t[k] = v. Note that C pushes an empty string
// as an empty string; only a NULL (the absent 'name') becomes nil.
func dbSetTabSS(L *State, k, v string) {
	L.PushString(luaCStr(v))
	L.SetField(-2, k)
}

// dbSetTabSSNull is settabss for 'ar.name', which C stores as NULL (and
// therefore pushes as nil) iff ar.namewhat == "".
func dbSetTabSSNull(L *State, k, v string, isNull bool) {
	if isNull {
		L.PushNil()
	} else {
		L.PushString(luaCStr(v))
	}
	L.SetField(-2, k)
}

func dbSetTabSI(L *State, k string, v int) {
	L.PushInteger(int64(v))
	L.SetField(-2, k)
}

func dbSetTabSB(L *State, k string, v bool) {
	L.PushBoolean(v)
	L.SetField(-2, k)
}

// dbTreatStackOption moves a result of dbGetInfo from L1 to the result
// table of L (treatstackoption).
func dbTreatStackOption(L, L1 *State, fname string) {
	if L == L1 {
		L.Rotate(-2, 1) /* exchange object and table */
	} else {
		L.XMove(L1, 1) /* move object to the "main" stack */
	}
	L.SetField(-2, fname) /* put object into table */
}

func dbGetInfoFunc(L *State) int {
	var ar dbAr
	arg := 0
	L1 := dbGetThread(L, &arg)
	options := luaCStr(L.OptString(arg+2, "flnStu")) /* 5.3.4: C const char* options */
	dbCheckStack(L, L1, 3)
	if L.IsFunction(arg + 1) { /* info about a function? */
		options = ">" + options /* add '>' to 'options' */
		L.PushValue(arg + 1)    /* move function to 'L1' stack */
		L1.XMove(L, 1)
	} else { /* stack level */
		level := int(int32(L.CheckInteger(arg + 1)))
		if !dbGetStack(L1, level, &ar) {
			L.PushNil() /* level out of range */
			return 1
		}
	}
	if !dbGetInfo(L1, options, &ar) {
		return L.ArgError(arg+2, "invalid option")
	}
	L.NewTable() /* table to collect results */
	if strings.ContainsRune(options, 'S') {
		dbSetTabSS(L, "source", ar.source) /* C settabss; source never NULL after funcinfo */
		dbSetTabSS(L, "short_src", ar.shortSrc)
		dbSetTabSI(L, "linedefined", ar.linedefined)
		dbSetTabSI(L, "lastlinedefined", ar.lastlinedefined)
		dbSetTabSS(L, "what", ar.what)
	}
	if strings.ContainsRune(options, 'l') {
		dbSetTabSI(L, "currentline", ar.currentline)
	}
	if strings.ContainsRune(options, 'u') {
		dbSetTabSI(L, "nups", ar.nups)
		dbSetTabSI(L, "nparams", ar.nparams)
		dbSetTabSB(L, "isvararg", ar.isvararg)
	}
	if strings.ContainsRune(options, 'n') {
		dbSetTabSSNull(L, "name", ar.name, ar.namewhat == "") /* nil iff ar.namewhat == "" */
		L.PushString(ar.namewhat)
		L.SetField(-2, "namewhat")
	}
	if strings.ContainsRune(options, 't') {
		dbSetTabSB(L, "istailcall", ar.istailcall)
	}
	if strings.ContainsRune(options, 'L') {
		dbTreatStackOption(L, L1, "activelines")
	}
	if strings.ContainsRune(options, 'f') {
		dbTreatStackOption(L, L1, "func")
	}
	return 1 /* return table */
}

func dbGetLocalFunc(L *State) int {
	arg := 0
	L1 := dbGetThread(L, &arg)
	nvar := int(int32(L.CheckInteger(arg + 2))) /* local-variable index */
	if L.IsFunction(arg + 1) {                  /* function argument? */
		L.PushValue(arg + 1) /* push function */
		/* information about a non-active function: the name of a
		   parameter, as it is at the start of the function */
		name := ""
		if ttisLclosure(&L.stack[L.top-1]) {
			cl := clLvalue(&L.stack[L.top-1])
			name = luaF_getlocalname(cl.p, nvar, 0)
		}
		/* 'lua_pushstring(L, NULL)' pushes nil, so an out-of-range index
		   yields nil here -- not an empty string. */
		if name == "" {
			L.PushNil()
		} else {
			L.PushString(name)
		}
		return 1 /* return only name (there is no value) */
	}
	var ar dbAr
	level := int(int32(L.CheckInteger(arg + 1)))
	if !dbGetStack(L1, level, &ar) { /* out of range? */
		return L.ArgError(arg+1, "level out of range")
	}
	dbCheckStack(L, L1, 1)
	name := dbGetLocal(L1, &ar, nvar)
	if name != "" {
		L.XMove(L1, 1)     /* move local value */
		L.PushString(name) /* push name */
		L.Rotate(-2, 1)    /* re-order */
		return 2
	}
	L.PushNil() /* no name (nor value) */
	return 1
}

func dbSetLocalFunc(L *State) int {
	arg := 0
	L1 := dbGetThread(L, &arg)
	var ar dbAr
	level := int(int32(L.CheckInteger(arg + 1)))
	nvar := int(int32(L.CheckInteger(arg + 2)))
	if !dbGetStack(L1, level, &ar) { /* out of range? */
		return L.ArgError(arg+1, "level out of range")
	}
	L.CheckAny(arg + 3)
	L.SetTop(arg + 3)
	dbCheckStack(L, L1, 1)
	L1.XMove(L, 1) /* move value to L1 */
	name := dbSetLocal(L1, &ar, nvar)
	if name == "" {
		L1.Pop(1) /* pop value (if not popped by dbSetLocal) */
		L.PushNil()
	} else {
		L.PushString(name)
	}
	return 1
}

// dbAuxUpValue gets (when 'get') or sets an upvalue of a closure
// (auxupvalue).
func dbAuxUpValue(L *State, get bool) int {
	n := int(L.CheckInteger(2))   /* upvalue index */
	L.CheckType(1, LUA_TFUNCTION) /* closure */
	var name string
	var ok bool
	if get {
		name, ok = dbGetUpvalue(L, 1, n)
	} else {
		name, ok = dbSetUpvalue(L, 1, n)
	}
	if !ok {
		return 0 /* no such upvalue: no results at all */
	}
	L.PushString(name)
	if get {
		L.Insert(-2) /* no-op if get is false */
	}
	if get {
		return 2
	}
	return 1
}

func dbGetUpValueFunc(L *State) int { return dbAuxUpValue(L, true) }
func dbSetUpValueFunc(L *State) int { L.CheckAny(3); return dbAuxUpValue(L, false) }

// dbCheckUpVal is checkupval: verify upvalue index and leave the upvalue
// on the stack (C: lua_getupvalue); callers' return counts discard it.
func dbCheckUpVal(L *State, argf, argnup int) int {
	nup := int(L.CheckInteger(argnup)) /* upvalue index */
	L.CheckType(argf, LUA_TFUNCTION)   /* closure */
	_, ok := dbGetUpvalue(L, argf, nup)
	L.ArgCheck(ok, argnup, "invalid upvalue index")
	return nup
}

func dbUpValueIDFunc(L *State) int {
	n := dbCheckUpVal(L, 1, 2)
	L.PushLightUserData(dbUpvalueID(L, 1, n))
	return 1 /* discards the upvalue left by checkupval */
}

func dbUpValueJoin(L *State) int {
	n1 := dbCheckUpVal(L, 1, 2)
	n2 := dbCheckUpVal(L, 3, 4)
	L.ArgCheck(!L.IsGoFunction(1), 1, "Lua function expected")
	L.ArgCheck(!L.IsGoFunction(3), 3, "Lua function expected")
	L.UpvalueJoin(1, n1, 3, n2)
	return 0 /* discards the two upvalues left by checkupval */
}

// ---------------------------------------------------------------------
// hooks
// ---------------------------------------------------------------------

// Nothing is remembered about a hook outside the thread it was set on.
//
// C keeps the whole of it in three fields of the lua_State -- 'hook',
// 'hookmask' and 'basehookcount' -- and 'db_gethook' reads those, for
// the thread the question was asked about.  It has to be that way for
// one reason a map of its own cannot reproduce: 'lua_newthread' copies
// all three into the new thread, so a coroutine made while a hook is
// running inherits it, and 'debug.gethook(co)' then answers the main
// thread's mask and count -- for a coroutine whose own hook was never
// set.
//
// A map keyed by the thread, which is how this used to be done, gets
// that case wrong (it answers nil for a coroutine that does have a
// hook) and pins every thread that ever had one in memory besides,
// since the map's keys are strong while C's hook table is weak ("k").

// dbHookNames are the event names passed to the hook function (ldblib.c).
var dbHookNames = []string{"call", "return", "line", "count", "tail call"}

// dbHookFunc is the hookf of ldblib.c: it calls the Lua function stored
// in the hook table for the running thread.
func dbHookFunc(L *State, ar *dbAr) {
	L.RawGetP(LUA_REGISTRYINDEX, unsafe.Pointer(&dbHookKey)) /* hook table */
	L.PushThread()
	if L.RawGet(-2) == LUA_TFUNCTION { /* is there a hook function? */
		L.PushString(dbHookNames[ar.event]) /* push event name */
		if ar.currentline >= 0 {
			L.PushInteger(int64(ar.currentline)) /* push current line */
		} else {
			L.PushNil()
		}
		/* C: lua_assert(lua_getinfo(L,"lS",ar)); release assert is ((void)0). */
		/* lua_call (not pcall): errors propagate; yield across hook is a C-call boundary. */
		L.Call(2, 0) /* call hook function */
	}
	/* leftover hook table (+ non-function) discarded when luaD_hook restores top */
}

// dbMakeMask converts a string mask into a bit mask (makemask).
func dbMakeMask(smask string, count int) int {
	mask := 0
	if strings.ContainsRune(smask, 'c') {
		mask |= dbMaskCall
	}
	if strings.ContainsRune(smask, 'r') {
		mask |= dbMaskRet
	}
	if strings.ContainsRune(smask, 'l') {
		mask |= dbMaskLine
	}
	if count > 0 {
		mask |= dbMaskCount
	}
	return mask
}

// dbUnmakeMask converts a bit mask into a string mask (unmakemask).
func dbUnmakeMask(mask int) string {
	var smask []byte
	if mask&dbMaskCall != 0 {
		smask = append(smask, 'c')
	}
	if mask&dbMaskRet != 0 {
		smask = append(smask, 'r')
	}
	if mask&dbMaskLine != 0 {
		smask = append(smask, 'l')
	}
	return string(smask)
}

func dbSetHook(L *State) int {
	arg := 0
	L1 := dbGetThread(L, &arg)
	var (
		hook  func(*State, *dbAr)
		mask  int
		count int
	)
	if L.IsNoneOrNil(arg + 1) { /* no hook? */
		L.SetTop(arg + 1)
		hook = nil
		mask = 0
		count = 0 /* turn off hooks */
	} else {
		smask := luaCStr(L.CheckString(arg + 2))
		L.CheckType(arg+1, LUA_TFUNCTION)
		count = int(int32(L.OptInteger(arg+3, 0)))
		hook = dbHookFunc
		mask = dbMakeMask(smask, count)
	}
	/* ensure hook table at registry[&HOOKKEY]; weak keys "k" */
	if L.RawGetP(LUA_REGISTRYINDEX, unsafe.Pointer(&dbHookKey)) == LUA_TNIL {
		L.CreateTable(0, 2) /* create a hook table */
		L.PushValue(-1)
		L.RawSetP(LUA_REGISTRYINDEX, unsafe.Pointer(&dbHookKey)) /* set it in position */
		L.PushString("k")
		L.SetField(-2, "__mode") /* hooktable.__mode = "k" */
		L.PushValue(-1)
		L.SetMetaTable(-2) /* setmetatable(hooktable) = hooktable */
	}
	dbCheckStack(L, L1, 1)
	L1.PushThread()
	L.XMove(L1, 1)       /* key (thread) */
	L.PushValue(arg + 1) /* value (hook function) */
	L.RawSet(-3)         /* hooktable[L1] = new Lua hook */
	L1.setHook(hook, mask, count)
	return 0
}

func dbGetHook(L *State) int {
	arg := 0
	L1 := dbGetThread(L, &arg)
	mask := int(L1.hookmask) /* lua_gethookmask(L1) */
	if L1.hook == nil {      /* no hook? */
		L.PushNil()
	} else if L1.hookExternal { /* external hook (C: hook != hookf) */
		L.PushString("external hook")
	} else { /* hook table must exist */
		L.RawGetP(LUA_REGISTRYINDEX, unsafe.Pointer(&dbHookKey))
		dbCheckStack(L, L1, 1)
		L1.PushThread()
		L.XMove(L1, 1)
		L.RawGet(-2) /* 1st result = hooktable[L1] */
		L.Remove(-2) /* remove hook table */
	}
	L.PushString(dbUnmakeMask(mask))       /* 2nd result = mask */
	L.PushInteger(int64(L1.basehookcount)) /* 3rd result = count */
	return 3                               /* always three results (ldblib.c) */
}

// dbDebugFunc is 'db_debug': a prompt on stderr, one command per line
// from stdin, and 'cont' -- or the end of input -- to leave.  Nothing
// about it is interactive in the terminal sense: it is a loop over
// standard input, which is why it can be driven from a pipe, and why
// leaving it out was only ever a missing function and not a design
// decision.
func dbDebugFunc(L *State) int {
	for {
		fmt.Fprint(os.Stderr, dbDebugPrompt)
		line, err := dbReadCommandUnbuffered()
		if err != nil || line == "cont\n" {
			return 0
		}
		if lerr := L.LoadBytes([]byte(luaCStr(line)), "=(debug command)"); lerr != nil {
			fmt.Fprintf(os.Stderr, "%s\n", lerr.Error())
		} else if L.PCall(0, 0, 0) != LUA_OK {
			msg, ok := L.ToString(-1)
			if !ok {
				msg = "(null)"
			}
			fmt.Fprintf(os.Stderr, "%s\n", msg)
		}
		L.SetTop(0) /* remove eventual returns */
	}
}

const (
	dbDebugPrompt = "lua_debug> "
	/* C's fgets reads into a 250-byte buffer, so a command longer
	   than 249 characters arrives in pieces and each piece is a
	   command of its own. */
	dbDebugLine = 250
)

// dbReadCommandUnbuffered reads at most dbDebugLine-1 bytes from os.Stdin
// without over-buffering past '\n' so subsequent io.stdin reads are preserved.
func dbReadCommandUnbuffered() (string, error) {
	var b []byte
	var one [1]byte
	for len(b) < dbDebugLine-1 {
		n, err := os.Stdin.Read(one[:])
		if n > 0 {
			b = append(b, one[0])
			if one[0] == '\n' {
				break
			}
		}
		if err != nil {
			if len(b) == 0 {
				return "", err
			}
			break /* a last line with no newline in it */
		}
	}
	return string(b), nil
}

// dbReadCommand is kept for any internal test helpers calling it on bufio.Reader.
func dbReadCommand(in *bufio.Reader) (string, error) {
	var b []byte
	for len(b) < dbDebugLine-1 {
		c, err := in.ReadByte()
		if err != nil {
			if len(b) == 0 {
				return "", err
			}
			break /* a last line with no newline in it */
		}
		b = append(b, c)
		if c == '\n' {
			break
		}
	}
	return string(b), nil
}

func dbTraceback(L *State) int {
	arg := 0
	L1 := dbGetThread(L, &arg)
	msg, ok := L.ToString(arg + 1)
	if ok || L.IsNoneOrNil(arg+1) {
		level := int64(1)
		if L != L1 {
			level = 0
		}
		L.Traceback(L1, msg, ok, int(int32(L.OptInteger(arg+2, level))))
	} else {
		L.PushValue(arg + 1) /* return it untouched */
	}
	return 1
}

// ---------------------------------------------------------------------
// registration (ldblib.c dblib[] — Lua 5.3.4 has no setcstacklimit)
// ---------------------------------------------------------------------

var dbFuncs = []Reg{
	{Name: "debug", Func: dbDebugFunc},
	{Name: "getuservalue", Func: dbGetUserValue},
	{Name: "gethook", Func: dbGetHook},
	{Name: "getinfo", Func: dbGetInfoFunc},
	{Name: "getlocal", Func: dbGetLocalFunc},
	{Name: "getregistry", Func: dbGetRegistry},
	{Name: "getmetatable", Func: dbGetMetaTable},
	{Name: "getupvalue", Func: dbGetUpValueFunc},
	{Name: "upvaluejoin", Func: dbUpValueJoin},
	{Name: "upvalueid", Func: dbUpValueIDFunc},
	{Name: "setuservalue", Func: dbSetUserValue},
	{Name: "sethook", Func: dbSetHook},
	{Name: "setlocal", Func: dbSetLocalFunc},
	{Name: "setmetatable", Func: dbSetMetaTable},
	{Name: "setupvalue", Func: dbSetUpValueFunc},
	{Name: "traceback", Func: dbTraceback},
}

// OpenDebug opens the debug library (luaopen_debug).
func OpenDebug(L *State) int {
	L.NewLib(dbFuncs)
	return 1
}
