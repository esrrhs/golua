// Translation of the parts of lgc.c that Go's collector cannot express
// (PUC-Lua 5.3.4 bridge: __gc finalizers + weak tables in lgc_weak.go).
// Full mark/sweep/colors/barriers/debt are INTENTIONAL omissions — Go GC.
//
// Memory management is delegated completely to the Go runtime garbage
// collector (no artificial runtime.GC() cycles or global object holds):
//
//   - '__gc' metamethods (here). 'runtime.SetFinalizer' notifies us when
//     Go's GC finds a watched table or userdata unreachable. Because a Go
//     finalizer runs on a separate goroutine and Lua states are single-
//     threaded, the finalizer queues the metamethod onto the owning state
//     and the VM drains the queue at safe points. Remaining watched
//     objects are finalized when the state closes ('closeFinalizers').
//
//   - weak tables (lgc_weak.go).
package core

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"
)

// gcFinalizer is an '__gc' metamethod waiting to be run: Go has found the
// object unreachable, and the interpreter has to be told about it on the
// thread that owns the state.
type gcFinalizer struct {
	L   *State
	obj Value // the object; keeping it alive is what Lua calls resurrection
}

var (
	gcMu      sync.Mutex // guards every state's 'pendingRun'
	gcWatched atomic.Int32
)

// gcStepDebt is how many allocations trigger a lightweight maintenance step
// (clearing stale stack slots above top, pruning weak tracking lists, and
// cleaning dead weak-table slots).
const (
	gcStepDebt     = 65536
	gcWeakStepDebt = 2048
)

const (
	gcWatchPruneMin = 256
	gcThrPruneMin   = 256
)

// gcWatch is every object that is being watched for '__gc', held weakly
// so 'lua_close' can finalize remaining reachable objects.
var (
	gcWatchMu        sync.Mutex
	gcWatch          []weakRef
	gcWatchNextPrune = gcWatchPruneMin
)

type gcThrEntry struct {
	w weak.Pointer[State]
	g *globalState
}

// gcThrs is every thread of every state, held weakly. See gcClearStacks.
var (
	gcThrMu        sync.Mutex
	gcThrs         []gcThrEntry
	gcThrNextPrune = gcThrPruneMin
)

// gcTrackThread notes a new thread (threads are created in lstate.go).
func gcTrackThread(L *State) {
	gcThrMu.Lock()
	if len(gcThrs) >= gcThrNextPrune {
		keep := gcThrs[:0]
		for i := range gcThrs {
			p := *(*unsafe.Pointer)(unsafe.Pointer(&gcThrs[i].w))
			if !weakPtrDead(p) {
				keep = append(keep, gcThrs[i])
			}
		}
		gcThrs = keep
		gcThrNextPrune = len(gcThrs)*2 + gcThrPruneMin
	}
	gcThrs = append(gcThrs, gcThrEntry{w: weak.Make(L), g: L.g})
	gcThrMu.Unlock()
}

// gcTrackWatch records w in gcWatch, pruning dead entries when the list grows.
func gcTrackWatch(w weakRef) {
	gcWatchMu.Lock()
	if len(gcWatch) >= gcWatchNextPrune {
		keep := gcWatch[:0]
		for _, item := range gcWatch {
			if !item.dead() {
				keep = append(keep, item)
			}
		}
		gcWatch = keep
		gcWatchNextPrune = len(gcWatch)*2 + gcWatchPruneMin
	}
	gcWatch = append(gcWatch, w)
	gcWatchMu.Unlock()
}

func setRegBit(m *[4]uint64, r int) {
	if r >= 0 && r < 256 {
		m[r>>6] |= 1 << uint(r&63)
	}
}

func setRegRange(m *[4]uint64, lo, hi int) {
	if lo < 0 {
		lo = 0
	}
	if hi > 256 {
		hi = 256
	}
	for r := lo; r < hi; r++ {
		m[r>>6] |= 1 << uint(r&63)
	}
}

func hasRegBit(m *[4]uint64, r int) bool {
	if r < 0 || r >= 256 {
		return true
	}
	return m[r>>6]&(1<<uint(r&63)) != 0
}

// ensureProtoLiveness computes exact backward register liveness bitmasks
// (liveIn[pc] and liveOut[pc]) over p.code once per Proto.
func ensureProtoLiveness(p *Proto) {
	n := len(p.code)
	if n == 0 || len(p.liveIn) == n {
		return
	}
	maxReg := int(p.maxstacksize)
	if maxReg <= 0 || maxReg > 256 {
		maxReg = 256
	}
	uses := make([][4]uint64, n)
	defs := make([][4]uint64, n)
	succ1 := make([]int, n)
	succ2 := make([]int, n)
	for i := range succ1 {
		succ1[i] = -1
		succ2[i] = -1
	}
	addSucc := func(pc, target int) {
		if target < 0 || target >= n {
			return
		}
		if succ1[pc] < 0 {
			succ1[pc] = target
		} else if succ1[pc] != target {
			succ2[pc] = target
		}
	}
	for k := 0; k < n; k++ {
		ins := p.code[k]
		u := &uses[k]
		d := &defs[k]
		switch ins.Op() {
		case OP_MOVE, OP_UNM, OP_BNOT, OP_NOT, OP_LEN:
			setRegBit(d, ins.A())
			setRegBit(u, ins.B())
			addSucc(k, k+1)
		case OP_LOADK, OP_GETUPVAL, OP_NEWTABLE, OP_CLOSURE:
			setRegBit(d, ins.A())
			addSucc(k, k+1)
		case OP_LOADKX:
			setRegBit(d, ins.A())
			addSucc(k, k+2)
		case OP_LOADBOOL:
			setRegBit(d, ins.A())
			if ins.C() != 0 {
				addSucc(k, k+2)
			} else {
				addSucc(k, k+1)
			}
		case OP_LOADNIL:
			setRegRange(d, ins.A(), ins.A()+ins.B()+1)
			addSucc(k, k+1)
		case OP_GETTABUP:
			setRegBit(d, ins.A())
			if !ISK(ins.C()) {
				setRegBit(u, ins.C())
			}
			addSucc(k, k+1)
		case OP_GETTABLE:
			setRegBit(d, ins.A())
			setRegBit(u, ins.B())
			if !ISK(ins.C()) {
				setRegBit(u, ins.C())
			}
			addSucc(k, k+1)
		case OP_SETTABUP:
			if !ISK(ins.B()) {
				setRegBit(u, ins.B())
			}
			if !ISK(ins.C()) {
				setRegBit(u, ins.C())
			}
			addSucc(k, k+1)
		case OP_SETUPVAL:
			setRegBit(u, ins.A())
			addSucc(k, k+1)
		case OP_SETTABLE:
			setRegBit(u, ins.A())
			if !ISK(ins.B()) {
				setRegBit(u, ins.B())
			}
			if !ISK(ins.C()) {
				setRegBit(u, ins.C())
			}
			addSucc(k, k+1)
		case OP_SELF:
			setRegBit(d, ins.A())
			setRegBit(d, ins.A()+1)
			setRegBit(u, ins.B())
			if !ISK(ins.C()) {
				setRegBit(u, ins.C())
			}
			addSucc(k, k+1)
		case OP_ADD, OP_SUB, OP_MUL, OP_MOD, OP_POW, OP_DIV, OP_IDIV,
			OP_BAND, OP_BOR, OP_BXOR, OP_SHL, OP_SHR:
			setRegBit(d, ins.A())
			if !ISK(ins.B()) {
				setRegBit(u, ins.B())
			}
			if !ISK(ins.C()) {
				setRegBit(u, ins.C())
			}
			addSucc(k, k+1)
		case OP_CONCAT:
			setRegBit(d, ins.A())
			setRegRange(u, ins.B(), ins.C()+1)
			addSucc(k, k+1)
		case OP_JMP:
			addSucc(k, k+1+ins.sBx())
		case OP_EQ, OP_LT, OP_LE:
			if !ISK(ins.B()) {
				setRegBit(u, ins.B())
			}
			if !ISK(ins.C()) {
				setRegBit(u, ins.C())
			}
			addSucc(k, k+2)
			if k+1 < n && p.code[k+1].Op() == OP_JMP {
				addSucc(k, k+2+p.code[k+1].sBx())
			} else {
				addSucc(k, k+1)
			}
		case OP_TEST:
			setRegBit(u, ins.A())
			addSucc(k, k+2)
			if k+1 < n && p.code[k+1].Op() == OP_JMP {
				addSucc(k, k+2+p.code[k+1].sBx())
			} else {
				addSucc(k, k+1)
			}
		case OP_TESTSET:
			setRegBit(u, ins.B())
			addSucc(k, k+2)
			if k+1 < n && p.code[k+1].Op() == OP_JMP {
				addSucc(k, k+2+p.code[k+1].sBx())
			} else {
				addSucc(k, k+1)
			}
		case OP_CALL:
			if ins.C() == 0 {
				setRegRange(d, ins.A(), maxReg)
			} else {
				setRegRange(d, ins.A(), ins.A()+ins.C()-1)
			}
			if ins.B() == 0 {
				setRegRange(u, ins.A(), maxReg)
			} else {
				setRegRange(u, ins.A(), ins.A()+ins.B())
			}
			addSucc(k, k+1)
		case OP_TAILCALL:
			setRegRange(d, ins.A(), maxReg)
			if ins.B() == 0 {
				setRegRange(u, ins.A(), maxReg)
			} else {
				setRegRange(u, ins.A(), ins.A()+ins.B())
			}
			addSucc(k, k+1) /* C tailcall falls through to OP_RETURN */
		case OP_RETURN:
			if ins.B() == 0 {
				setRegRange(u, ins.A(), maxReg)
			} else if ins.B() > 1 {
				setRegRange(u, ins.A(), ins.A()+ins.B()-1)
			}
		case OP_FORLOOP:
			setRegRange(u, ins.A(), ins.A()+3)
			addSucc(k, k+1)
			addSucc(k, k+1+ins.sBx())
		case OP_FORPREP:
			setRegRange(u, ins.A(), ins.A()+3)
			addSucc(k, k+1+ins.sBx())
		case OP_TFORCALL:
			setRegRange(d, ins.A()+3, ins.A()+3+ins.C())
			setRegRange(u, ins.A(), ins.A()+3)
			addSucc(k, k+1)
		case OP_TFORLOOP:
			setRegBit(u, ins.A()+1)
			addSucc(k, k+1)
			addSucc(k, k+1+ins.sBx())
		case OP_SETLIST:
			setRegBit(u, ins.A())
			if ins.B() == 0 {
				setRegRange(u, ins.A()+1, maxReg)
			} else {
				setRegRange(u, ins.A()+1, ins.A()+ins.B()+1)
			}
			if ins.C() == 0 {
				addSucc(k, k+2)
			} else {
				addSucc(k, k+1)
			}
		case OP_VARARG:
			if ins.B() == 0 {
				setRegRange(d, ins.A(), maxReg)
			} else {
				setRegRange(d, ins.A(), ins.A()+ins.B()-1)
			}
			addSucc(k, k+1)
		default:
			addSucc(k, k+1)
		}
	}
	liveIn := make([][4]uint64, n)
	liveOut := make([][4]uint64, n)
	for changed := true; changed; {
		changed = false
		for k := n - 1; k >= 0; k-- {
			var out [4]uint64
			if s := succ1[k]; s >= 0 {
				out = liveIn[s]
			}
			if s := succ2[k]; s >= 0 {
				out[0] |= liveIn[s][0]
				out[1] |= liveIn[s][1]
				out[2] |= liveIn[s][2]
				out[3] |= liveIn[s][3]
			}
			liveOut[k] = out
			var in [4]uint64
			for w := 0; w < 4; w++ {
				in[w] = (out[w] &^ defs[k][w]) | uses[k][w]
			}
			if in != liveIn[k] {
				liveIn[k] = in
				changed = true
			}
		}
	}
	p.liveIn = liveIn
	p.liveOut = liveOut
}

// gcClearStacks empties the stack slots above the active frame of every
// thread so stale values cannot pin unreachable objects on the Go heap.
// gcClearThreadStack clears dead stack slots on a single thread.
func (th *State) gcClearThreadStack() {
	lim := th.top
	if th.ci != nil && isLua(th.ci) && th.ci.top > lim {
		lim = th.ci.top
	}
	var callee *CallInfo
	for ci := th.ci; ci != nil; ci = ci.prev {
		curCallee := callee
		callee = ci
		if !isLua(ci) {
			continue
		}
		if ci.callstatus&CIST_HOOKED != 0 {
			continue
		}
		base := ci.base
		cl := clLvalue(&th.stack[ci.funcIdx])
		if cl == nil || cl.p == nil || len(cl.p.code) == 0 {
			continue
		}
		pc := ci.savedpc - 1
		if pc < 0 || pc >= len(cl.p.code) {
			continue
		}
		used := base
		for _, lv := range cl.p.locvars {
			if lv.startpc <= pc+1 && pc < lv.endpc {
				used++
			}
		}
		if used < base+int(cl.p.numparams) {
			used = base + int(cl.p.numparams)
		}
		/* If debug info was stripped, locvars is empty; never clear inside the frame. */
		if len(cl.p.locvars) == 0 && int(cl.p.maxstacksize) > 0 {
			used = base + int(cl.p.maxstacksize)
		}
		ensureProtoLiveness(cl.p)
		op := cl.p.code[pc].Op()
		var mask [4]uint64
		if curCallee == nil || op == OP_CALL {
			mask = cl.p.liveOut[pc]
			if curCallee == nil && testAMode(op) {
				setRegBit(&mask, cl.p.code[pc].A())
			}
		} else {
			mask = cl.p.liveIn[pc]
			if testAMode(op) {
				setRegBit(&mask, cl.p.code[pc].A())
			}
		}
		/* Protect any open upvalue slot on this thread. */
		for _, uv := range th.openupval {
			if uv != nil && uv.open && uv.idx >= base && uv.idx < ci.top {
				setRegBit(&mask, uv.idx-base)
			}
		}
		frameEnd := ci.top
		if curCallee != nil && curCallee.funcIdx < frameEnd {
			frameEnd = curCallee.funcIdx
		}
		for j := used; j < frameEnd && j < len(th.stack); j++ {
			if !hasRegBit(&mask, j-base) {
				setnilvalue(&th.stack[j])
			}
		}
	}
	for j := lim; j < len(th.stack); j++ {
		setnilvalue(&th.stack[j])
	}
}

func (L *State) gcClearStacks() {
	g := L.g
	gcThrMu.Lock()
	var mine []weak.Pointer[State]
	keep := gcThrs[:0]
	for i := range gcThrs {
		e := gcThrs[i]
		p := *(*unsafe.Pointer)(unsafe.Pointer(&e.w))
		if weakPtrDead(p) {
			continue
		}
		keep = append(keep, e)
		if e.g == g {
			mine = append(mine, e.w)
		}
	}
	gcThrs = keep
	gcThrMu.Unlock()

	hasDead := false
	for i := range mine {
		p := *(*unsafe.Pointer)(unsafe.Pointer(&mine[i]))
		if weakPtrDead(p) {
			continue
		}
		if th := mine[i].Value(); th != nil {
			th.gcClearThreadStack()
			if th.dead {
				hasDead = true
			}
		}
	}
	if hasDead {
		gcThrMu.Lock()
		keep := gcThrs[:0]
		for i := range gcThrs {
			e := gcThrs[i]
			p := *(*unsafe.Pointer)(unsafe.Pointer(&e.w))
			if weakPtrDead(p) {
				continue
			}
			if e.g == g {
				if th := e.w.Value(); th == nil || th.dead {
					continue
				}
			}
			keep = append(keep, e)
		}
		gcThrs = keep
		gcThrMu.Unlock()
	}
}

// gcPruneWatch drops the list entries whose object has gone.
func gcPruneWatch() {
	gcWatchMu.Lock()
	keep := gcWatch[:0]
	for _, w := range gcWatch {
		if !w.dead() {
			keep = append(keep, w)
		}
	}
	gcWatch = keep
	gcWatchMu.Unlock()
}

// gcWatchEmpty says whether any object is being watched at all.
func gcWatchEmpty() bool {
	gcWatchMu.Lock()
	n := len(gcWatch)
	gcWatchMu.Unlock()
	return n == 0
}

// gcDeadWatchedFor counts the watched objects Go has collected whose '__gc'
// may still be in flight on the Go finalizer goroutine.
func gcDeadWatchedFor(g *globalState) int {
	gcWatchMu.Lock()
	n := 0
	for _, w := range gcWatch {
		if watchOwner(w) == g && w.dead() {
			n++
		}
	}
	gcWatchMu.Unlock()
	return n
}

var gcSpanFlushSink any

// gcAwaitPending gives the Go finalizer goroutine a brief moment to hand
// over metamethods of objects that Go's GC has already collected.
func (L *State) gcAwaitPending() {
	if gcDeadWatchedFor(L.g) == 0 {
		return
	}
	/* When weak.Pointer is already nil (gcDeadWatchedFor > 0), Go's GC has
	   marked the watched Table/Udata unreachable, but SetFinalizer is only
	   queued when the span containing the object is swept. Allocate batches
	   of Table-sized heap objects across goroutines so the allocator sweeps
	   all Table spans across all P mcaches. */
	np := runtime.GOMAXPROCS(0)
	for round := 0; round < 4 && L.g.pendN.Load() == 0 && gcDeadWatchedFor(L.g) > 0; round++ {
		var wg sync.WaitGroup
		holds := make([][]*Table, np)
		for p := 0; p < np; p++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				hold := make([]*Table, 1024)
				for j := range hold {
					hold[j] = new(Table)
				}
				holds[idx] = hold
			}(p)
		}
		wg.Wait()
		gcSpanFlushSink = holds
		runtime.Gosched()
		gcSpanFlushSink = nil
		for i := 0; i < 20 && L.g.pendN.Load() == 0 && gcDeadWatchedFor(L.g) > 0; i++ {
			time.Sleep(100 * time.Microsecond)
		}
	}
}

func gcHasWatchFor(g *globalState) bool {
	gcWatchMu.Lock()
	defer gcWatchMu.Unlock()
	for _, w := range gcWatch {
		if watchOwner(w) == g {
			return true
		}
	}
	return false
}

// gcCycle performs lightweight GC-bridge maintenance without calling
// runtime.GC(): prunes dead watch entries, clears stale stack slots above
// top, cleans dead weak-table slots, flushes the short-string intern cache,
// and drains any pending '__gc' finalizers queued by Go's runtime GC.
func (L *State) gcCycle() {
	L.gcCycleOpt(true)
}

func (L *State) gcCycleOpt(sweepWeak bool) {
	L.gcAwaitPending()
	gcPruneWatch()
	L.gcClearStacks()
	if sweepWeak {
		L.gcSweepWeak()
	}
	if L.g.strt != nil {
		L.g.strt.flush()
	}
	L.gcAwaitPending()
	L.runFinalizers()
}

// gcStep performs periodic maintenance after gcStepDebt allocations and
// drains any pending finalizers queued by Go's collector.
func (L *State) gcStep() bool {
	if L.g.gcInFinalizer || L.g.closing {
		return false
	}
	if L.g.gcStopped {
		return false
	}
	if gcWeakCount.Load() == 0 && gcWatched.Load() == 0 {
		return false
	}
	L.g.gcDebt++
	if L.g.gcDebt%gcWeakStepDebt == 0 {
		if gcWeakCount.Load() != 0 {
			L.gcClearThreadStack()
		}
	}
	if L.g.gcDebt < gcStepDebt {
		return false
	}
	L.g.gcDebt = 1
	L.gcClearThreadStack()
	L.gcAwaitPending()
	gcPruneWatch()
	L.gcSweepWeak()
	// Throttle intern flush: wiping every step destroys pointer identity
	// for luaH_getshortstr (content compares / memeqbody). Flushing never
	// lets the map pin unbounded shorts under load. Every 16th step is a
	// compromise; put() still caps at maxInternedShort.
	L.g.gcInternFlushN++
	// 64: opt13 tried 256 (worse); opt25/opt64 flushEighth worse (~70–76%);
	// opt26 no gcStep flush → pointer-to-free; opt44 tried 32 worse; opt58
	// tried 128 then sweep/weak crash. put() still caps with full flush.
	if L.g.strt != nil && L.g.gcInternFlushN%64 == 0 {
		L.g.strt.flush()
	}
	if L.hasPending() {
		L.runFinalizers()
		return true
	}
	return false
}

// gcAfterAlloc is PUC-Lua's 'luaC_checkGC' at the end of an allocation:
// run whatever '__gc' is due, and a maintenance step.
func (L *State) gcAfterAlloc() bool {
	if L.g.gcInFinalizer || L.g.closing {
		return false
	}
	if L.hasPending() {
		L.runFinalizers()
		return true
	}
	return L.gcStep()
}

// gcQueueFinalizer is called from the Go finalizer goroutine to hand the
// metamethod over to the state that owns it. If the state has already
// finished closing, the item is dropped (and any userdata C block freed)
// so a closed state never leaks pending finalizers.
func gcQueueFinalizer(it gcFinalizer) {
	if it.L == nil || it.L.g == nil {
		if ttypetag(&it.obj) == LUA_VUSERDATA {
			discardUdataC(uvalue(&it.obj))
		}
		return
	}
	g := it.L.g
	gcMu.Lock()
	if g.closed {
		gcMu.Unlock()
		if ttypetag(&it.obj) == LUA_VUSERDATA {
			discardUdataC(uvalue(&it.obj))
		}
		return
	}
	g.pendingRun = append(g.pendingRun, it)
	g.pendN.Add(1)
	gcMu.Unlock()
}

// hasPending tells whether a finalizer is waiting for this state.
func (L *State) hasPending() bool { return L.g.pendN.Load() > 0 }

// takeOnePending takes the next finalizer off this state's queue.
func (L *State) takeOnePending() (gcFinalizer, bool) {
	gcMu.Lock()
	if len(L.g.pendingRun) == 0 {
		L.g.pendN.Store(0)
		gcMu.Unlock()
		return gcFinalizer{}, false
	}
	it := L.g.pendingRun[0]
	L.g.pendingRun[0] = gcFinalizer{}
	if len(L.g.pendingRun) == 1 {
		L.g.pendingRun = nil
	} else {
		L.g.pendingRun = L.g.pendingRun[1:]
	}
	L.g.pendN.Add(-1)
	gcMu.Unlock()
	return it, true
}

// fullCollect runs maintenance and drains any pending finalizers.
func (L *State) fullCollect() {
	L.g.gcDebt = 0
	L.gcCycle()
}

// closeFinalizers is 'luaC_freeallobjects' (lgc.c): when a state closes,
// the '__gc' metamethod of every object that has one runs, whether the
// object is still reachable or not.
func (L *State) closeFinalizers() {
	if L.g.closing {
		L.drainCloseQueue()
		return
	}
	L.g.closing = true
	if !gcHasWatchFor(L.g) {
		L.runFinalizers()
		L.markClosedQueue()
		return
	}
	L.gcAwaitPending()
	gcPruneWatch()
	L.runFinalizers()
	gcWatchMu.Lock()
	mine := make([]weakRef, 0, len(gcWatch))
	rest := make([]weakRef, 0, len(gcWatch))
	for _, w := range gcWatch {
		if watchOwner(w) == L.g {
			mine = append(mine, w)
		} else {
			rest = append(rest, w)
		}
	}
	for i := len(mine) - 1; i >= 0; i-- {
		L.g.closeQueue = append(L.g.closeQueue, mine[i])
	}
	gcWatch = rest
	gcWatchMu.Unlock()
	L.drainCloseQueue()
	L.markClosedQueue()
}

func (L *State) markClosedQueue() {
	for {
		L.runFinalizers()
		gcMu.Lock()
		if len(L.g.pendingRun) == 0 {
			L.g.closed = true
			L.g.pendN.Store(0)
			gcMu.Unlock()
			return
		}
		gcMu.Unlock()
	}
}

// drainCloseQueue is C's 'callallpendingfinalizers': while there is an
// object left to finalize, take it off the list and run its '__gc'.
func (L *State) drainCloseQueue() {
	for {
		v, ok := L.takeCloseObject()
		if !ok {
			break
		}
		L.callFinalizer(v)
		if ttypetag(&v) == LUA_VUSERDATA {
			discardUdataC(uvalue(&v))
		}
		L.runFinalizers()
	}
	L.runFinalizers()
}

// takeCloseObject takes the next object that still waits for its '__gc',
// C's 'udata2finalize' off 'g->tobefnz'.
func (L *State) takeCloseObject() (Value, bool) {
	gcWatchMu.Lock()
	for len(L.g.closeQueue) > 0 {
		w := L.g.closeQueue[0]
		L.g.closeQueue[0] = nil
		if len(L.g.closeQueue) == 1 {
			L.g.closeQueue = nil
		} else {
			L.g.closeQueue = L.g.closeQueue[1:]
		}
		if w.dead() {
			continue
		}
		v := w.value()
		if !gcIsWatched(&v) {
			continue
		}
		gcWatchMu.Unlock()
		gcUnwatch(&v)
		return v, true
	}
	gcWatchMu.Unlock()
	return Value{}, false
}

// gcIsWatched says whether an object still waits for its '__gc'.
func gcIsWatched(v *Value) bool {
	if v.p == nil {
		return false
	}
	switch ttypetag(v) {
	case LUA_VTABLE:
		return hvalue(v).finalized
	case LUA_VUSERDATA:
		return uvalue(v).finalized
	}
	return false
}

// gcMetatable is the metatable of a collectable object.
func gcMetatable(v *Value) *Table {
	switch ttypetag(v) {
	case LUA_VTABLE:
		return hvalue(v).metatable
	case LUA_VUSERDATA:
		return uvalue(v).metatable
	}
	return nil
}

// luaC_checkFinalizer is 'luaC_checkfinalizer' (lgc.c): an object that
// gets a metatable with a '__gc' field starts to be watched, so that the
// metamethod runs when the object becomes unreachable.
func luaC_checkFinalizer(L *State, v *Value, mt *Table) {
	if mt == nil || L.g.closing {
		return
	}
	tm := luaH_getshortstr(mt, L.g.tmNames[TM_GC])
	if ttisnil(tm) {
		return
	}
	switch ttypetag(v) {
	case LUA_VTABLE:
		t := hvalue(v)
		if t.finalized {
			return
		}
		t.finalized = true
		gcWatched.Add(1)
		L.g.gcDebt = 0
		mainL := L
		if L.g != nil && L.g.mainthread != nil {
			mainL = L.g.mainthread
		}
		wL := weak.Make(mainL)
		runtime.SetFinalizer(t, func(o *Table) {
			if st := wL.Value(); st != nil {
				gcQueueFinalizer(gcFinalizer{L: st, obj: makeTableValue(o)})
			}
		})
		gcTrackWatch(weakTableRef{w: weak.Make(t), g: L.g})
	case LUA_VUSERDATA:
		u := uvalue(v)
		if u.finalized {
			return
		}
		u.finalized = true
		gcWatched.Add(1)
		L.g.gcDebt = 0
		setUdataFinalizer(L, u)
		gcTrackWatch(weakUdataRef{w: weak.Make(u), g: L.g})
	}
}

// setUdataFinalizer sets the Go finalizer of a userdata, at most once.
func setUdataFinalizer(L *State, u *Udata) {
	if u.finSet {
		return
	}
	u.finSet = true
	if L != nil {
		mainL := L
		if L.g != nil && L.g.mainthread != nil {
			mainL = L.g.mainthread
		}
		u.finL = weak.Make(mainL)
	}
	runtime.SetFinalizer(u, func(o *Udata) {
		if o.finalized {
			if st := o.finL.Value(); st != nil && !st.g.closed {
				gcQueueFinalizer(gcFinalizer{L: st, obj: makeUdataValue(o)})
				return
			}
		}
		discardUdataC(o)
	})
}

// discardUdataC gives back the C memory tied to a userdata that is not
// coming back: the block lua_newuserdata handed out, and the luaL_Buffer
// whose box this is. Both are idempotent.
func discardUdataC(u *Udata) {
	if u == nil {
		return
	}
	if freeUdataCBlock != nil {
		freeUdataCBlock(u)
	}
	if releaseUdataBuf != nil {
		releaseUdataBuf(u)
	}
}

// releaseUdataBuf drops the luaL_Buffer whose box is u. Set by the cgo
// backend; nil otherwise.
var releaseUdataBuf func(u *Udata)

// freeUdataCBlock releases the C block behind a userdata. Only the cgo
// bridge ever allocates one, so without cgo this is nil and a userdata
// has nothing to release.
var freeUdataCBlock func(u *Udata)

// runFinalizers drains the queue, calling each metamethod with its object.
func (L *State) runFinalizers() {
	for {
		it, ok := L.takeOnePending()
		if !ok {
			return
		}
		gcUnwatch(&it.obj)
		L.callFinalizer(it.obj)
		if ttypetag(&it.obj) == LUA_VUSERDATA {
			u := uvalue(&it.obj)
			if L.g.closing {
				discardUdataC(u)
			} else if st := u.finL.Value(); st != nil {
				u.finSet = false
				setUdataFinalizer(st, u)
			} else {
				discardUdataC(u)
			}
		}
	}
}

// callFinalizer runs the '__gc' metamethod of one object.
func (L *State) callFinalizer(obj Value) {
	mt := gcMetatable(&obj)
	if mt == nil {
		return
	}
	tmv := slotVal(luaH_getshortstr(mt, L.g.tmNames[TM_GC]))
	if !ttisfunction(&tmv) {
		return
	}
	savedTop := L.top
	savedCITop := 0
	if L.ci != nil {
		savedCITop = L.ci.top
		if isLua(L.ci) && L.top < L.ci.top {
			L.top = L.ci.top
		}
	}
	L.checkStack(4)
	if L.ci != nil && L.ci.top < L.top+4 {
		L.ci.top = L.top + 4
	}
	top := L.GetTop()
	L.pushValue(tmv)
	L.pushValue(obj)
	L.ci.callstatus |= CIST_FIN
	oldah := L.allowhook
	L.allowhook = 0
	oldIn := L.g.gcInFinalizer
	L.g.gcInFinalizer = true
	funcIdx := L.top - 2
	status := luaD_pcall(L, func() {
		luaD_callnoyield(L, funcIdx, 0)
	}, funcIdx, 0)
	L.g.gcInFinalizer = oldIn
	L.allowhook = oldah
	L.ci.callstatus &= ^uint16(CIST_FIN)
	if status != LUA_OK {
		msg := "no message"
		if s, ok := L.ToString(-1); ok {
			msg = s
		}
		L.Warning("error in __gc metamethod ("+msg+")", false)
	}
	L.SetTop(top)
	L.top = savedTop
	if L.ci != nil {
		L.ci.top = savedCITop
	}
}

// gcUnwatch clears the "watched" mark of an object, so that a later
// 'setmetatable' can start watching it again.
func gcUnwatch(v *Value) {
	switch ttypetag(v) {
	case LUA_VTABLE:
		t := hvalue(v)
		if t.finalized {
			t.finalized = false
			gcWatched.Add(-1)
		}
	case LUA_VUSERDATA:
		u := uvalue(v)
		if u.finalized {
			u.finalized = false
			gcWatched.Add(-1)
		}
	}
	gcPruneWatch()
}

// pushValue puts a value on top of the stack (the stack must have room).
func (L *State) pushValue(v Value) {
	L.stack[L.top] = slotVal(&v)
	L.top++
}

func makeTableValue(t *Table) Value {
	var v Value
	sethvalue(&v, t)
	return v
}

func makeUdataValue(u *Udata) Value {
	var v Value
	setuvalue(&v, u)
	return v
}

func makeLClosureValue(c *LClosure) Value {
	var v Value
	setclLvalue(&v, c)
	return v
}

func makeCClosureValue(c *CClosure) Value {
	var v Value
	setclCvalue(&v, c)
	return v
}

func makeThreadValue(th *State) Value {
	var v Value
	setthvalue(&v, th)
	return v
}
