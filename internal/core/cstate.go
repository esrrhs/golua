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
	cdlStrCacheSize = 64
	cdlGlbCacheSize = 8
	cdlSnapSlots    = 4
	cdlSnapEntries  = 16
)

type cBridgeCache struct {
	strObjs   [cdlStrCacheSize]*TString
	glbKeys   [cdlGlbCacheSize]*TString
	glbVals   [cdlGlbCacheSize]Value
	glbCount  int
	glbNext   int
	snapCount int
	snapTbls  [cdlSnapSlots]*Table
	snapKeys  [cdlSnapSlots][cdlSnapEntries]Value
	snapVals  [cdlSnapSlots][cdlSnapEntries]Value
}

func (cb *cBridgeCache) clearSnaps() {
	for i := 0; i < cb.snapCount; i++ {
		cb.snapTbls[i] = nil
	}
	cb.snapCount = 0
}
