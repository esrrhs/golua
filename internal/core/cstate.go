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
	cdlSnapEntries  = 64  // CDL_SNAP_ENTRIES
	cdlIterMax      = 16  // CDL_ITER_MAX
	cdlIterChunk    = 64  // CDL_ITER_CHUNK
	cdlSubTables    = 64  // CDL_SUB_TABLES
	cdlSubEntries   = 512 // CDL_SUB_ENTRIES
)

// cdlIterGoBuf holds Go-side Value mirrors for C-side lua_next streaming chunks
// and prefetched child sub-tables. Lazily allocated on first cdl_next_slow.
type cdlIterGoBuf struct {
	keys     [cdlIterMax][cdlIterChunk]Value
	vals     [cdlIterMax][cdlIterChunk]Value
	frameLen [cdlIterMax]int
	used     int
	subKeys  [cdlSubEntries]Value
	subVals  [cdlSubEntries]Value
	subUsed  int
}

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
	iterBuf   *cdlIterGoBuf

	// Last Go values copied into the C virtual stack. A later sync skips a
	// slot when the live value still matches, so C still holds it.
	slotTT [cdlVStackMax]int32
	slotI  [cdlVStackMax]int64
	slotP  [cdlVStackMax]uintptr
	slotMT [cdlVStackMax]uint8
	slotN  int
	// Typed pins avoid any-boxing cost of opt87/88.
	slotLive [cdlVStackMax]*Table
	upLive   [cdlUpvalMax]*Table

	upTT       [cdlUpvalMax]int32
	upI        [cdlUpvalMax]int64
	upP        [cdlUpvalMax]uintptr
	upMT       [cdlUpvalMax]uint8
	upN        int
	syncCl     unsafe.Pointer
	syncClLive *CClosure
}

func (cb *cBridgeCache) clearSnaps() {
	for i := 0; i < cb.snapCount; i++ {
		cb.snapTbls[i] = nil
		// Drop Value copies so GC can reclaim table contents; previously
		// only snapTbls was cleared and keys/vals kept pinning objects.
		for j := range cb.snapKeys[i] {
			cb.snapKeys[i][j] = Value{}
			cb.snapVals[i][j] = Value{}
		}
	}
	cb.snapCount = 0
}

func (cb *cBridgeCache) clearIterBuf() {
	b := cb.iterBuf
	if b == nil {
		return
	}
	if b.used > 0 {
		for i := 0; i < b.used; i++ {
			if n := b.frameLen[i]; n > 0 {
				clear(b.keys[i][:n])
				clear(b.vals[i][:n])
				b.frameLen[i] = 0
			}
		}
		b.used = 0
	}
	if b.subUsed > 0 {
		clear(b.subKeys[:b.subUsed])
		clear(b.subVals[:b.subUsed])
		b.subUsed = 0
	}
}
