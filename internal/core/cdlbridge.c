/*
** cdlbridge.c -- the four C API functions that Go cannot express.
**
** lua_pushfstring, lua_pushvfstring, luaL_error and lua_gc take '...',
** and neither direction of the cgo boundary can: a //export-ed Go
** function has a fixed signature, and cgo will not call a variadic C
** function from Go.  So these four are written in C, walk their own
** va_list, and hand the result to the Go side through the callbacks
** declared in cdlbridge.h.
**
** The formatting is *not* printf's.  luaO_pushvfstring (lobject.c) has
** its own set of conversions and rejects everything else:
**
**   %%  a percent sign          %s  a string (NULL prints "(null)")
**   %c  an int as a character   %d  an int, printed as a Lua integer
**   %I  a lua_Integer           %f  a lua_Number, printed "%.14g"
**   %p  a pointer, as "0x%p"    %U  a long, as a UTF-8 sequence
**
** anything else is a Lua error, "invalid option '%X' to
** 'lua_pushfstring'".  printf would both accept more ('%.2f', '%lld')
** and print %d as C's int rather than Lua's, so it cannot be used.
*/

#include <ctype.h>
#include <stdlib.h>
#include <locale.h>
#include <time.h>
#include <string.h>

#ifdef _WIN32
#include <io.h>
#else
#include <unistd.h>
#endif

#include "cdlbridge.h"

/* Everything in this file exists to serve a host that can load a
   shared object, and the four variadic functions at the heart of it
   are only reachable from one: there is no dlopen on Windows, and
   every Go file that asks for any of this is built on unix only, so
   the callbacks they call would not be defined there either.  The
   file is still compiled -- see cdlbridge_nowin.go -- so it compiles
   to nothing. */
#if !defined(_WIN32)

/* formatted scratch buffers not yet freed. Tests watch this: a leak in
   lua_pushfstring shows up as it climbing. */
static int cdl_out_live;

/* ---- the growable buffer the formatter writes into ---- */

typedef struct {
  char *p;
  size_t len;
  size_t cap;
} cdl_SB;

static int cdl_sb_reserve(cdl_SB *b, size_t extra) {
  if (b->len + extra + 1 <= b->cap) return 1;
  size_t cap = b->cap ? b->cap : 128;
  while (cap < b->len + extra + 1) cap *= 2;
  char *p = (char *)realloc(b->p, cap);
  if (p == NULL) return 0;
  b->p = p;
  b->cap = cap;
  return 1;
}

static int cdl_sb_put(cdl_SB *b, const char *s, size_t n) {
  if (!cdl_sb_reserve(b, n)) return 0;
  memcpy(b->p + b->len, s, n);
  b->len += n;
  b->p[b->len] = 0;
  return 1;
}

static int cdl_sb_printf(cdl_SB *b, const char *fmt, ...) {
  va_list ap;
  int n;
  va_start(ap, fmt);
  if (!cdl_sb_reserve(b, 64)) { va_end(ap); return 0; }
  n = vsnprintf(b->p + b->len, b->cap - b->len, fmt, ap);
  va_end(ap);
  if (n < 0) return 0;
  if ((size_t)n >= b->cap - b->len) { /* did not fit: retry with room */
    if (!cdl_sb_reserve(b, (size_t)n)) return 0;
    va_start(ap, fmt);
    vsnprintf(b->p + b->len, b->cap - b->len, fmt, ap);
    va_end(ap);
  }
  b->len += (size_t)n;
  b->p[b->len] = 0;
  return 1;
}

static int cdl_fmt_fail(cdl_SB *b) {
  free(b->p);
  b->p = NULL;
  return 0 - 1;
}

/* ---- luaO_utf8esc (lobject.c), for %U ---- */
#define CDL_UTF8BUFFSZ 16
static int cdl_utf8esc(char *buff, unsigned long x) {
  int n = 1; /* bytes put in the buffer, backwards */
  if (x < 0x80) { /* ascii? */
    buff[CDL_UTF8BUFFSZ - 1] = (char)x;
  } else { /* needs continuation bytes */
    unsigned int mfb = 0x3f; /* maximum that fits in the first byte */
    do {
      buff[CDL_UTF8BUFFSZ - (n++)] = (char)(0x80 | (x & 0x3f));
      x >>= 6;         /* remove the bits just added */
      mfb >>= 1;       /* one less bit available in the first byte */
    } while (mfb > 0 && x > mfb); /* guard against 64-bit unsigned long underflow */
    buff[CDL_UTF8BUFFSZ - n] = (char)((~mfb << 1) | x); /* the first byte */
  }
  return n;
}

/*
** cdl_vformat renders fmt/argp the way luaO_pushvfstring does.  It
** answers 0 on success (with the text in *out, malloc'd, and byte length
** in *outlen), 1 when the format names an option Lua does not have, and
** -1 when it ran out of memory.  *opt is then the offending character.
*/
static int cdl_vformat(lua_State *L, const char *fmt, va_list argp, char **out,
                       size_t *outlen, int *opt) {
  cdl_SB b;
  b.p = NULL;
  b.len = b.cap = 0;
  *outlen = 0;
  while (*fmt != 0) {
    const char *e = strchr(fmt, '%');
    if (e == NULL) { /* no more '%': the rest is literal */
      if (!cdl_sb_put(&b, fmt, strlen(fmt))) return cdl_fmt_fail(&b);
      break;
    }
    if (e > fmt && !cdl_sb_put(&b, fmt, (size_t)(e - fmt))) return cdl_fmt_fail(&b);
    if (e[1] == 0) { /* trailing '%': invalid option '%<\0>' (lobject.c) */
      *opt = 0;
      free(b.p);
      *out = NULL;
      return 1;
    }
    switch (e[1]) {
      case 's': {
        const char *s = va_arg(argp, char *);
        if (s == NULL) s = "(null)";
        if (!cdl_sb_put(&b, s, strlen(s))) return cdl_fmt_fail(&b);
        break;
      }
      case 'c': {
        unsigned char uc = (unsigned char)(char)va_arg(argp, int);
        if (uc >= 0x20 && uc <= 0x7e) {
          char c = (char)uc;
          if (!cdl_sb_put(&b, &c, 1)) return cdl_fmt_fail(&b);
        } else {
          if (!cdl_sb_printf(&b, "<\\%d>", (int)uc)) return cdl_fmt_fail(&b);
        }
        break;
      }
      case 'd': {
        /* an int, printed the way Lua prints an integer */
        if (!cdl_sb_printf(&b, "%lld", (long long)va_arg(argp, int))) return cdl_fmt_fail(&b);
        break;
      }
      case 'I': {
        if (!cdl_sb_printf(&b, "%lld", (long long)va_arg(argp, lua_Integer)))
          return cdl_fmt_fail(&b);
        break;
      }
      case 'f': {
        /* LUAI_NUMFFORMAT, plus locale decpoint + '0' when it looks like an int */
        double d = (double)va_arg(argp, lua_Number);
        size_t at = b.len;
        if (!cdl_sb_printf(&b, "%.14g", d)) return cdl_fmt_fail(&b);
        if (strspn(b.p + at, "-0123456789") == b.len - at) {
          const char *dp = cdl_decpoint();
          if (dp == NULL || dp[0] == 0) dp = ".";
          if (!cdl_sb_put(&b, dp, strlen(dp))) return cdl_fmt_fail(&b);
          if (!cdl_sb_put(&b, "0", 1)) return cdl_fmt_fail(&b);
        }
        break;
      }
      case 'p': {
        /* lua_pointer2str is a bare "%p", not "%p" with "0x" in front */
        void *p = va_arg(argp, void *);
        if (!cdl_sb_printf(&b, "%p", p)) return cdl_fmt_fail(&b);
        break;
      }
      case 'U': {
        char bf[CDL_UTF8BUFFSZ];
        int n = cdl_utf8esc(bf, (unsigned long)va_arg(argp, long));
        if (!cdl_sb_put(&b, bf + CDL_UTF8BUFFSZ - n, (size_t)n)) return cdl_fmt_fail(&b);
        break;
      }
      case '%': {
        if (!cdl_sb_put(&b, "%", 1)) return cdl_fmt_fail(&b);
        break;
      }
      default: {
        *opt = (unsigned char)e[1];
        free(b.p);
        *out = NULL;
        return 1;
      }
    }
    fmt = e + 2; /* the '%' and the specifier */
  }
  if (b.p == NULL) { /* nothing at all was written */
    b.p = (char *)malloc(1);
    if (b.p == NULL) return cdl_fmt_fail(&b);
    b.p[0] = 0;
  }
  *out = b.p;
  *outlen = b.len;
  return 0;
}

const char *lua_pushvfstring(lua_State *L, const char *fmt, va_list ap) {
  char *out = NULL;
  size_t outlen = 0;
  int opt = 0;
  int st = cdl_vformat(L, fmt, ap, &out, &outlen, &opt);
  if (st == 1) { /* an option Lua does not have: raise, as C does */
    cdl_badopt_cb(L, opt);
    return NULL;
  }
  if (st != 0 || out == NULL) {
    free(out);
    return NULL;
  }
  /* out is a scratch copy. C is given the Lua string's own pointer,
     which stays valid while that value does, and out is freed here
     instead of being leaked or parked in a ring. */
  cdl_out_live++;
  char *ret = cdl_pushlstring_cb(L, out, outlen);
  free(out);
  cdl_out_live--;
  return ret;
}

int cdl_out_live_count(void) { return cdl_out_live; }

const char *cdl_test_one_fstring(lua_State *L, int i) {
  return lua_pushfstring(L, "i=%d", i);
}

const char *lua_pushfstring(lua_State *L, const char *fmt, ...) {
  va_list ap;
  const char *r;
  va_start(ap, fmt);
  r = lua_pushvfstring(L, fmt, ap);
  va_end(ap);
  return r;
}

/* formatted luaL_error scratch not yet freed. The throw panics out of
   Go and never returns here, so the free has to happen before it. */
static int cdl_err_live;

int luaL_error(lua_State *L, const char *fmt, ...) {
  va_list ap;
  char *out = NULL;
  size_t outlen = 0;
  int opt = 0;
  int st;
  va_start(ap, fmt);
  st = cdl_vformat(L, fmt, ap, &out, &outlen, &opt);
  va_end(ap);
  if (st == 1) {
    cdl_error_badopt_cb(L, opt);
    return cdl_error_throw_cb(L);
  }
  if (st != 0 || out == NULL) {
    cdl_error_prepare_cb(L, (char *)fmt);
    return cdl_error_throw_cb(L);
  }
  /* Copy into the Lua stack first, free the scratch, then throw. A
     single callback that both pushed and threw would skip this free. */
  cdl_err_live++;
  cdl_error_prepare_len_cb(L, out, outlen);
  free(out);
  cdl_err_live--;
  return cdl_error_throw_cb(L);
}

int cdl_err_live_count(void) { return cdl_err_live; }

/* =====================================================================
** Fast C-side virtual stack & batched write-ops tape (zero cgocallbackg)
** ===================================================================== */

extern void lua_pushcclosure(lua_State *L, lua_CFunction fn, int n);

static inline int cdl_ensure_sync(lua_State *L) {
  if (L == NULL || !L->active) return 0;
  if (!L->synced) {
    cdl_sync_cb(L);
    return L->synced;
  }
  return 1;
}

static inline int cdl_emit_room(lua_State *L) {
  if (L->op_len >= CDL_TAPE_MAX) {
    cdl_flush_sync_cb(L);
    return L->synced;
  }
  return 1;
}

static inline void cdl_emit(lua_State *L, unsigned char op, int a, long long i,
                            size_t len, void *p) {
  cdl_Op *e = &L->tape[L->op_len++];
  e->op = op;
  e->a = a;
  e->i = i;
  e->len = len;
  e->p = p;
}

static int cdl_arena_put(lua_State *L, const char *s, size_t len) {
  int off;
  if (len > (size_t)0x3fffffff) return -1;
  if (L->str_used + (int)len > L->str_cap) {
    int newcap = (L->str_cap == 0) ? 4096 : L->str_cap * 2;
    char *np;
    while (newcap < L->str_used + (int)len) newcap *= 2;
    np = (char *)realloc(L->str_arena, (size_t)newcap);
    if (np == NULL) return -1;
    L->str_arena = np;
    L->str_cap = newcap;
  }
  off = L->str_used;
  if (len > 0) memcpy(L->str_arena + off, s, len);
  L->str_used += (int)len;
  return off;
}

static inline int cdl_str_cache_hit(cdl_StrCache *e, const char *s, size_t len,
                                    unsigned int h) {
  return e->valid && e->hash == h && e->len == len &&
         (len == 0 || memcmp(e->cstr, s, len) == 0);
}

static inline int cdl_find_str_cache(lua_State *L, const char *s, size_t len,
                                     unsigned int h) {
  int primary = (int)(h & (CDL_STRCACHE_SIZE - 1));
  int alt;
  if (cdl_str_cache_hit(&L->str_cache[primary], s, len, h)) return primary;
  alt = primary ^ 1;
  if (cdl_str_cache_hit(&L->str_cache[alt], s, len, h)) return alt;
  return -1;
}

/* Returns slot pointer for valid stack/upvalue index, NULL otherwise.
   *kind = 1: valid slot; 0: acceptable none/nil; -1: registry/unknown (use slow). */
static inline cdl_Slot *cdl_slot_at(lua_State *L, int idx, int *kind) {
  if (idx > 0) {
    if (idx <= L->top) {
      *kind = 1;
      return &L->slots[idx - 1];
    }
    *kind = 0;
    return NULL;
  }
  if (idx > CDL_REGISTRYINDEX) {
    if (idx == 0) {
      *kind = 0;
      return NULL;
    }
    {
      int abs = L->top + idx + 1;
      if (abs >= 1 && abs <= L->top) {
        *kind = 1;
        return &L->slots[abs - 1];
      }
      *kind = 0;
      return NULL;
    }
  }
  if (idx == CDL_REGISTRYINDEX) {
    *kind = -1;
    return NULL;
  }
  {
    int up = CDL_REGISTRYINDEX - idx;
    if (up >= 1 && up <= L->nupvals) {
      *kind = 1;
      return &L->upvals[up - 1];
    }
    *kind = -1; /* C closure with >4 upvalues or light C func: ask Go */
    return NULL;
  }
}

static inline int cdl_stack_abs(lua_State *L, int idx) {
  if (idx > 0) return (idx <= L->top) ? idx : -1;
  if (idx < 0 && idx > CDL_REGISTRYINDEX) {
    int abs = L->top + idx + 1;
    return (abs >= 1 && abs <= L->top) ? abs : -1;
  }
  return -1;
}

int lua_gettop(lua_State *L) {
  if (cdl_ensure_sync(L)) return L->top;
  return cdl_gettop_slow(L);
}

int lua_absindex(lua_State *L, int idx) {
  if (idx > 0 || idx <= CDL_REGISTRYINDEX) return idx;
  if (cdl_ensure_sync(L)) return L->top + idx + 1;
  return cdl_absindex_slow(L, idx);
}

int lua_checkstack(lua_State *L, int n) {
  if (n < 0) return cdl_checkstack_slow(L, n);
  if (cdl_ensure_sync(L) && L->top + n <= CDL_VSTACK_MAX) {
    if (L->top + n <= 20) return 1;
    if (cdl_emit_room(L)) {
      cdl_emit(L, CDL_OP_CHECKSTACK, n, 0, 0, NULL);
      return 1;
    }
  }
  return cdl_checkstack_slow(L, n);
}

static int cdl_can_pop_op(unsigned char op) {
  switch (op) {
    case CDL_OP_PUSHNIL:
    case CDL_OP_PUSHBOOL:
    case CDL_OP_PUSHINT:
    case CDL_OP_PUSHNUM:
    case CDL_OP_PUSHLIGHTUD:
    case CDL_OP_PUSHCACHEDSTR:
    case CDL_OP_PUSHVALUE:
    case CDL_OP_CREATETABLE:
    case CDL_OP_GETGLOBAL_HIT:
    case CDL_OP_PUSHSNAPKEY:
    case CDL_OP_PUSHSNAPVAL:
    case CDL_OP_PUSHITERKEY:
    case CDL_OP_PUSHITERVAL:
    case CDL_OP_PUSHSUBKEY:
    case CDL_OP_PUSHSUBVAL:
      return 1;
    default:
      return 0;
  }
}

static inline void cdl_invalidate_snaps(lua_State *L) {
  L->snap_count = 0;
  L->iter_depth = 0;
  L->sub_cnt = 0;
  L->no_mut = 0;
}

static inline cdl_SubHdr *cdl_find_sub(cdl_SubPool *sp, long long tbl_id) {
  unsigned long long u = (unsigned long long)tbl_id;
  int h = (int)((u >> 4) ^ (u >> 10)) & (CDL_SUB_TABLES - 1);
  int i;
  for (i = 0; i < 4; i++) {
    cdl_SubHdr *hdr = &sp->hdrs[(h + i) & (CDL_SUB_TABLES - 1)];
    if (hdr->tbl_id == tbl_id) return hdr;
    if (hdr->tbl_id == 0) return NULL;
  }
  return NULL;
}

static inline int cdl_find_snap(lua_State *L, long long tbl_id) {
  int i;
  for (i = 0; i < L->snap_count; i++) {
    if (L->snaps[i].tbl_id == tbl_id) return i;
  }
  return -1;
}

static inline void cdl_pop1_keep_iter(lua_State *L) {
  if (L->op_len > 0 && cdl_can_pop_op(L->tape[L->op_len - 1].op)) {
    L->op_len--;
    L->top--;
  } else {
    L->top--;
    cdl_emit(L, CDL_OP_SETTOP, L->top, 0, 0, NULL);
  }
}

void lua_settop(lua_State *L, int idx) {
  if (cdl_ensure_sync(L)) {
    int new_top = (idx >= 0) ? idx : (L->top + idx + 1);
    if (new_top >= 0 && new_top <= CDL_VSTACK_MAX) {
      if (new_top == L->top) return;
      if (new_top < L->top) {
        while (L->top > new_top && L->op_len > 0 &&
               cdl_can_pop_op(L->tape[L->op_len - 1].op)) {
          L->op_len--;
          L->top--;
        }
        if (L->top > new_top) {
          if (!cdl_emit_room(L)) {
            cdl_settop_slow(L, idx);
            return;
          }
          L->top = new_top;
          cdl_emit(L, CDL_OP_SETTOP, new_top, 0, 0, NULL);
        }
        while (L->iter_depth > 0 &&
               L->top < L->iter_stack[L->iter_depth - 1].key_abs) {
          L->iter_depth--;
        }
        return;
      } else {
        if (cdl_emit_room(L)) {
          int k;
          for (k = L->top; k < new_top; k++) {
            memset(&L->slots[k], 0, sizeof(cdl_Slot));
          }
          L->top = new_top;
          cdl_emit(L, CDL_OP_SETTOP, new_top, 0, 0, NULL);
          return;
        }
      }
    }
  }
  cdl_settop_slow(L, idx);
}

void lua_pop(lua_State *L, int n) { lua_settop(L, -(n)-1); }

void lua_copy(lua_State *L, int fromidx, int toidx) {
  if (cdl_ensure_sync(L)) {
    int fk = 0, tk = 0;
    cdl_Slot *fs = cdl_slot_at(L, fromidx, &fk);
    cdl_Slot *ts = cdl_slot_at(L, toidx, &tk);
    if (tk == 1 && ts != NULL && fk >= 0 && toidx > CDL_REGISTRYINDEX) {
      int tabs = cdl_stack_abs(L, toidx);
      int fabs = (fromidx > CDL_REGISTRYINDEX) ? lua_absindex(L, fromidx) : fromidx;
      if (tabs >= 1 && cdl_emit_room(L)) {
        if (fk == 1 && fs != NULL) {
          *ts = *fs;
        } else {
          memset(ts, 0, sizeof(cdl_Slot));
        }
        cdl_emit(L, CDL_OP_COPY, fabs, (long long)tabs, 0, NULL);
        L->iter_depth = 0;
        return;
      }
    }
  }
  cdl_copy_slow(L, fromidx, toidx);
}

static void cdl_rev_slots(cdl_Slot *s, int from, int to) {
  while (from < to) {
    cdl_Slot tmp = s[from];
    s[from] = s[to];
    s[to] = tmp;
    from++;
    to--;
  }
}

void lua_rotate(lua_State *L, int idx, int n) {
  if (cdl_ensure_sync(L)) {
    int abs = cdl_stack_abs(L, idx);
    if (abs >= 1 && abs <= L->top) {
      int seg = L->top - abs + 1;
      int ok = (n >= 0) ? (n <= seg) : (-n <= seg);
      if (ok && cdl_emit_room(L)) {
        int p = abs - 1;
        int t = L->top - 1;
        int m = (n >= 0) ? (t - n) : (p - n - 1);
        cdl_rev_slots(L->slots, p, m);
        cdl_rev_slots(L->slots, m + 1, t);
        cdl_rev_slots(L->slots, p, t);
        cdl_emit(L, CDL_OP_ROTATE, abs, (long long)n, 0, NULL);
        L->iter_depth = 0;
        return;
      }
    }
  }
  cdl_rotate_slow(L, idx, n);
}

void lua_insert(lua_State *L, int idx) { lua_rotate(L, idx, 1); }

void lua_remove(lua_State *L, int idx) {
  lua_rotate(L, idx, -1);
  lua_pop(L, 1);
}

/* ---- types & inspection ---- */

static const char *const cdl_type_literals[11] = {
    "no value", "nil",      "boolean",  "userdata", "number",
    "string",   "table",    "function", "userdata", "thread",
    "proto"};

const char *lua_typename(lua_State *L, int tp) {
  (void)L;
  if (tp >= -1 && tp <= 9) return cdl_type_literals[tp + 1];
  return "no value";
}

int lua_type(lua_State *L, int idx) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) return (int)(s->tt & 0x0F);
    if (kind == 0) return CDL_TNONE;
  }
  return cdl_type_slow(L, idx);
}

int lua_isnone(lua_State *L, int idx) { return lua_type(L, idx) == CDL_TNONE; }
int lua_isnil(lua_State *L, int idx) { return lua_type(L, idx) == CDL_TNIL; }
int lua_isnoneornil(lua_State *L, int idx) { return lua_type(L, idx) <= 0; }
int lua_isboolean(lua_State *L, int idx) { return lua_type(L, idx) == CDL_TBOOLEAN; }
int lua_istable(lua_State *L, int idx) { return lua_type(L, idx) == CDL_TTABLE; }
int lua_isfunction(lua_State *L, int idx) { return lua_type(L, idx) == CDL_TFUNCTION; }
int lua_isthread(lua_State *L, int idx) { return lua_type(L, idx) == CDL_TTHREAD; }
int lua_islightuserdata(lua_State *L, int idx) { return lua_type(L, idx) == CDL_TLIGHTUSERDATA; }
int lua_isuserdata(lua_State *L, int idx) {
  int t = lua_type(L, idx);
  return t == CDL_TUSERDATA || t == CDL_TLIGHTUSERDATA;
}
int lua_isstring(lua_State *L, int idx) {
  int t = lua_type(L, idx);
  return t == CDL_TSTRING || t == CDL_TNUMBER;
}
int lua_isinteger(lua_State *L, int idx) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) return s->tt == CDL_VNUMINT;
    if (kind == 0) return 0;
  }
  {
    int ok = 0;
    (void)cdl_tointegerx_slow(L, idx, &ok);
    return ok;
  }
}
int lua_isnumber(lua_State *L, int idx) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) {
      int t = s->tt & 0x0F;
      if (t == CDL_TNUMBER) return 1;
      if (t != CDL_TSTRING) return 0;
    } else if (kind == 0) {
      return 0;
    }
  }
  return cdl_isnumber_slow(L, idx);
}
int lua_iscfunction(lua_State *L, int idx) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) {
      int vtag = s->tt & 0x3F;
      return vtag == 0x16 || vtag == 0x26; /* LUA_VLCF or LUA_VCCL */
    }
    if (kind == 0) return 0;
  }
  return cdl_iscfunction_slow(L, idx);
}

/* ---- conversions (C <- stack) ---- */

int lua_toboolean(lua_State *L, int idx) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) {
      return !(s->tt == CDL_TNIL || (s->tt == CDL_TBOOLEAN && s->i == 0));
    }
    if (kind == 0) return 0;
  }
  return cdl_toboolean_slow(L, idx);
}

lua_Integer lua_tointegerx(lua_State *L, int idx, int *isnum) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) {
      if (s->tt == CDL_VNUMINT) {
        if (isnum != NULL) *isnum = 1;
        return (lua_Integer)s->i;
      }
      if ((s->tt & 0x0F) != CDL_TNUMBER && (s->tt & 0x0F) != CDL_TSTRING) {
        if (isnum != NULL) *isnum = 0;
        return 0;
      }
    } else if (kind == 0) {
      if (isnum != NULL) *isnum = 0;
      return 0;
    }
  }
  return cdl_tointegerx_slow(L, idx, isnum);
}

lua_Integer lua_tointeger(lua_State *L, int idx) {
  return lua_tointegerx(L, idx, NULL);
}

lua_Number lua_tonumberx(lua_State *L, int idx, int *isnum) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) {
      if (s->tt == CDL_VNUMFLT) {
        double d;
        memcpy(&d, &s->i, sizeof(double));
        if (isnum != NULL) *isnum = 1;
        return (lua_Number)d;
      }
      if (s->tt == CDL_VNUMINT) {
        if (isnum != NULL) *isnum = 1;
        return (lua_Number)s->i;
      }
      if ((s->tt & 0x0F) != CDL_TSTRING) {
        if (isnum != NULL) *isnum = 0;
        return 0.0;
      }
    } else if (kind == 0) {
      if (isnum != NULL) *isnum = 0;
      return 0.0;
    }
  }
  return cdl_tonumberx_slow(L, idx, isnum);
}

lua_Number lua_tonumber(lua_State *L, int idx) {
  return lua_tonumberx(L, idx, NULL);
}

const char *lua_tolstring(lua_State *L, int idx, size_t *len) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) {
      int t = s->tt & 0x0F;
      if (t == CDL_TSTRING && (s->flags & CDL_SLOT_HAS_PTR)) {
        if (len != NULL) *len = s->slen;
        return (const char *)s->ptr;
      }
      if (t != CDL_TSTRING && t != CDL_TNUMBER) {
        if (len != NULL) *len = 0;
        return NULL;
      }
    } else if (kind == 0) {
      if (len != NULL) *len = 0;
      return NULL;
    }
  }
  return cdl_tolstring_slow(L, idx, len);
}

const char *lua_tostring(lua_State *L, int idx) {
  return lua_tolstring(L, idx, NULL);
}

size_t lua_rawlen(lua_State *L, int idx) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) {
      int t = s->tt & 0x0F;
      if (t == CDL_TSTRING || s->tt == CDL_VUSERDATA_CTB) return s->slen;
      if (t != CDL_TTABLE) return 0;
      if (s->i != 0 && L->snap_count > 0) {
        int sn_idx = cdl_find_snap(L, s->i);
        if (sn_idx >= 0) {
          cdl_TblSnap *sn = &L->snaps[sn_idx];
          if (sn->count == sn->dense_prefix) {
            return (size_t)sn->dense_prefix;
          }
        }
      }
    } else if (kind == 0) {
      return 0;
    }
  }
  return cdl_rawlen_slow(L, idx);
}

void *lua_touserdata(lua_State *L, int idx) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1) {
      if ((s->tt == CDL_TLIGHTUSERDATA || s->tt == CDL_VUSERDATA_CTB) &&
          (s->flags & CDL_SLOT_HAS_PTR)) {
        return s->ptr;
      }
      if (s->tt != CDL_TLIGHTUSERDATA && s->tt != CDL_VUSERDATA_CTB) {
        return NULL;
      }
    } else if (kind == 0) {
      return NULL;
    }
  }
  return cdl_touserdata_slow(L, idx);
}

/* ---- push functions (C -> stack + tape) ---- */

void lua_pushnil(lua_State *L) {
  if (cdl_ensure_sync(L) && cdl_emit_room(L) && L->top < CDL_VSTACK_MAX) {
    cdl_Slot *s = &L->slots[L->top++];
    memset(s, 0, sizeof(cdl_Slot));
    cdl_emit(L, CDL_OP_PUSHNIL, 0, 0, 0, NULL);
    return;
  }
  cdl_pushnil_slow(L);
}

void lua_pushboolean(lua_State *L, int b) {
  int bv = (b != 0) ? 1 : 0;
  if (cdl_ensure_sync(L) && cdl_emit_room(L) && L->top < CDL_VSTACK_MAX) {
    cdl_Slot *s = &L->slots[L->top++];
    s->i = bv;
    s->ptr = NULL;
    s->slen = 0;
    s->tt = CDL_TBOOLEAN;
    s->flags = 0;
    cdl_emit(L, CDL_OP_PUSHBOOL, bv, 0, 0, NULL);
    return;
  }
  cdl_pushboolean_slow(L, bv);
}

void lua_pushinteger(lua_State *L, lua_Integer n) {
  if (cdl_ensure_sync(L) && cdl_emit_room(L) && L->top < CDL_VSTACK_MAX) {
    cdl_Slot *s = &L->slots[L->top++];
    s->i = (long long)n;
    s->ptr = NULL;
    s->slen = 0;
    s->tt = CDL_VNUMINT;
    s->flags = 0;
    cdl_emit(L, CDL_OP_PUSHINT, 0, (long long)n, 0, NULL);
    return;
  }
  cdl_pushinteger_slow(L, n);
}

void lua_pushnumber(lua_State *L, lua_Number n) {
  if (cdl_ensure_sync(L) && cdl_emit_room(L) && L->top < CDL_VSTACK_MAX) {
    double d = (double)n;
    long long bits = 0;
    cdl_Slot *s = &L->slots[L->top++];
    memcpy(&bits, &d, sizeof(double));
    s->i = bits;
    s->ptr = NULL;
    s->slen = 0;
    s->tt = CDL_VNUMFLT;
    s->flags = 0;
    cdl_emit(L, CDL_OP_PUSHNUM, 0, bits, 0, NULL);
    return;
  }
  cdl_pushnumber_slow(L, n);
}

void lua_pushlightuserdata(lua_State *L, void *p) {
  if (cdl_ensure_sync(L) && cdl_emit_room(L) && L->top < CDL_VSTACK_MAX) {
    cdl_Slot *s = &L->slots[L->top++];
    s->i = 0;
    s->ptr = p;
    s->slen = 0;
    s->tt = CDL_TLIGHTUSERDATA;
    s->flags = CDL_SLOT_HAS_PTR;
    cdl_emit(L, CDL_OP_PUSHLIGHTUD, 0, 0, 0, p);
    return;
  }
  cdl_pushlightuserdata_slow(L, p);
}

const char *lua_pushlstring(lua_State *L, const char *s, size_t len) {
  const char *src = (s == NULL || len == 0) ? "" : s;
  size_t slen = (s == NULL) ? 0 : len;
  if (cdl_ensure_sync(L) && cdl_emit_room(L) && L->top < CDL_VSTACK_MAX) {
    if (slen <= CDL_MAXSHORTLEN) {
      unsigned int h = cdl_str_hash(src, slen);
      int cslot = cdl_find_str_cache(L, src, slen, h);
      if (cslot >= 0) {
        char *cstr = L->str_cache[cslot].cstr;
        cdl_Slot *dst = &L->slots[L->top++];
        dst->i = 0;
        dst->ptr = cstr;
        dst->slen = slen;
        dst->tt = CDL_VSHRSTR_CTB;
        dst->flags = CDL_SLOT_HAS_PTR;
        cdl_emit(L, CDL_OP_PUSHCACHEDSTR, cslot, 0, slen, NULL);
        return cstr;
      }
    } else {
      char *blk = (char *)malloc(slen + 1);
      if (blk != NULL) {
        cdl_Slot *dst = &L->slots[L->top++];
        memcpy(blk, src, slen);
        blk[slen] = '\0';
        dst->i = 0;
        dst->ptr = blk;
        dst->slen = slen;
        dst->tt = CDL_VLNGSTR_CTB;
        dst->flags = CDL_SLOT_HAS_PTR;
        cdl_emit(L, CDL_OP_PUSHLNGSTR, 0, 0, slen, blk);
        return blk;
      }
    }
  }
  return cdl_pushlstring_slow(L, (char *)src, slen);
}

const char *lua_pushstring(lua_State *L, const char *s) {
  if (s == NULL) {
    lua_pushnil(L);
    return NULL;
  }
  return lua_pushlstring(L, s, strlen(s));
}

void lua_pushvalue(lua_State *L, int idx) {
  if (cdl_ensure_sync(L) && cdl_emit_room(L) && L->top < CDL_VSTACK_MAX) {
    int kind = 0;
    cdl_Slot *src = cdl_slot_at(L, idx, &kind);
    if (kind == 1 && src != NULL) {
      int push_idx = (idx > CDL_REGISTRYINDEX) ? lua_absindex(L, idx) : idx;
      L->slots[L->top++] = *src;
      cdl_emit(L, CDL_OP_PUSHVALUE, push_idx, 0, 0, NULL);
      return;
    }
  }
  cdl_pushvalue_slow(L, idx);
}

/* ---- table & global operations ---- */

void lua_createtable(lua_State *L, int narr, int nrec) {
  if (cdl_ensure_sync(L) && cdl_emit_room(L) && L->top < CDL_VSTACK_MAX) {
    cdl_Slot *s = &L->slots[L->top++];
    s->i = 0;
    s->ptr = NULL;
    s->slen = 0;
    s->tt = CDL_VTABLE_CTB;
    s->flags = CDL_SLOT_NO_MT;
    cdl_emit(L, CDL_OP_CREATETABLE, narr, (long long)nrec, 0, NULL);
    return;
  }
  cdl_createtable_slow(L, narr, nrec);
}

void lua_newtable(lua_State *L) { lua_createtable(L, 0, 0); }

int lua_getmetatable(lua_State *L, int idx) {
  if (cdl_ensure_sync(L)) {
    int kind = 0;
    cdl_Slot *s = cdl_slot_at(L, idx, &kind);
    if (kind == 1 && (s->tt == CDL_VTABLE_CTB || s->tt == CDL_VUSERDATA_CTB) &&
        (s->flags & CDL_SLOT_NO_MT)) {
      return 0;
    }
  }
  return cdl_getmetatable_slow(L, idx);
}

void lua_setfield(lua_State *L, int idx, const char *k) {
  if (k != NULL && cdl_ensure_sync(L) && L->top >= 1) {
    int abs = cdl_stack_abs(L, idx);
    if (abs >= 1 && abs <= L->top) {
      cdl_Slot *ts = &L->slots[abs - 1];
      if (ts->tt == CDL_VTABLE_CTB && (ts->flags & CDL_SLOT_NO_MT) &&
          cdl_emit_room(L)) {
        size_t klen = strlen(k);
        cdl_invalidate_snaps(L);
        if (klen <= CDL_MAXSHORTLEN) {
          unsigned int h = cdl_str_hash(k, klen);
          int cslot = cdl_find_str_cache(L, k, klen, h);
          if (cslot >= 0) {
            L->top--;
            cdl_emit(L, CDL_OP_SETFIELD_CACHED, abs, (long long)cslot, klen, NULL);
            return;
          }
        }
        {
          int off = cdl_arena_put(L, k, klen);
          if (off >= 0) {
            L->top--;
            cdl_emit(L, CDL_OP_SETFIELD_ARENA, abs, (long long)off, klen, NULL);
            return;
          }
        }
      }
    }
  }
  cdl_setfield_slow(L, idx, (char *)k);
}

void lua_seti(lua_State *L, int idx, lua_Integer n) {
  if (cdl_ensure_sync(L) && L->top >= 1) {
    int abs = cdl_stack_abs(L, idx);
    if (abs >= 1 && abs <= L->top) {
      cdl_Slot *ts = &L->slots[abs - 1];
      if (ts->tt == CDL_VTABLE_CTB && (ts->flags & CDL_SLOT_NO_MT) &&
          cdl_emit_room(L)) {
        cdl_invalidate_snaps(L);
        L->top--;
        cdl_emit(L, CDL_OP_SETI, abs, (long long)n, 0, NULL);
        return;
      }
    }
  }
  cdl_seti_slow(L, idx, n);
}

void lua_rawseti(lua_State *L, int idx, lua_Integer n) {
  if (cdl_ensure_sync(L) && L->top >= 1) {
    int abs = cdl_stack_abs(L, idx);
    if (abs >= 1 && abs <= L->top && L->slots[abs - 1].tt == CDL_VTABLE_CTB &&
        cdl_emit_room(L)) {
      cdl_invalidate_snaps(L);
      L->top--;
      cdl_emit(L, CDL_OP_RAWSETI, abs, (long long)n, 0, NULL);
      return;
    }
  }
  cdl_rawseti_slow(L, idx, n);
}

void lua_rawset(lua_State *L, int idx) {
  if (cdl_ensure_sync(L) && L->top >= 2) {
    int abs = cdl_stack_abs(L, idx);
    if (abs >= 1 && abs <= L->top && L->slots[abs - 1].tt == CDL_VTABLE_CTB) {
      cdl_Slot *ks = &L->slots[L->top - 2];
      int valid_key = (ks->tt != CDL_TNIL);
      if (valid_key && ks->tt == CDL_VNUMFLT) {
        double d;
        memcpy(&d, &ks->i, sizeof(double));
        if (d != d) valid_key = 0; /* NaN key raises in Lua */
      }
      if (valid_key && cdl_emit_room(L)) {
        cdl_invalidate_snaps(L);
        L->top -= 2;
        cdl_emit(L, CDL_OP_RAWSET, abs, 0, 0, NULL);
        return;
      }
    }
  }
  cdl_rawset_slow(L, idx);
}

int lua_getglobal(lua_State *L, const char *name) {
  if (name != NULL && cdl_ensure_sync(L) && L->globals_nomt &&
      L->top < CDL_VSTACK_MAX) {
    size_t nlen = strlen(name);
    int g;
    for (g = 0; g < CDL_GLBCACHE_SIZE; g++) {
      cdl_GlbCache *ge = &L->glb_cache[g];
      if (ge->valid && ge->len == nlen && memcmp(ge->name, name, nlen) == 0) {
        if (cdl_emit_room(L) && L->top < CDL_VSTACK_MAX) {
          L->slots[L->top++] = ge->slot;
          cdl_emit(L, CDL_OP_GETGLOBAL_HIT, g, 0, 0, NULL);
          return (int)(ge->slot.tt & 0x0F);
        }
        break;
      }
    }
  }
  return cdl_getglobal_slow(L, (char *)name);
}

void lua_setglobal(lua_State *L, const char *name) {
  if (name != NULL && cdl_ensure_sync(L) && L->globals_nomt && L->top >= 1 &&
      cdl_emit_room(L)) {
    size_t nlen = strlen(name);
    int g;
    for (g = 0; g < CDL_GLBCACHE_SIZE; g++) {
      cdl_GlbCache *ge = &L->glb_cache[g];
      if (ge->valid && ge->len == nlen && memcmp(ge->name, name, nlen) == 0) {
        ge->valid = 0;
      }
    }
    if (nlen <= CDL_MAXSHORTLEN) {
      unsigned int h = cdl_str_hash(name, nlen);
      int cslot = cdl_find_str_cache(L, name, nlen, h);
      if (cslot >= 0) {
        L->top--;
        cdl_emit(L, CDL_OP_SETGLOBAL_CACHED, 0, (long long)cslot, nlen, NULL);
        return;
      }
    }
    {
      int off = cdl_arena_put(L, name, nlen);
      if (off >= 0) {
        L->top--;
        cdl_emit(L, CDL_OP_SETGLOBAL_ARENA, 0, (long long)off, nlen, NULL);
        return;
      }
    }
  }
  cdl_setglobal_slow(L, (char *)name);
}

int lua_getfield(lua_State *L, int idx, const char *k) {
  /* Require snaps before syncing: without a snapshot the slow path does
     its own sync after the real work, so a pre-sync here is pure waste. */
  if (k != NULL && L->snap_count > 0 && cdl_ensure_sync(L) &&
      L->top < CDL_VSTACK_MAX && cdl_emit_room(L)) {
    int kind = 0;
    cdl_Slot *ts = cdl_slot_at(L, idx, &kind);
    if (kind == 1 && ts->tt == CDL_VTABLE_CTB && ts->i != 0) {
      int s = cdl_find_snap(L, ts->i);
      if (s >= 0 && L->snaps[s].no_mt) {
        cdl_TblSnap *sn = &L->snaps[s];
        size_t klen = strlen(k);
        int e;
        for (e = sn->dense_prefix; e < sn->count; e++) {
          cdl_Slot *ks = &sn->keys[e];
          if ((ks->tt & 0x0F) == CDL_TSTRING && ks->slen == klen &&
              (klen == 0 || memcmp(ks->ptr, k, klen) == 0)) {
            L->slots[L->top++] = sn->vals[e];
            cdl_emit(L, CDL_OP_PUSHSNAPVAL, s, e, 0, NULL);
            return (int)(sn->vals[e].tt & 0x0F);
          }
        }
        memset(&L->slots[L->top++], 0, sizeof(cdl_Slot));
        cdl_emit(L, CDL_OP_PUSHNIL, 0, 0, 0, NULL);
        return CDL_TNIL;
      }
    }
  }
  return cdl_getfield_slow(L, idx, (char *)k);
}

int lua_rawgeti(lua_State *L, int idx, lua_Integer n) {
  if (L->snap_count > 0 && cdl_ensure_sync(L) &&
      L->top < CDL_VSTACK_MAX && cdl_emit_room(L)) {
    int kind = 0;
    cdl_Slot *ts = cdl_slot_at(L, idx, &kind);
    if (kind == 1 && ts->tt == CDL_VTABLE_CTB && ts->i != 0) {
      int s = cdl_find_snap(L, ts->i);
      if (s >= 0) {
        cdl_TblSnap *sn = &L->snaps[s];
        if (n >= 1 && n <= (lua_Integer)sn->dense_prefix) {
          int e = (int)(n - 1);
          L->slots[L->top++] = sn->vals[e];
          cdl_emit(L, CDL_OP_PUSHSNAPVAL, s, e, 0, NULL);
          return (int)(sn->vals[e].tt & 0x0F);
        }
        {
          int e;
          for (e = sn->dense_prefix; e < sn->count; e++) {
            cdl_Slot *ks = &sn->keys[e];
            if (ks->tt == CDL_VNUMINT && ks->i == (long long)n) {
              L->slots[L->top++] = sn->vals[e];
              cdl_emit(L, CDL_OP_PUSHSNAPVAL, s, e, 0, NULL);
              return (int)(sn->vals[e].tt & 0x0F);
            }
          }
        }
        memset(&L->slots[L->top++], 0, sizeof(cdl_Slot));
        cdl_emit(L, CDL_OP_PUSHNIL, 0, 0, 0, NULL);
        return CDL_TNIL;
      }
    }
  }
  return cdl_rawgeti_slow(L, idx, n);
}

static inline int cdl_key_slot_eq(const cdl_Slot *ks, const cdl_Slot *prev_k) {
  unsigned char tt = prev_k->tt;
  if (ks->tt != tt) return 0;
  if (tt == CDL_VNUMINT || tt == CDL_VNUMFLT || tt == CDL_TBOOLEAN ||
      tt == CDL_VTABLE_CTB) {
    return ks->i == prev_k->i;
  }
  if (prev_k->flags & CDL_SLOT_HAS_PTR) {
    return (ks->flags & CDL_SLOT_HAS_PTR) && ks->ptr == prev_k->ptr &&
           ks->slen == prev_k->slen;
  }
  return 0;
}

int lua_next(lua_State *L, int idx) {
  if ((L->iter_depth > 0 || L->snap_count > 0 || L->sub_cnt > 0 ||
       (L->synced && L->no_mut)) &&
      cdl_ensure_sync(L) && L->top >= 2) {
    int abs = cdl_stack_abs(L, idx);
    if (abs >= 1 && L->top > abs) {
      int key_abs = L->top;
      cdl_Slot *ts = &L->slots[abs - 1];
      if (ts->tt == CDL_VTABLE_CTB && ts->i != 0) {
        cdl_Slot *ks = &L->slots[key_abs - 1];
        if (ks->tt != CDL_TNIL && L->iter_depth > 0) {
          int d = L->iter_depth - 1;
          cdl_IterFrame *fr = &L->iter_stack[d];
          if (fr->tbl_abs == abs && fr->key_abs == key_abs && fr->tbl_id == ts->i &&
              fr->next_pos >= 1 && fr->next_pos <= fr->count) {
            cdl_Slot *keys;
            cdl_Slot *vals;
            unsigned char op_k, op_v;
            int src_idx;
            int pos_base = 0;
            if (fr->snap_idx >= 0) {
              cdl_TblSnap *sn = &L->snaps[fr->snap_idx];
              keys = sn->keys;
              vals = sn->vals;
              op_k = CDL_OP_PUSHSNAPKEY;
              op_v = CDL_OP_PUSHSNAPVAL;
              src_idx = fr->snap_idx;
            } else if (fr->snap_idx == -2 && L->sub_pool != NULL) {
              keys = &L->sub_pool->keys[fr->sub_off];
              vals = &L->sub_pool->vals[fr->sub_off];
              op_k = CDL_OP_PUSHSUBKEY;
              op_v = CDL_OP_PUSHSUBVAL;
              src_idx = 0;
              pos_base = fr->sub_off;
            } else if (fr->snap_idx == -1 && L->iter_chunks != NULL) {
              cdl_IterChunk *ch = &L->iter_chunks[d];
              keys = ch->keys;
              vals = ch->vals;
              op_k = CDL_OP_PUSHITERKEY;
              op_v = CDL_OP_PUSHITERVAL;
              src_idx = d;
            } else {
              return cdl_next_slow(L, idx);
            }
            if (cdl_key_slot_eq(ks, &keys[fr->next_pos - 1])) {
              if (fr->next_pos == fr->count) {
                if (fr->eof && L->op_len + 1 <= CDL_TAPE_MAX) {
                  L->iter_depth--;
                  cdl_pop1_keep_iter(L);
                  return 0;
                }
              } else if (L->op_len + 3 <= CDL_TAPE_MAX &&
                         L->top + 1 <= CDL_VSTACK_MAX) {
                int pos = fr->next_pos++;
                cdl_pop1_keep_iter(L);
                L->slots[L->top++] = keys[pos];
                cdl_emit(L, op_k, src_idx, pos_base + pos, 0, NULL);
                L->slots[L->top++] = vals[pos];
                cdl_emit(L, op_v, src_idx, pos_base + pos, 0, NULL);
                return 1;
              }
            }
          }
        } else if (ks->tt == CDL_TNIL) {
          if (L->no_mut && (ts->flags & CDL_SLOT_EMPTY_TBL) &&
              L->op_len + 1 <= CDL_TAPE_MAX) {
            while (L->iter_depth > 0 &&
                   L->iter_stack[L->iter_depth - 1].key_abs >= key_abs) {
              L->iter_depth--;
            }
            cdl_pop1_keep_iter(L);
            return 0;
          }
          if (L->sub_cnt > 0 && L->sub_pool != NULL) {
            cdl_SubHdr *hdr = cdl_find_sub(L->sub_pool, ts->i);
            if (hdr != NULL) {
              while (L->iter_depth > 0 &&
                     L->iter_stack[L->iter_depth - 1].key_abs >= key_abs) {
                L->iter_depth--;
              }
              if (hdr->count == 0) {
                if (L->op_len + 1 <= CDL_TAPE_MAX) {
                  cdl_pop1_keep_iter(L);
                  return 0;
                }
              } else if (L->iter_depth < CDL_ITER_MAX &&
                         L->op_len + 3 <= CDL_TAPE_MAX &&
                         L->top + 1 <= CDL_VSTACK_MAX) {
                int off = hdr->off;
                cdl_IterFrame *fr;
                cdl_pop1_keep_iter(L);
                L->slots[L->top++] = L->sub_pool->keys[off];
                cdl_emit(L, CDL_OP_PUSHSUBKEY, 0, off, 0, NULL);
                L->slots[L->top++] = L->sub_pool->vals[off];
                cdl_emit(L, CDL_OP_PUSHSUBVAL, 0, off, 0, NULL);
                fr = &L->iter_stack[L->iter_depth++];
                fr->tbl_id = ts->i;
                fr->tbl_abs = abs;
                fr->key_abs = key_abs;
                fr->snap_idx = -2;
                fr->sub_off = off;
                fr->count = hdr->count;
                fr->next_pos = 1;
                fr->eof = 1;
                return 1;
              }
            }
          }
          if (L->snap_count > 0) {
            int s = cdl_find_snap(L, ts->i);
            if (s >= 0) {
              cdl_TblSnap *sn = &L->snaps[s];
              while (L->iter_depth > 0 &&
                     L->iter_stack[L->iter_depth - 1].key_abs >= key_abs) {
                L->iter_depth--;
              }
              if (sn->count == 0) {
                if (L->op_len + 1 <= CDL_TAPE_MAX) {
                  cdl_pop1_keep_iter(L);
                  return 0;
                }
              } else if (L->iter_depth < CDL_ITER_MAX &&
                         L->op_len + 3 <= CDL_TAPE_MAX &&
                         L->top + 1 <= CDL_VSTACK_MAX) {
                cdl_IterFrame *fr;
                cdl_pop1_keep_iter(L);
                L->slots[L->top++] = sn->keys[0];
                cdl_emit(L, CDL_OP_PUSHSNAPKEY, s, 0, 0, NULL);
                L->slots[L->top++] = sn->vals[0];
                cdl_emit(L, CDL_OP_PUSHSNAPVAL, s, 0, 0, NULL);
                fr = &L->iter_stack[L->iter_depth++];
                fr->tbl_id = ts->i;
                fr->tbl_abs = abs;
                fr->key_abs = key_abs;
                fr->snap_idx = s;
                fr->sub_off = 0;
                fr->count = sn->count;
                fr->next_pos = 1;
                fr->eof = 1;
                return 1;
              }
            }
          }
        }
      }
    }
  }
  return cdl_next_slow(L, idx);
}

void lua_call(lua_State *L, int nargs, int nresults) {
  cdl_call_slow(L, nargs, nresults);
}

int lua_pcall(lua_State *L, int nargs, int nresults, int msgh) {
  return cdl_pcall_slow(L, nargs, nresults, msgh);
}

/* ---- lauxlib argument checkers ---- */

lua_Integer luaL_checkinteger(lua_State *L, int arg) {
  if (cdl_ensure_sync(L) && arg > 0 && arg <= L->top) {
    cdl_Slot *s = &L->slots[arg - 1];
    if (s->tt == CDL_VNUMINT) return (lua_Integer)s->i;
  }
  return cdl_checkinteger_slow(L, arg);
}

lua_Integer luaL_optinteger(lua_State *L, int arg, lua_Integer def) {
  if (cdl_ensure_sync(L) && arg > 0) {
    if (arg > L->top || L->slots[arg - 1].tt == CDL_TNIL) return def;
    if (L->slots[arg - 1].tt == CDL_VNUMINT) return (lua_Integer)L->slots[arg - 1].i;
  }
  return cdl_optinteger_slow(L, arg, def);
}

lua_Number luaL_checknumber(lua_State *L, int arg) {
  if (cdl_ensure_sync(L) && arg > 0 && arg <= L->top) {
    cdl_Slot *s = &L->slots[arg - 1];
    if (s->tt == CDL_VNUMFLT) {
      double d;
      memcpy(&d, &s->i, sizeof(double));
      return (lua_Number)d;
    }
    if (s->tt == CDL_VNUMINT) return (lua_Number)s->i;
  }
  return cdl_checknumber_slow(L, arg);
}

lua_Number luaL_optnumber(lua_State *L, int arg, lua_Number def) {
  if (cdl_ensure_sync(L) && arg > 0) {
    if (arg > L->top || L->slots[arg - 1].tt == CDL_TNIL) return def;
    if (L->slots[arg - 1].tt == CDL_VNUMFLT) {
      double d;
      memcpy(&d, &L->slots[arg - 1].i, sizeof(double));
      return (lua_Number)d;
    }
    if (L->slots[arg - 1].tt == CDL_VNUMINT) {
      return (lua_Number)L->slots[arg - 1].i;
    }
  }
  return cdl_optnumber_slow(L, arg, def);
}

const char *luaL_checklstring(lua_State *L, int arg, size_t *l) {
  if (cdl_ensure_sync(L) && arg > 0 && arg <= L->top) {
    cdl_Slot *s = &L->slots[arg - 1];
    if ((s->tt & 0x0F) == CDL_TSTRING && (s->flags & CDL_SLOT_HAS_PTR)) {
      if (l != NULL) *l = s->slen;
      return (const char *)s->ptr;
    }
  }
  return cdl_checklstring_slow(L, arg, l);
}

const char *luaL_optlstring(lua_State *L, int arg, const char *def, size_t *l) {
  if (cdl_ensure_sync(L) && arg > 0) {
    if (arg > L->top || L->slots[arg - 1].tt == CDL_TNIL) {
      if (l != NULL) *l = (def != NULL) ? strlen(def) : 0;
      return def;
    }
    if ((L->slots[arg - 1].tt & 0x0F) == CDL_TSTRING &&
        (L->slots[arg - 1].flags & CDL_SLOT_HAS_PTR)) {
      if (l != NULL) *l = L->slots[arg - 1].slen;
      return (const char *)L->slots[arg - 1].ptr;
    }
  }
  return cdl_optlstring_slow(L, arg, (char *)def, l);
}

static int cdl_test_boom(lua_State *L) {
  return luaL_error(L, "boom %d (%s)", (int)lua_tointeger(L, 1), "x");
}

int cdl_test_fill_stat(lua_State *L) {
  int prime = lua_toboolean(L, 1);
  lua_settop(L, 0);
  lua_createtable(L, 0, 13);
  lua_pushinteger(L, 1);
  lua_setfield(L, -2, "st_dev");
  lua_pushinteger(L, 42);
  lua_setfield(L, -2, "st_ino");
  lua_pushinteger(L, 33188);
  lua_setfield(L, -2, "st_mode");
  lua_pushinteger(L, 1);
  lua_setfield(L, -2, "st_nlink");
  lua_pushinteger(L, 5);
  lua_setfield(L, -2, "st_size");
  lua_pushinteger(L, (lua_Integer)1795651201LL);
  lua_setfield(L, -2, "st_mtime");
  lua_pushinteger(L, (lua_Integer)1795651200LL);
  lua_setfield(L, -2, "st_ctime");
  if (prime) {
    lua_pushstring(L, "PosixStat");
    lua_settop(L, -2);
  }
  return 1;
}

int cdl_test_error_round(lua_State *L, int n) {
  int i;
  for (i = 0; i < n; i++) {
    lua_pushcclosure(L, cdl_test_boom, 0);
    lua_pushinteger(L, (lua_Integer)i);
    (void)lua_pcall(L, 1, 0, 0);
  }
  return cdl_err_live;
}


/* 5.3.4: no lua_setwarnf / lua_warning */
void cdl_test_install_warnf(lua_State *L, void *ud) { (void)L; (void)ud; }
void *cdl_test_warn_ud_seen(void) { return NULL; }

const char lua_ident[] =
    "$LuaVersion: Lua 5.3.4  Copyright (C) 1994-2017 Lua.org, PUC-Rio $"
    "$LuaAuthors: R. Ierusalimschy, L. H. de Figueiredo, W. Celes $";

int lua_gc(lua_State *L, int what, int data) {
  return cdl_gc_cb(L, what, data, 0, 0);
}

/* The allocator an extension gets from lua_getallocf: PUC-Lua's own
   'l_alloc' (lauxlib.c). It has to be C, because the extension calls
   the pointer it is given -- lpeg compiles a pattern through it, and
   would otherwise jump to nothing at all. */
void *cdl_alloc (void *ud, void *ptr, size_t osize, size_t nsize) {
  (void)ud; (void)osize;  /* not used */
  if (nsize == 0) {
    free(ptr);
    return NULL;
  }
  else
    return realloc(ptr, nsize);
}

void *cdl_allocfn (void) {
  return (void *)cdl_alloc;
}

/* The locale, for os.setlocale. Go has no setlocale of its own, and the
   C library's is the one that decides how a number is written -- so it
   has to be C's, or os.setlocale does nothing that can be seen. */
const char *cdl_setlocale (int cat, const char *name) {
  return setlocale(cat, name);
}

const char *cdl_decpoint (void) {
  struct lconv *lc = localeconv();
  return lc->decimal_point;
}

int cdl_lc_cat (int which) {
  switch (which) {
    case 1: return LC_COLLATE;
    case 2: return LC_CTYPE;
    case 3: return LC_MONETARY;
    case 4: return LC_NUMERIC;
    case 5: return LC_TIME;
    default: return LC_ALL;
  }
}

/* The argument of every ctype function has to be EOF or an unsigned
   char.  A bare 'char' that is negative is undefined, so the cast
   happens here and Go passes the byte as an int. */
int cdl_strcoll (const char *a, const char *b) { return strcoll(a, b); }
int cdl_tolower (int c) { return tolower((unsigned char)c); }
int cdl_toupper (int c) { return toupper((unsigned char)c); }
int cdl_isalpha (int c) { return isalpha((unsigned char)c); }
int cdl_iscntrl (int c) { return iscntrl((unsigned char)c); }
int cdl_isdigit (int c) { return isdigit((unsigned char)c); }
int cdl_isgraph (int c) { return isgraph((unsigned char)c); }
int cdl_islower (int c) { return islower((unsigned char)c); }
int cdl_ispunct (int c) { return ispunct((unsigned char)c); }
int cdl_isspace (int c) { return isspace((unsigned char)c); }
int cdl_isupper (int c) { return isupper((unsigned char)c); }
int cdl_isalnum (int c) { return isalnum((unsigned char)c); }
int cdl_isxdigit (int c) { return isxdigit((unsigned char)c); }

/* os.date's per-specifier strftime.  Broken-down time comes from the C
   library so %z/%Z see tm_gmtoff/tm_zone the way PUC-Lua does. */
size_t cdl_strftime (char *buf, size_t maxsize, const char *fmt,
                     long long epoch, int utc) {
  time_t t = (time_t)epoch;
  struct tm tmr, *stm;
  if (utc)
    stm = gmtime_r(&t, &tmr);
  else
    stm = localtime_r(&t, &tmr);
  if (stm == NULL)
    return (size_t)-1;
  return strftime(buf, maxsize, fmt, stm);
}

long long cdl_mktime (int *sec, int *min, int *hour, int *mday, int *mon,
                      int *year, int *wday, int *yday, int *isdst) {
  struct tm ts;
  time_t t;
  memset(&ts, 0, sizeof(ts));
  ts.tm_sec = *sec;
  ts.tm_min = *min;
  ts.tm_hour = *hour;
  ts.tm_mday = *mday;
  ts.tm_mon = *mon;
  ts.tm_year = *year;
  ts.tm_isdst = *isdst;
  t = mktime(&ts);
  *sec = ts.tm_sec;
  *min = ts.tm_min;
  *hour = ts.tm_hour;
  *mday = ts.tm_mday;
  *mon = ts.tm_mon;
  *year = ts.tm_year;
  *wday = ts.tm_wday;
  *yday = ts.tm_yday;
  *isdst = ts.tm_isdst;
  return (long long)t;
}


/* ---- a file handle as C sees it: see cdlbridge.h ---- */

/* One that never closes anything: it only has to be an address that is
   not NULL, because nothing here ever calls it. */
static int cdl_stream_closef (lua_State *L) { (void)L; return 0; }

FILE *cdl_fdopen (int fd) {
  /* The descriptor is duplicated: the FILE is closed here, and closing
     it must not close the file underneath Go.  Two owners of one
     descriptor would mean that whichever closed first closed the file
     out from under the other, and that the number is free to be handed
     out again before the second one is through with it. */
  int fd2 = dup(fd);
  FILE *f;
  if (fd2 < 0) return NULL;
  f = fdopen(fd2, "r+");
  if (f == NULL) f = fdopen(fd2, "r");
  if (f == NULL) f = fdopen(fd2, "w");
  if (f == NULL) { close(fd2); return NULL; }
  /* Unbuffered: Go does the buffering, and a second buffer on the same
     descriptor would put the two of them out of step. */
  setvbuf(f, NULL, _IONBF, 0);
  return f;
}

void cdl_stream_set (void *block, FILE *f) {
  void **p = (void **)block;
  p[0] = (void *)f;
  p[1] = (void *)&cdl_stream_closef;
}

void cdl_stream_clear (void *block) {
  void **p = (void **)block;
  p[0] = NULL;
  p[1] = NULL;
}

void cdl_stream_close (FILE *f) {
  if (f != NULL) fclose(f);
}

#endif /* !defined(_WIN32) */
