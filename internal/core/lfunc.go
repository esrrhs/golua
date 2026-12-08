// Translation of lfunc.h / lfunc.c (PUC-Lua 5.3.4).
//
// Upvalues keep a stack index instead of a pointer, because the Go stack
// slice may be reallocated. Open list is a slice sorted by ascending stack
// index (C: descending TValue* linked list); close walks from the high end.
//
// Header macros (lfunc.h) not defined here:
//
//	MAXUPVAL (255)     → lopcodes.go (relocated; same value)
//	sizeCclosure /
//	sizeLclosure       → N/A under Go slice allocation
//	isintwups(L)       → omitted (twups / Go GC)
//	upisopen(up)       → uv.open; uv.ptr ≡ C UpVal.v
package core

import "unsafe"

// UpVal is an upvalue: either open (pointing to a stack slot) or closed.
// C (lfunc.h): TValue *v + refcount + union { open{next,touched} | value }.
// Go keeps idx for close/realloc (C adjusts pointers in correctstack) and a
// direct ptr matching C's v, so the VM hot path does not re-index the stack.
// No refcount / twups (Go GC).
type UpVal struct {
	open bool // ≡ upisopen: true while value lives in L.stack[idx]
	idx  int  // stack index while open (C: v → StkId)
	L    *State
	ptr  *Value // C UpVal.v: &L.stack[idx] when open, &v when closed
	v    Value  // closed slot (C: u.value)
}

// CClosure is a Go function with upvalues (counterpart of a C closure).
// Light C functions (LUA_VLCF) still exist in the type system; the usual
// PushGoFunc / PushGoClosure path wraps every GoFunc in a CClosure because
// Go functions are not comparable and cannot be used as table keys.
type CClosure struct {
	nupvalues int
	f         GoFunc
	cFuncPtr  unsafe.Pointer // non-nil for C extension functions pushed via cgo
	upvalue   []Value
}

// LClosure is a Lua function with upvalues.
type LClosure struct {
	nupvalues int
	p         *Proto
	upvals    []*UpVal
}

// luaF_newproto creates a new prototype (lfunc.c).
// &Proto{} zero-value matches C's explicit NULL/0 field init
// (k, p, code, cache, lineinfo, locvars, upvalues, source, sizes, params).
func luaF_newproto(L *State) *Proto { return &Proto{} }

// luaF_newCclosure creates a closure for a Go function (lfunc.c).
// Go nil-fills upvalue slots (C leaves them uninitialized until caller fills).
func luaF_newCclosure(L *State, nupvals int) *CClosure {
	cl := &CClosure{nupvalues: nupvals}
	if nupvals > 0 {
		cl.upvalue = make([]Value, nupvals)
		for i := 0; i < nupvals; i++ {
			setnilvalue(&cl.upvalue[i]) /* LUA_TNIL==0; make already zeros — explicit */
		}
	}
	return cl
}

// Single-allocation LClosure + inline upval backing (opt166).
// LClosure is 40B (48B Go size class), so lClosureUp1 fits in the exact same
// 48B class with zero extra memory while halving heap allocations & GC objects.
type lClosureUp1 struct {
	cl LClosure
	up [1]*UpVal
}
type lClosureUp2 struct {
	cl LClosure
	up [2]*UpVal
}
type lClosureUp4 struct {
	cl LClosure
	up [4]*UpVal
}
type lClosureUp8 struct {
	cl LClosure
	up [8]*UpVal
}

// luaF_newLclosure creates a Lua closure (lfunc.c).
// C: p = NULL; while (n--) c->upvals[n] = NULL. Go zero-value p is nil.
func luaF_newLclosure(L *State, nupvals int) *LClosure {
	switch {
	case nupvals == 0:
		return &LClosure{}
	case nupvals == 1:
		a := &lClosureUp1{}
		a.cl.nupvalues = 1
		a.cl.upvals = a.up[:]
		return &a.cl
	case nupvals == 2:
		a := &lClosureUp2{}
		a.cl.nupvalues = 2
		a.cl.upvals = a.up[:]
		return &a.cl
	case nupvals <= 4:
		a := &lClosureUp4{}
		a.cl.nupvalues = nupvals
		a.cl.upvals = a.up[:nupvals]
		return &a.cl
	case nupvals <= 8:
		a := &lClosureUp8{}
		a.cl.nupvalues = nupvals
		a.cl.upvals = a.up[:nupvals]
		return &a.cl
	default:
		cl := &LClosure{nupvalues: nupvals}
		cl.upvals = make([]*UpVal, nupvals) /* C: while (n--) c->upvals[n] = NULL */
		return cl
	}
}

/*
** fill a closure with new closed upvalues
 */
// luaF_initupvals (lfunc.c). Omits C refcount=1 (Go GC).
func luaF_initupvals(L *State, cl *LClosure) {
	for i := 0; i < cl.nupvalues; i++ {
		uv := &UpVal{open: false} /* make it closed: value lives in uv.v */
		setnilvalue(&uv.v)
		uv.ptr = &uv.v
		cl.upvals[i] = uv
	}
}

/*
** Find and reuse, or create if it does not exist, an upvalue at the given level.
** C walks a descending TValue* open list (v >= level); Go scans an ascending
** index slice and inserts to keep sort. Omits refcount/touched/twups (Go GC).
 */
func luaF_findupval(L *State, level int) *UpVal {
	i := 0
	for i < len(L.openupval) && L.openupval[i].idx < level {
		i++
	}
	if i < len(L.openupval) && L.openupval[i].idx == level {
		return L.openupval[i] /* found a corresponding upvalue */
	}
	/* not found: create a new upvalue */
	uv := &UpVal{open: true, idx: level, L: L}
	uv.ptr = &L.stack[level]
	L.openupval = append(L.openupval, nil)
	copy(L.openupval[i+1:], L.openupval[i:])
	L.openupval[i] = uv
	return uv
}

/*
** Close all open upvalues at or above 'level' (lfunc.c, Lua 5.3.4).
** Ascending index slice: walk from the high end ≡ C head of descending list.
** Omits C refcount==0 free and luaC_upvalbarrier (Go GC).
** No luaF_closeupval / luaF_unlinkupval — those are Lua 5.4 APIs, purged here.
 */
func luaF_close(L *State, level int) {
	for len(L.openupval) > 0 {
		last := len(L.openupval) - 1
		uv := L.openupval[last]
		if uv.idx < level {
			break
		}
		uv.v = L.stack[uv.idx] /* move value to upvalue slot */
		uv.ptr = &uv.v         /* now current value lives here */
		uv.open = false
		uv.L = nil
		L.openupval[last] = nil /* do not pin closed UpVal in backing slice */
		L.openupval = L.openupval[:last]
	}
}

/*
** Look for n-th local variable at pc in function f.
** Returns "" if not found (C: NULL).
** Uses f.sizelocvars (C: f->sizelocvars), not len(f.locvars).
 */
func luaF_getlocalname(f *Proto, localNumber, pc int) string {
	for i := 0; i < f.sizelocvars && f.locvars[i].startpc <= pc; i++ {
		if pc < f.locvars[i].endpc { /* is variable active? */
			localNumber--
			if localNumber == 0 {
				return f.locvars[i].varname.val
			}
		}
	}
	return "" /* not found */
}

// luaF_freeproto omitted — Go GC owns Proto / array lifetime (intentional).
