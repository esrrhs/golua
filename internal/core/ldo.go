// Translation of ldo.h / ldo.c (PUC-Lua 5.3.4), line-by-line.
//
// Intentional adaptations only (see NOTES.md):
//   - panic/recover instead of setjmp/longjmp (rawRunProtected in lstate.go)
//   - stack slots are []Value indices, not TValue* pointers
//   - Go GC (no luaC_checkGC / mark-sweep)
//   - goroutine coroutines: precallC may migrate/sync-yield (migrateAbort,
//     fastYield); resume/yield/unroll/parser live in lstate.go / lapi.go
//   - no lua_Alloc / lua_lock / lua_unlock
//   - setTraps: Go VM hook recheck after lua_sethook (5.3.4 polls hookmask)
//
// Stack sizes in luaD_* match C total (incl. EXTRA_STACK); reallocStack is usable.
package core

const (
	LUAI_MAXCCALLS = 200
)

func errorstatus(s int) bool { return s > LUA_YIELD }

// ---------------------------------------------------------------------
// Error-recovery (ldo.c)
// ---------------------------------------------------------------------

// seterrorobj is seterrorobj (ldo.c).
func seterrorobj(L *State, errcode, oldtop int) {
	switch errcode {
	case LUA_ERRMEM: /* memory error? */
		setsvalue(&L.stack[oldtop], L.g.memErrMsg) /* reuse preregistered msg. */
	case LUA_ERRERR:
		setsvalue(&L.stack[oldtop], luaS_new(L, "error in error handling"))
	default:
		L.stack[oldtop] = L.stack[L.top-1] /* error message on current top */
	}
	L.top = oldtop + 1
}

// luaD_seterrorobj is the exported name used by call sites (same as seterrorobj).
func luaD_seterrorobj(L *State, errcode, oldtop int) {
	seterrorobj(L, errcode, oldtop)
}

// luaD_throw raises an error with the given status (ldo.c 5.3.4).
//
// C: if L->errorJmp → set status + longjmp; else mark thread dead, then
// either copy error to mainthread and rethrow, or seterrorobj + g->panic
// + abort().
// Go: errorJmp nesting (rawRunProtected / resume recover) stands in for
// the longjmp chain; unprotected path calls atpanic then panics (abort
// stand-in). Mainthread rethrow omitted — coroutine errors are recovered
// on the running thread (goroutine SPEC; see NOTES).
func luaD_throw(L *State, errcode int) {
	var v Value
	if L.top > 0 {
		v = L.stack[L.top-1]
	} else {
		setnilvalue(&v)
	}
	if L.errorJmp > 0 { /* thread has an error handler? */
		panic(&luaError{status: errcode, value: v}) /* LUAI_THROW */
	}
	/* thread has no error handler */
	L.status = byte(errcode) /* mark it as dead */
	g := L.g
	if g != nil && g.mainthread != nil && g.mainthread != L && g.mainthread.errorJmp > 0 {
		/* ldo.c: main thread has a handler; copy error object and re-throw there */
		mt := g.mainthread
		if mt.top >= len(mt.stack) {
			mt.reallocStack(len(mt.stack) + EXTRA_STACK)
		}
		mt.stack[mt.top] = v
		mt.top++
		panic(&luaError{status: errcode, value: v})
	}
	if g != nil && g.panic != nil { /* panic function? */
		/* seterrorobj assumes EXTRA_STACK; grow if somehow exhausted */
		if L.top >= len(L.stack) {
			L.reallocStack(L.stackLast + 1)
		}
		seterrorobj(L, errcode, L.top) /* assume EXTRA_STACK */
		if L.ci != nil && L.ci.top < L.top {
			L.ci.top = L.top /* pushing msg. can break this invariant */
		}
		g.panic(L) /* call panic function (last chance to jump out) */
	}
	/* C calls abort(); unrecovered panic is the abort stand-in. */
	panic(&luaError{status: errcode, value: v})
}

// luaD_rawrunprotected is luaD_rawrunprotected (ldo.c).
// Delegates to State.rawRunProtected (panic/recover adaptation of setjmp).
func luaD_rawrunprotected(L *State, f func()) int {
	return L.rawRunProtected(f)
}

// ---------------------------------------------------------------------
// Stack reallocation (ldo.c)
// ---------------------------------------------------------------------

// correctstack is a no-op with index-based stacks (ldo.c correctstack
// rebases pointers after realloc; indices stay valid).
func correctstack(L *State, oldstack []Value) {
	_ = L
	_ = oldstack
}

// ERRORSTACKSIZE is in lstate.go (shared with grow paths).

// luaD_reallocstack is luaD_reallocstack (ldo.c 5.3.4).
// 'newsize' is C's total vector length (including EXTRA_STACK).
// Go reallocStack takes usable slots (= C stack_last - stack), so convert.
func luaD_reallocstack(L *State, newsize int) {
	usable := newsize - EXTRA_STACK
	if usable < 0 {
		usable = newsize
	}
	L.reallocStack(usable)
}

// luaD_growstack is luaD_growstack (ldo.c 5.3.4).
// All size math uses C's total-stacksize convention, then luaD_reallocstack.
func luaD_growstack(L *State, n int) {
	size := L.stackSize() + EXTRA_STACK /* C: L->stacksize (total) */
	if size > LUAI_MAXSTACK {           /* error after extra size? */
		luaD_throw(L, LUA_ERRERR)
		return
	}
	needed := L.top + n + EXTRA_STACK /* C: (top-stack) + n + EXTRA_STACK */
	newsize := 2 * size
	if newsize > LUAI_MAXSTACK {
		newsize = LUAI_MAXSTACK
	}
	if newsize < needed {
		newsize = needed
	}
	if newsize > LUAI_MAXSTACK { /* stack overflow? */
		luaD_reallocstack(L, ERRORSTACKSIZE) /* ERRORSTACKSIZE is C-total */
		luaG_runerror(L, "stack overflow")
		return
	}
	luaD_reallocstack(L, newsize)
}

// luaD_checkstack is luaD_checkstack (ldo.h). Indices need no pre/pos;
// condmovestack debug path omitted.
func luaD_checkstack(L *State, n int) {
	if L.stackLast-L.top <= n {
		luaD_growstack(L, n)
	}
}

// stackinuse is stackinuse (ldo.c).
func stackinuse(L *State) int {
	lim := L.top
	for ci := L.ci; ci != nil; ci = ci.prev {
		if lim < ci.top {
			lim = ci.top
		}
	}
	return lim + 1 /* part of stack in use (C: lim - stack + 1) */
}

// luaD_shrinkstack is luaD_shrinkstack (ldo.c 5.3.4).
// goodsize / comparisons use C total-stacksize; realloc via luaD_reallocstack.
func luaD_shrinkstack(L *State) {
	inuse := stackinuse(L)
	goodsize := inuse + (inuse / 8) + 2*EXTRA_STACK
	if goodsize > LUAI_MAXSTACK {
		goodsize = LUAI_MAXSTACK /* respect stack limit */
	}
	stacksize := L.stackSize() + EXTRA_STACK /* C: L->stacksize (total) */
	if stacksize > LUAI_MAXSTACK {           /* had been handling stack overflow? */
		luaE_freeCI(L) /* free all CIs (list grew because of an error) */
	} else {
		luaE_shrinkCI(L) /* shrink list */
	}
	/* if thread is currently not handling a stack overflow and its
	   good size is smaller than current size, shrink its stack */
	if inuse <= (LUAI_MAXSTACK-EXTRA_STACK) && goodsize < stacksize {
		luaD_reallocstack(L, goodsize)
	}
	/* else: C condmovestack debug only — omitted */
}

// luaD_inctop is luaD_inctop (ldo.c).
func luaD_inctop(L *State) {
	luaD_checkstack(L, 1)
	L.top++
}

// luaE_freeCI frees all CallInfo structures not in use (lstate.c).
func luaE_freeCI(L *State) {
	ci := L.ci
	if ci == nil {
		return
	}
	next := ci.next
	ci.next = nil
	for ci = next; ci != nil; ci = next {
		next = ci.next
		L.freeCI(ci)
	}
}

// luaE_shrinkCI frees half of the unused CallInfo structures (lstate.c).
func luaE_shrinkCI(L *State) {
	ci := L.ci
	if ci == nil {
		return
	}
	for ci.next != nil && ci.next.next != nil {
		next2 := ci.next.next
		L.freeCI(ci.next) /* free next */
		ci.next = next2   /* remove 'next' from the list */
		next2.prev = ci
		ci = next2 /* keep next's next */
	}
}

// ---------------------------------------------------------------------
// Hooks (ldo.c)
// ---------------------------------------------------------------------

// luaD_hook is luaD_hook (ldo.c 5.3.4): (L, event, line) only — no transfer info.
func luaD_hook(L *State, event, line int) {
	hook := L.hook
	if hook != nil && L.allowhook != 0 { /* make sure there is a hook */
		ci := L.ci
		top := L.top
		ciTop := ci.top
		ar := &dbAr{event: event, currentline: line, ci: ci}
		luaD_checkstack(L, LUA_MINSTACK) /* ensure minimum stack size */
		ci.top = L.top + LUA_MINSTACK
		L.allowhook = 0 /* cannot call hooks inside a hook */
		ci.callstatus |= CIST_HOOKED
		hook(L, ar)
		L.allowhook = 1
		ci.top = ciTop
		L.top = top
		ci.callstatus &= ^uint16(CIST_HOOKED)
	}
}

// callhook is callhook (ldo.c): call/tailcall hook for a Lua frame in precall.
func callhook(L *State, ci *CallInfo) {
	hook := hookCall
	ci.savedpc++ /* hooks assume 'pc' is already incremented */
	if prev := ci.prev; prev != nil && isLua(prev) {
		/* previous instruction is the CALL/TAILCALL that entered us */
		pc := prev.savedpc - 1
		if pc >= 0 {
			p := clLvalue(&L.stack[prev.funcIdx]).p
			if pc < len(p.code) && p.code[pc].Op() == OP_TAILCALL {
				ci.callstatus |= CIST_TAIL
				hook = hookTailCall
			}
		}
	}
	luaD_hook(L, hook, -1)
	ci.savedpc-- /* correct 'pc' */
}

// setTraps marks every Lua frame so the VM rechecks hooks after lua_sethook
// (Go trap optimization; 5.3.4 checks hookmask every instruction).
func setTraps(L *State) {
	for ci := L.ci; ci != nil; ci = ci.prev {
		if isLua(ci) {
			ci.trap = true
		}
	}
}

// ---------------------------------------------------------------------
// Call preparation / results (ldo.c)
// ---------------------------------------------------------------------

// adjust_varargs is adjust_varargs (ldo.c 5.3.4).
func adjust_varargs(L *State, p *Proto, actual int) int {
	nfixargs := int(p.numparams)
	fixed := L.top - actual /* first fixed argument */
	base := L.top           /* final position of first argument */
	i := 0
	for ; i < nfixargs && i < actual; i++ {
		L.stack[L.top] = L.stack[fixed+i]
		L.top++
		setnilvalue(&L.stack[fixed+i]) /* erase original copy (for GC) */
	}
	for ; i < nfixargs; i++ {
		setnilvalue(&L.stack[L.top])
		L.top++
	}
	return base
}

// tryfuncTM is tryfuncTM (ldo.c): !ttisfunction(tm) → typeerror "call".
func tryfuncTM(L *State, funcIdx int) {
	tm := slotVal(luaT_gettmbyobj(L, &L.stack[funcIdx], TM_CALL))
	if !ttisfunction(&tm) {
		luaG_typeerror(L, &L.stack[funcIdx], "call")
		return
	}
	/* Open a hole inside the stack at 'func' */
	for p := L.top; p > funcIdx; p-- {
		L.stack[p] = L.stack[p-1]
	}
	L.top++               /* slot ensured by caller */
	L.stack[funcIdx] = tm /* tag method is the new function to be called */
}

// moveresults is moveresults (ldo.c). Returns 0 iff wanted == LUA_MULTRET.
func moveresults(L *State, firstResult, res, nres, wanted int) int {
	switch wanted { /* handle typical cases separately */
	case 0: /* nothing to move */
		if nres > 0 {
			setnilvalue(&L.stack[firstResult])
		}
		/* fall through to set top */
	case 1: /* one result needed */
		if nres == 0 { /* no results? */
			setnilvalue(&L.stack[res]) /* adjust with nil */
		} else {
			setobj(&L.stack[res], &L.stack[firstResult]) /* move it to proper place */
		}
	case LUA_MULTRET:
		// Results share the stack with their destination; copy is overlap-safe
		// and performs the Go GC bulk write barrier for collectable values.
		copy(L.stack[res:res+nres], L.stack[firstResult:firstResult+nres])
		L.top = res + nres
		return 0 /* wanted == LUA_MULTRET */
	default:
		if wanted <= nres { /* enough results? */
			copy(L.stack[res:res+wanted], L.stack[firstResult:firstResult+wanted])
		} else { /* not enough results; use all of them plus nils */
			copy(L.stack[res:res+nres], L.stack[firstResult:firstResult+nres])
			clear(L.stack[res+nres : res+wanted])
		}
	}
	L.top = res + wanted /* top points after the last result */
	return 1
}

// luaD_poscall is luaD_poscall (ldo.c 5.3.4).
// Returns 0 iff the call wanted multiple (variable number of) results.
func luaD_poscall(L *State, ci *CallInfo, firstResult, nres int) int {
	wanted := ci.nresults
	if L.hookmask&(dbMaskRet|dbMaskLine) != 0 {
		if L.hookmask&dbMaskRet != 0 {
			fr := firstResult /* hook may change stack; indices stay stable */
			luaD_hook(L, hookRet, -1)
			firstResult = fr
		}
		if prev := ci.prev; prev != nil && isLua(prev) {
			/* C stores Instruction* (= next pc); Go's oldpc is pcRel-style
			   (index of last traced insn). pcRel(savedpc) == savedpc-1.
			   isLua guard: C assigns previous->u.l.savedpc via union even for
			   C frames; typed CI has no safe equivalent. */
			if prev.savedpc > 0 {
				L.oldpc = prev.savedpc - 1
			} else {
				L.oldpc = 0
			}
		}
	}
	res := ci.funcIdx /* res == final position of 1st result */
	L.ci = ci.prev    /* back to caller */
	/* move results to proper place */
	return moveresults(L, firstResult, res, nres, wanted)
}

// next_ci is next_ci (ldo.c).
func next_ci(L *State) *CallInfo {
	if L.ci != nil && L.ci.next != nil {
		L.ci = L.ci.next
		return L.ci
	}
	return L.extendCI()
}

// prepCallInfo fills a CallInfo after next_ci (helper; fields match precall).
func prepCallInfo(L *State, funcIdx, nret int, mask uint16, top int) *CallInfo {
	ci := next_ci(L)
	ci.funcIdx = funcIdx
	ci.base = funcIdx + 1
	ci.nresults = nret
	ci.callstatus = mask
	ci.top = top
	ci.savedpc = 0
	ci.nExtraArgs = 0
	if ci.goCont != nil {
		ci.goCont = nil
	}
	if ci.migrateFunc != nil {
		ci.migrateFunc = nil
	}
	if ci.cK != nil {
		ci.cK = nil
	}
	ci.ypcall = false
	return ci
}

// precallC runs a Go/C function frame (ldo.c Cfunc path) with goroutine adaptations.
func precallC(L *State, funcIdx, nresults int, f GoFunc) int {
	/* Fast lane: no debug hooks, no sync-coroutine migrate, stack already
	   has LUA_MINSTACK room. Skips checkstack/grow and poscall hook work
	   (~3% luaD_precall on C-line). */
	needMigrate := L.co != nil && L.co.sync && L.inResumeSync && L.inVM &&
		funcptr(f) != funcptr(coYield)
	if L.hookmask == 0 && !needMigrate && L.stackLast-L.top > LUA_MINSTACK {
		ci := prepCallInfo(L, funcIdx, nresults, 0, L.top+LUA_MINSTACK)
		n := f(L)
		if L.fastYield {
			return 1
		}
		/* debug.sethook can install hooks mid-call. poscall then fires the
		   return hook and restores L.oldpc; skipping it poisons later line traces. */
		if L.hookmask != 0 {
			luaD_poscall(L, ci, L.top-n, n)
			return 1
		}
		res := ci.funcIdx
		L.ci = ci.prev
		moveresults(L, L.top-n, res, n, nresults)
		return 1
	}
	luaD_checkstack(L, LUA_MINSTACK) /* ensure minimum stack size */
	ci := prepCallInfo(L, funcIdx, nresults, 0, L.top+LUA_MINSTACK)
	if L.hookmask&dbMaskCall != 0 {
		luaD_hook(L, hookCall, -1)
	}
	/* Goroutine adaptation: migrate off the resumer before entering a
	   non-yield Go function from a synchronous coroutine in the VM. */
	if needMigrate {
		ci.migrateFunc = f
		panic(&migrateAbort{})
	}
	n := f(L) /* do the actual call */
	if L.fastYield {
		/* synchronous yield: the frame stays, Resume finishes it */
		return 1
	}
	luaD_poscall(L, ci, L.top-n, n)
	return 1
}

// luaD_precall is luaD_precall (ldo.c 5.3.4).
// Returns 1 iff the function has been executed (C/Go function), 0 if a
// Lua frame is ready for luaV_execute.
func luaD_precall(L *State, funcIdx, nresults int) int {
retry:
	fv := &L.stack[funcIdx]
	switch ttypetag(fv) {
	case LUA_VCCL: /* C closure — C: LUA_TCCL */
		return precallC(L, funcIdx, nresults, clCvalue(fv).f)
	case LUA_VLCF: /* light C function — C: LUA_TLCF */
		return precallC(L, funcIdx, nresults, fvalue(fv))
	case LUA_VLCL: /* Lua function — C: LUA_TLCL */
		p := clLvalue(fv).p
		n := L.top - funcIdx - 1     /* number of real arguments */
		fsize := int(p.maxstacksize) /* frame size */
		luaD_checkstack(L, fsize)    /* always grow first (skipping this crashed) */
		/* Fast lane: fixed-arg, enough args, no hooks. Still checkstack +
		   nil-fill new frame slots so Go GC never sees stale pointers. */
		if p.isVararg == 0 && n >= int(p.numparams) && L.hookmask == 0 {
			base := funcIdx + 1
			newTop := base + fsize
			// Zero-value Value is nil (tt==0); clear is a bulk memclr.
			if L.top < newTop {
				clear(L.stack[L.top:newTop])
			}
			ci := next_ci(L)
			ci.nresults = nresults
			ci.funcIdx = funcIdx
			ci.base = base
			L.top = newTop
			ci.top = newTop
			ci.savedpc = 0
			ci.callstatus = CIST_LUA
			ci.nExtraArgs = 0
			if ci.goCont != nil {
				ci.goCont = nil
			}
			if ci.migrateFunc != nil {
				ci.migrateFunc = nil
			}
			return 0
		}
		var base int
		nExtra := 0
		if p.isVararg != 0 {
			nExtra = n - int(p.numparams)
			if nExtra < 0 {
				nExtra = 0
			}
			base = adjust_varargs(L, p, n)
		} else { /* non vararg function */
			for ; n < int(p.numparams); n++ {
				setnilvalue(&L.stack[L.top])
				L.top++
			}
			base = funcIdx + 1
		}
		ci := next_ci(L) /* now 'enter' new function */
		ci.nresults = nresults
		ci.funcIdx = funcIdx
		ci.base = base
		L.top = base + fsize
		ci.top = L.top
		ci.savedpc = 0 /* starting point */
		ci.callstatus = CIST_LUA
		ci.nExtraArgs = nExtra /* Go bookkeeping for vararg debug; not in 5.3.4 CI */
		if ci.goCont != nil {
			ci.goCont = nil
		}
		if ci.migrateFunc != nil {
			ci.migrateFunc = nil
		}
		if L.hookmask&dbMaskCall != 0 {
			callhook(L, ci)
		}
		return 0
	default: /* not a function */
		luaD_checkstack(L, 1) /* ensure space for metamethod */
		tryfuncTM(L, funcIdx)
		goto retry /* now it must be a function */
	}
}

// stackerror is stackerror (ldo.c).
func stackerror(L *State) {
	if L.nCcalls == LUAI_MAXCCALLS {
		luaG_runerror(L, "C stack overflow")
	} else if L.nCcalls >= LUAI_MAXCCALLS+(LUAI_MAXCCALLS>>3) {
		luaD_throw(L, LUA_ERRERR) /* error while handing stack error */
	}
}

// luaD_call is luaD_call (ldo.c 5.3.4).
// C sets CIST_FRESH inside luaV_execute; Go sets it here (FLAG goroutine/
// sync-yield: resume re-enters execute on the yielded frame without C's
// unroll, so FRESH must not be applied on that path — see lvm.go).
func luaD_call(L *State, funcIdx, nResults int) {
	if L.interrupted.Load() {
		L.interrupted.Store(false)
		L.SetInterruptHook()
	}
	L.nCcalls++
	if L.nCcalls >= LUAI_MAXCCALLS {
		stackerror(L)
	}
	callerCI := L.ci
	if luaD_precall(L, funcIdx, nResults) == 0 { /* is a Lua function? */
		L.ci.callstatus |= CIST_FRESH /* fresh invocation of luaV_execute */
		luaV_execute(L, L.ci)         /* call it */
		if callerCI != nil && !isLua(callerCI) && L.ci == callerCI && L.top < callerCI.top {
			for i := L.top; i < callerCI.top && i < len(L.stack); i++ {
				setnilvalue(&L.stack[i])
			}
		}
	}
	L.nCcalls--
}

// luaD_callnoyield is luaD_callnoyield (ldo.c 5.3.4): bumps nny around the call.
func luaD_callnoyield(L *State, funcIdx, nResults int) {
	L.nny++
	luaD_call(L, funcIdx, nResults)
	L.nny--
}

// luaD_pcall is luaD_pcall (ldo.c 5.3.4).
func luaD_pcall(L *State, f func(), oldTop, ef int) int {
	oldCI := L.ci
	oldAllowHooks := L.allowhook
	oldNny := L.nny
	oldErrFunc := L.errfunc
	L.errfunc = ef
	status := luaD_rawrunprotected(L, f)
	if status != LUA_OK { /* an error occurred? */
		luaF_close(L, oldTop) /* close possible pending closures */
		seterrorobj(L, status, oldTop)
		L.ci = oldCI
		L.allowhook = oldAllowHooks
		L.nny = oldNny
		luaD_shrinkstack(L)
	}
	L.errfunc = oldErrFunc
	return status
}

// luaD_pcallCall specializes luaD_pcall + f_call (luaD_callnoyield) without
// allocating a Go closure on every pcall / lua_pcall.
func luaD_pcallCall(L *State, funcIdx, nResults, ef int) int {
	oldCI := L.ci
	oldAllowHooks := L.allowhook
	oldNny := L.nny
	oldErrFunc := L.errfunc
	L.errfunc = ef
	status := L.rawRunProtectedCall(funcIdx, nResults)
	if status != LUA_OK {
		luaF_close(L, funcIdx)
		seterrorobj(L, status, funcIdx)
		L.ci = oldCI
		L.allowhook = oldAllowHooks
		L.nny = oldNny
		luaD_shrinkstack(L)
	}
	L.errfunc = oldErrFunc
	return status
}
