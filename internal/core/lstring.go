// Translation of lstring.h / lstring.c (PUC-Lua 5.3.4).
//
// Short strings are interned in a C-style open-hash table (bucketed
// []*TString chains keyed by luaS_hash), not map[string]*TString. The map
// kept a second copy of every short as the key; buckets store pointers
// only. Cap maxInternedShort still drops the table under load. Equality
// falls back to content after flush (luaS_eqshrstr). FLAG: Go-GC.
//
// GC helpers luaS_resize / luaS_remove / luaS_clearcache and STRCACHE are
// omitted: Go GC + flush() replace them (intentional; see NOTES.md).
//
// KEEP LUAI_HASHLIMIT step-hash (5.3.4). Do NOT replace with 5.4.9
// every-byte hashing.
package core

import (
	"strings"
)

const (
	LUAI_MAXSHORTLEN = 40 /* llimits.h */
	/*
	** Lua will use at most ~(2^LUAI_HASHLIMIT) bytes from a string to
	** compute its hash (lstring.c 5.3.4 default).
	 */
	LUAI_HASHLIMIT   = 5
	MEMERRMSG        = "not enough memory" /* lstring.c */
	maxInternedShort = 1 << 20             /* Go-only intern cap (FLAG) */
	maxPinnedShort   = 1 << 16             /* opt173: cap pinned constant short strings */
	minStrTabSize    = 128                 /* C MINSTRTABSIZE-ish; power of 2 */
)

/*
** stringTable mirrors C stringtable { TString **hash; int nuse; int size }.
** size is len(hash) and always a power of 2 so hash&mask works.
 */
type stringTable struct {
	hash   []*TString // bucket heads; chains via TString.hnext
	nuse   int
	pinned int // count of ts.pinned entries retained across flush()
}

func newStringTable() *stringTable {
	return &stringTable{hash: make([]*TString, minStrTabSize)}
}

func (tb *stringTable) mask() uint32 {
	return uint32(len(tb.hash) - 1)
}

func (tb *stringTable) get(s string, h uint32) *TString {
	if tb == nil || len(tb.hash) == 0 {
		return nil
	}
	for ts := tb.hash[h&tb.mask()]; ts != nil; ts = ts.hnext {
		if ts.hash == h && ts.val == s {
			return ts
		}
	}
	return nil
}

func (tb *stringTable) getBytes(b []byte, h uint32) *TString {
	if tb == nil || len(tb.hash) == 0 {
		return nil
	}
	for ts := tb.hash[h&tb.mask()]; ts != nil; ts = ts.hnext {
		if ts.hash == h && ts.val == string(b) {
			return ts
		}
	}
	return nil
}

// pin marks a live bytecode-constant / TM short string so stringTable.flush()
// preserves its pointer identity (nd.kp == rc.p in OP_GETTABLE/luaH_getshortstr)
// instead of forcing duplicate TString allocations and memeqbody fallbacks.
func (tb *stringTable) pin(ts *TString) *TString {
	if ts == nil || ts.tt != LUA_VSHRSTR || tb == nil {
		return ts
	}
	if ts.pinned {
		return ts
	}
	if existing := tb.get(ts.val, ts.hash); existing != nil {
		if !existing.pinned && tb.pinned < maxPinnedShort {
			existing.pinned = true
			tb.pinned++
		}
		return existing
	}
	if tb.pinned < maxPinnedShort {
		ts.pinned = true
		tb.pinned++
		tb.put(ts)
	}
	return ts
}

/*
** flush drops ephemeral entries from the intern cache (Go substitute for GC
** unlink via luaS_remove), while retaining pinned bytecode-constant / TM short
** strings so pointer-equality table lookups survive across flushes.
 */
func (tb *stringTable) flush() {
	if tb == nil || tb.nuse == 0 {
		return
	}
	if tb.pinned == 0 {
		// opt164: unlink hnext chains before dropping buckets so live TStrings
		// do not keep dead short strings in their former bucket chain pinned.
		for _, head := range tb.hash {
			for ts := head; ts != nil; {
				next := ts.hnext
				ts.hnext = nil
				ts = next
			}
		}
		tb.hash = make([]*TString, minStrTabSize)
		tb.nuse = 0
		return
	}
	newSize := minStrTabSize
	for newSize < tb.pinned*2 {
		newSize *= 2
	}
	nh := make([]*TString, newSize)
	mask := uint32(newSize - 1)
	kept := 0
	for _, head := range tb.hash {
		for ts := head; ts != nil; {
			next := ts.hnext
			if ts.pinned {
				i := ts.hash & mask
				ts.hnext = nh[i]
				nh[i] = ts
				kept++
			} else {
				ts.hnext = nil
			}
			ts = next
		}
	}
	tb.hash = nh
	tb.nuse = kept
	tb.pinned = kept
}

// flushEighth drops ~1/8 of buckets (rotating by gen) so most short-string
// pointer identity survives between GC steps. Full flush remains for the
// put() cap path. gen should increase monotonically (gcInternFlushN).
func (tb *stringTable) flushEighth(gen int) {
	if tb == nil || tb.nuse == 0 {
		return
	}
	n := len(tb.hash)
	if n == 0 {
		return
	}
	stride := n / 8
	if stride < 1 {
		stride = 1
	}
	start := (gen * stride) % n
	end := start + stride
	if end > n {
		end = n
	}
	for i := start; i < end; i++ {
		var kept *TString
		for ts := tb.hash[i]; ts != nil; {
			next := ts.hnext
			if ts.pinned {
				ts.hnext = kept
				kept = ts
			} else {
				ts.hnext = nil
				tb.nuse--
			}
			ts = next
		}
		tb.hash[i] = kept
	}
	if tb.nuse < 0 {
		tb.nuse = 0
	}
}

func (tb *stringTable) resize(newSize int) {
	if newSize < minStrTabSize {
		newSize = minStrTabSize
	}
	nh := make([]*TString, newSize)
	mask := uint32(newSize - 1)
	for _, head := range tb.hash {
		for ts := head; ts != nil; {
			next := ts.hnext
			i := ts.hash & mask
			ts.hnext = nh[i]
			nh[i] = ts
			ts = next
		}
	}
	tb.hash = nh
}

/*
** put interns ts (already hashed). Past the cap the cache is dropped so
** unbounded short-string invention cannot pin every entry forever.
** Grows when nuse exceeds bucket count (C: nuse > size → luaS_resize*2).
 */
func (tb *stringTable) put(ts *TString) {
	if tb.nuse >= maxInternedShort {
		tb.flush()
	}
	if tb.nuse >= len(tb.hash) {
		tb.resize(len(tb.hash) * 2)
	}
	i := ts.hash & tb.mask()
	ts.hnext = tb.hash[i]
	tb.hash[i] = ts
	tb.nuse++
}

/*
** equality for long strings
** lstring.c luaS_eqlngstr
 */
func luaS_eqlngstr(a, b *TString) bool {
	return a == b || /* same instance or... */
		(len(a.val) == len(b.val) && a.val == b.val) /* equal length+contents */
}

/*
** luaS_hash — lstring.c 5.3.4:
**   h = seed ^ l;
**   step = (l >> LUAI_HASHLIMIT) + 1;
**   for (; l >= step; l -= step)
**     h ^= ((h<<5) + (h>>2) + cast_byte(str[l - 1]));
** Go uses a separate index i so len(str) stays intact; same samples.
 */
func luaS_hash(str string, seed uint32) uint32 {
	l := len(str)
	h := seed ^ uint32(l)
	step := (l >> LUAI_HASHLIMIT) + 1
	for i := l; i >= step; i -= step {
		h ^= (h << 5) + (h >> 2) + uint32(str[i-1]) /* cast_byte */
	}
	return h
}

// luaS_hashBytes is luaS_hash on a byte slice without allocating a string.
func luaS_hashBytes(b []byte, seed uint32) uint32 {
	l := len(b)
	h := seed ^ uint32(l)
	step := (l >> LUAI_HASHLIMIT) + 1
	for i := l; i >= step; i -= step {
		h ^= (h << 5) + (h >> 2) + uint32(b[i-1])
	}
	return h
}

/*
** luaS_hashlongstr — lstring.c (extra==0 → compute and cache hash).
** Seed was stored in ts.hash at createstrobj (G(L)->seed). L is unused
** for the hash itself; kept so call sites (ltable) need no signature change.
 */
func luaS_hashlongstr(L *State, ts *TString) uint32 {
	_ = L
	if ts.extra == 0 { /* no hash? */
		ts.hash = luaS_hash(ts.val, ts.hash) /* seed was stored in hash */
		ts.extra = 1                         /* now it has its hash */
	}
	return ts.hash
}

/*
** luaS_eqshrstr — C eqshrstr (lstring.h) is pointer-only (always interned).
** After a Go flush, equal shorts may be distinct objects; fall back to
** hash+content so Lua equality stays correct. FLAG: companion to intern map.
 */
func luaS_eqshrstr(a, b *TString) bool {
	return a == b || (a.hash == b.hash && a.val == b.val)
}

/*
** omitted (FLAG Go-GC):
**   void luaS_resize (lua_State *L, int newsize);
**   void luaS_clearcache (global_State *g);
**   void luaS_remove (lua_State *L, TString *ts);
** C open-hash rehash / white-strcache scrub / unlink. Go: map + flush().
 */

/*
** luaS_init — lstring.c:
**   luaS_resize(L, MINSTRTABSIZE);
**   g->memerrmsg = luaS_newliteral(L, MEMERRMSG); luaC_fix(...);
**   fill strcache with memerrmsg.
** Go: ensure intern table; create memErrMsg if missing (lstate may have
** already done so). No STRCACHE / no fix().
 */
func luaS_init(L *State) {
	if L.g.strt == nil {
		L.g.strt = newStringTable() /* ≈ luaS_resize(L, MINSTRTABSIZE) */
	}
	if L.g.memErrMsg == nil {
		L.g.memErrMsg = L.g.strt.pin(luaS_new(L, MEMERRMSG))
	}
}

/*
** createstrobj (static in C) is inlined at internShort / createlngstrobj:
**   o = luaC_newobj(L, tag, sizelstring(l));
**   ts->hash = h; ts->extra = 0; getstr(ts)[l] = '\0';
** Go: &TString{tt, hash, val}; no trailing NUL (immutable Go string).
 */

/*
** luaS_createlngstrobj — lstring.c:
**   createstrobj(L, l, LUA_TLNGSTR, G(L)->seed); ts->u.lnglen = l;
** Go stores content in val (C memcpy's later); length is len(val).
 */
func luaS_createlngstrobj(L *State, s string) *TString {
	return &TString{tt: LUA_TLNGSTR, hash: L.g.seed, val: s} /* extra==0 */
}

/*
** internShort — lstring.c internshrstr (open-hash by luaS_hash; put cap
** + flush replace C dead-resurrect / white unlink).
 */
func (L *State) internShort(s string) *TString {
	tb := L.g.strt
	h := luaS_hash(s, L.g.seed)
	if ts := tb.get(s, h); ts != nil {
		return ts
	}
	/* createstrobj(L, l, LUA_TSHRSTR, h): extra zeroed by struct literal */
	ts := &TString{tt: LUA_TSHRSTR, hash: h, val: s}
	tb.put(ts)
	return ts
}

/*
** luaS_newlstr — lstring.c: short → internshrstr; long → createlngstrobj+memcpy.
** C MAX_SIZE toobig check omitted (Go string / allocation limits).
 */
func luaS_newlstr(L *State, s string) *TString {
	if len(s) <= LUAI_MAXSHORTLEN { /* short string? */
		return L.internShort(s)
	}
	return luaS_createlngstrobj(L, s)
}

/*
** luaS_newlstrBytes — luaS_newlstr from a byte slice (e.g. luaL_pushresult).
** Checks the short-string intern table before allocating a Go string, matching
** C's internshrstr lookup on (str, l) before createstrobj+memcpy.
 */
func luaS_newlstrBytes(L *State, b []byte) *TString {
	if len(b) <= LUAI_MAXSHORTLEN { /* short string? */
		tb := L.g.strt
		h := luaS_hashBytes(b, L.g.seed)
		if ts := tb.getBytes(b, h); ts != nil {
			return ts
		}
		s := string(b)
		ts := &TString{tt: LUA_TSHRSTR, hash: h, val: s}
		tb.put(ts)
		return ts
	}
	return luaS_createlngstrobj(L, string(b))
}

/*
** luaS_new — lstring.c routes through STRCACHE then strlen+newlstr.
** Go has no STRCACHE; equivalent to luaS_newlstr for a Go string.
 */
func luaS_new(L *State, s string) *TString { return luaS_newlstr(L, s) }

/*
** luaS_newCStr — C luaS_new(const char*): strlen stops at first '\0'.
** Needed for Go strings that may embed NUL (e.g. chunk names from load).
 */
func luaS_newCStr(L *State, s string) *TString {
	if i := strings.IndexByte(s, 0); i >= 0 {
		s = s[:i]
	}
	return luaS_newlstr(L, s)
}

/*
** luaS_newudata — lstring.c 5.3.4:
**   Udata *luaS_newudata(lua_State *L, size_t s);
** allocates sizeludata(s), sets len=s, metatable=NULL, one nil uservalue.
** Go: val any is the intentional port of the byte blob (and cgo blocks);
** always one uservalue slot (no 5.4 nuvalue / uv[]). Callers may set
** len / cblock elsewhere. MAX_SIZE toobig omitted.
 */
func luaS_newudata(L *State, val any) *Udata {
	_ = L
	u := &Udata{val: val, metatable: nil}
	setnilvalue(&u.user) /* setuservalue(L, u, luaO_nilobject) */
	return u
}

/* Header macros (lstring.h) not separate Go symbols:
**   sizelstring / sizeludata / sizeudata — Go GC / len(val); unused.
**   luaS_newliteral(L, s) — callers use luaS_new / luaS_newlstr.
**   isreserved(s) — llex isreservedToken map (no GC-pinned extra token id).
**   eqshrstr(a,b) — luaS_eqshrstr (with flush-safe content fallback).
 */
