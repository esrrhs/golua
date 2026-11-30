package core

import (
	"sync"
	"unsafe"
)

// cstateBlock is one malloc'd lua_State handle. The type lives in every
// build so State can point at it; only the cgo backend allocates one,
// and only that backend frees it.
type cstateBlock struct {
	base unsafe.Pointer
	id   uintptr
	g    *globalState // so release can untrack after the State is gone
	once sync.Once
}

const (
	cdlStrCacheSize = 128 // CDL_STRCACHE_SIZE
	cdlVStackMax    = 128 // CDL_VSTACK_MAX
	cdlUpvalMax     = 4   // CDL_UPVAL_MAX
	cdlGlbCacheSize = 8
	cdlSnapSlots    = 4
	cdlSnapEntries  = 16
)

type cBridgeCache struct {
	strObjs   [cdlStrCacheSize]*TString
	strSnap   [cdlStrCacheSize]*TString // flush-time copy; reused so the tape does not allocate
	glbKeys   [cdlGlbCacheSize]*TString
	glbVals   [cdlGlbCacheSize]Value
	glbCount  int
	glbNext   int
	glbTable  *Table
	glbClean  bool
	snapCount int
	snapTbls  [cdlSnapSlots]*Table
	snapKeys  [cdlSnapSlots][cdlSnapEntries]Value
	snapVals  [cdlSnapSlots][cdlSnapEntries]Value

	// Last Go values copied into the C virtual stack. A later sync skips a
	// slot when the live value still matches, so C still holds it.
	slotTT [cdlVStackMax]int32
	slotI  [cdlVStackMax]int64
	slotP  [cdlVStackMax]unsafe.Pointer
	slotMT [cdlVStackMax]uint8
	slotN  int

	upTT   [cdlUpvalMax]int32
	upI    [cdlUpvalMax]int64
	upP    [cdlUpvalMax]unsafe.Pointer
	upMT   [cdlUpvalMax]uint8
	upN    int
	syncCl unsafe.Pointer
}

// cdlNoteTableWrite drops the C global cache when t is the cached globals
// table. Writes to any other table leave it alone.
func cdlNoteTableWrite(L *State, t *Table) {
	if L == nil || t == nil {
		return
	}
	cb := L.cBridge
	if cb != nil && cb.glbClean && cb.glbTable == t {
		cb.glbClean = false
	}
}

func (cb *cBridgeCache) clearSnaps() {
	for i := 0; i < cb.snapCount; i++ {
		cb.snapTbls[i] = nil
	}
	cb.snapCount = 0
}
