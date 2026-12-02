/*
** cdlbridge.h -- the C side of the dynamic-loading bridge.
**
** This header is for the *host*, not for extensions: include/lua.h and
** include/lauxlib.h are what an extension sees, and this is what the
** host's cgo files see.  The two have to agree on every layout that
** crosses the boundary, and the comments below say which ones those
** are.
**
** Two rules shape it:
**
**   - Nothing here is const-qualified.  cgo declares a //export-ed Go
**     function taking 'char *', and a 'const char *' declaration of
**     the same name is a *different* type in C, so the two would not
**     link.  (This is a host-internal detail; the extension's own
**     header keeps the consts that PUC-Lua has.)
**
**   - Only declarations and 'static inline' helpers live here, because
**     every cgo file in the package includes it: a real definition
**     would be compiled once per file.
**
** The variadic functions -- lua_pushfstring, lua_pushvfstring,
** luaL_error and lua_gc -- cannot be written in Go at all (neither
** //export nor a call from Go can express '...'), so they are written
** in C in cdlbridge.c and hand the finished text to the Go side
** through the callbacks declared at the bottom.
*/
#ifndef cdlbridge_h
#define cdlbridge_h

/* dlfcn is the one thing here the platform decides: there is no dlopen
   on Windows, and this file is compiled as part of the package whenever
   cgo is on at all -- so what it needs has to be asked for
   conditionally, not assumed.  See cdlbridge_nowin.go for why the file
   is compiled there at all. */
#if !defined(_WIN32)
#include <dlfcn.h>
#include <sys/wait.h>
#endif

#include <errno.h>
#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* ---- types an extension's lua.h must match ---- */

typedef struct lua_State lua_State;
struct lua_Debug;
typedef long long lua_Integer;
typedef double lua_Number;
typedef unsigned long long lua_Unsigned;
typedef ptrdiff_t lua_KContext;

typedef int (*lua_CFunction)(lua_State *L);
typedef int (*lua_KFunction)(lua_State *L, int status, lua_KContext ctx);
typedef const char *(*lua_Reader)(lua_State *L, void *data, size_t *size);
typedef int (*lua_Writer)(lua_State *L, const void *p, size_t sz, void *ud);
typedef void *(*lua_Alloc)(void *ud, void *ptr, size_t osize, size_t nsize);
typedef void (*lua_WarnFunction)(void *ud, const char *msg, int tocont);
typedef void (*lua_Hook)(lua_State *L, struct lua_Debug *ar);

/* The allocator lua_getallocf hands out. An extension that asks for the
   allocator calls it directly -- lpeg compiles a pattern through it --
   so it has to be a real C function, not something in Go. */
void *cdl_alloc(void *ud, void *ptr, size_t osize, size_t nsize);
void *cdl_allocfn(void); /* the address of cdl_alloc, as a void * */

/* The C library's own locale, which os.setlocale sets: there is no way
   to reach it from Go, and a number has to be written the way the
   locale says (1.5 is "1,5" under pt_BR).

   cdl_lc_cat turns the category os.setlocale was given -- by its place
   in Lua's list: "all", "collate", "ctype", "monetary", "numeric",
   "time" -- into the LC_* it means. It is a function because the LC_*
   are not plain numbers on every platform, and cgo cannot read a macro
   it cannot evaluate. */
const char *cdl_setlocale(int cat, const char *name);
const char *cdl_decpoint(void);
int cdl_lc_cat(int which);

/* strcoll and the ctype predicates.  Lua compares strings with strcoll,
   one segment at a time, and string.upper / string.lower / '%a' ask
   toupper and tolower.  A NULL name to cdl_setlocale queries. */
int cdl_strcoll(const char *a, const char *b);
int cdl_tolower(int c);
int cdl_toupper(int c);
int cdl_isalpha(int c);
int cdl_iscntrl(int c);
int cdl_isdigit(int c);
int cdl_isgraph(int c);
int cdl_islower(int c);
int cdl_ispunct(int c);
int cdl_isspace(int c);
int cdl_isupper(int c);
int cdl_isalnum(int c);
int cdl_isxdigit(int c);

/* strftime for os.date.  Go has no LC_TIME-aware formatter; with cgo the
   C library's is the one os.setlocale configures.  epoch is seconds since
   the Unix epoch (time_t); utc nonzero selects gmtime_r, else localtime_r.
   Returns the number of bytes written (strftime), or (size_t)-1 when
   gmtime_r/localtime_r fails. */
size_t cdl_strftime(char *buf, size_t maxsize, const char *fmt,
                    long long epoch, int utc);
long long cdl_mktime(int *sec, int *min, int *hour, int *mday, int *mon,
                     int *year, int *wday, int *yday, int *isdst);

#include <stdlib.h>

/* LUA_IDSIZE is 60 in PUC-Lua; short_src below must be the same size */
#define CDL_IDSIZE 60

/* The initial size of the block behind a luaL_Buffer: LUAL_BUFFERSIZE in
   include/lauxlib.h, and the two have to agree. */
#define CDL_BUFFERSIZE 8192

struct lua_Debug {
  int event;
  char *name;
  char *namewhat;
  char *what;
  char *source;
  int currentline;
  int linedefined;
  int lastlinedefined;
  unsigned char nups;
  unsigned char nparams;
  char isvararg;
  char istailcall;
  char short_src[CDL_IDSIZE];
  void *i_ci; /* private: what the port's own activation record is */
};
typedef struct lua_Debug lua_Debug;

typedef struct luaL_Reg {
  char *name;
  lua_CFunction func;
} luaL_Reg;

/*
** The fields up to 'L' are the ones include/lauxlib.h declares and the
** luaL_addchar macro reads, so the layout has to be identical.  'ref'
** is this port's own slot number in a table kept on the Go side.
*/
typedef struct luaL_Buffer {
  char *b;
  size_t size;
  size_t n;
  lua_State *L;
  int ref;
} luaL_Buffer;

static inline int *cdl_buf_refp(luaL_Buffer *B) { return &B->ref; }
static inline void cdl_buf_init(luaL_Buffer *B, lua_State *L, char *b,
                                size_t size) {
  B->b = b;
  B->size = size;
  B->n = 0;
  B->L = L;
  B->ref = 0;
}

/* Go cannot call a C function pointer, but C can. */
static inline int cdl_call_cfunction(lua_CFunction f, lua_State *L) { return f(L); }
static inline int cdl_call_kfunction(lua_KFunction f, lua_State *L, int status,
                                     lua_KContext ctx) {
  return f(L, status, ctx);
}
static inline int cdl_call_writer(lua_Writer f, lua_State *L, void *p, size_t sz,
                                  void *ud) {
  return f(L, p, sz, ud);
}
static inline void cdl_call_hook(lua_Hook f, lua_State *L, lua_Debug *ar) { f(L, ar); }
static inline void cdl_call_warnf(lua_WarnFunction f, char *msg, int tocont,
                                  void *ud) {
  f(ud, msg, tocont);
}

/* The pointer arithmetic Go may not do itself: reaching the nth entry
   of a NULL-terminated list, and filling short_src, which is a fixed
   array inside lua_Debug rather than a pointer. */
static inline char **cdl_lst_at(char **lst, int i) { return &lst[i]; }
static inline void cdl_copy_str(char *dst, char *src, size_t n, size_t cap) {
  size_t m = (n < cap - 1) ? n : cap - 1;
  if (src != NULL && m > 0) memcpy(dst, src, m);
  dst[m] = 0;
}

static inline const char *cdl_call_reader(lua_Reader f, lua_State *L, void *d,
                                          size_t *sz) {
  return f(L, d, sz);
}

/* luaL_Reg's second field is called 'func', which Go cannot spell, so
   it is read at its offset instead: one pointer past 'name'. */
static inline luaL_Reg *cdl_reg_at(luaL_Reg *l, int i) { return &l[i]; }
static inline lua_CFunction cdl_reg_func(luaL_Reg *r) {
  return *(lua_CFunction *)((char *)r + sizeof(r->name));
}

/* PUC-Lua opens with RTLD_NOW|RTLD_LOCAL, and the flags show up in
   dlerror's message, so they have to match.  On Windows there is no
   dlopen to call: the two functions answer NULL, and nothing here
   asks, because nothing here loads. */
#if !defined(_WIN32)

static inline void *cdl_dlopen(const char *path) { return dlopen(path, RTLD_NOW | RTLD_LOCAL); }

/* Except when the symbol asked for is "*" -- 'load only this library'
   -- where loadlib.c passes RTLD_GLOBAL instead, so that a library
   loaded that way lends its symbols to the ones opened after it.  Lua's
   own suite needs exactly this: attrib.lua opens lib1 with "*" and then
   loads lib11, whose luaopen_lib11 calls lib1's lib1_export. */
static inline void *cdl_dlopen_global(const char *path) {
  return dlopen(path, RTLD_NOW | RTLD_GLOBAL);
}

#else /* _WIN32 */

static inline void *cdl_dlopen(const char *path) { return NULL; }
static inline void *cdl_dlopen_global(const char *path) { return NULL; }

#endif

/* ---- C-side virtual stack mirror & batched write-ops tape ---- */
#define CDL_VSTACK_MAX    128
#define CDL_TAPE_MAX      256
#define CDL_STRCACHE_SIZE 128
#define CDL_GLBCACHE_SIZE 8
#define CDL_UPVAL_MAX     4
#define CDL_MAXSHORTLEN   40

#define CDL_REGISTRYINDEX (-1001000)

/* CDL slot flags */
#define CDL_SLOT_HAS_PTR   1
#define CDL_SLOT_NO_MT     2
#define CDL_SLOT_EMPTY_TBL 4

/* Lua 5.3 basic & variant tags matching lobject.go */
#define CDL_TNONE          (-1)
#define CDL_TNIL           0
#define CDL_TBOOLEAN       1
#define CDL_TLIGHTUSERDATA 2
#define CDL_TNUMBER        3
#define CDL_TSTRING        4
#define CDL_TTABLE         5
#define CDL_TFUNCTION      6
#define CDL_TUSERDATA      7
#define CDL_TTHREAD        8

#define CDL_VNUMFLT        3
#define CDL_VNUMINT        19
#define CDL_VSHRSTR_CTB    0x44
#define CDL_VLNGSTR_CTB    0x54
#define CDL_VTABLE_CTB     0x45
#define CDL_VUSERDATA_CTB  0x47

/* Batched tape opcodes */
#define CDL_OP_SETTOP           1
#define CDL_OP_PUSHNIL          2
#define CDL_OP_PUSHBOOL         3
#define CDL_OP_PUSHINT          4
#define CDL_OP_PUSHNUM          5
#define CDL_OP_PUSHLIGHTUD      6
#define CDL_OP_PUSHCACHEDSTR    7
#define CDL_OP_PUSHLNGSTR       8
#define CDL_OP_PUSHVALUE        9
#define CDL_OP_CREATETABLE      10
#define CDL_OP_RAWSET           11
#define CDL_OP_RAWSETI          12
#define CDL_OP_SETFIELD_CACHED  13
#define CDL_OP_SETFIELD_ARENA   14
#define CDL_OP_SETI             15
#define CDL_OP_SETGLOBAL_CACHED 16
#define CDL_OP_SETGLOBAL_ARENA  17
#define CDL_OP_GETGLOBAL_HIT    18
#define CDL_OP_COPY             19
#define CDL_OP_ROTATE           20
#define CDL_OP_CHECKSTACK       21
#define CDL_OP_PUSHSNAPKEY      22
#define CDL_OP_PUSHSNAPVAL      23
#define CDL_OP_PUSHITERKEY      24
#define CDL_OP_PUSHITERVAL      25
#define CDL_OP_PUSHSUBKEY       26
#define CDL_OP_PUSHSUBVAL       27

#define CDL_SNAP_SLOTS   4
#define CDL_SNAP_ENTRIES 64
#define CDL_ITER_MAX     16
#define CDL_ITER_CHUNK   64
#define CDL_SUB_TABLES   64
#define CDL_SUB_ENTRIES  512

typedef struct cdl_Slot {
  long long     i;
  void         *ptr;
  size_t        slen;
  unsigned char tt;
  unsigned char flags;
} cdl_Slot;

typedef struct cdl_Op {
  unsigned char op;
  int           a;
  long long     i;
  size_t        len;
  void         *p;
} cdl_Op;

typedef struct cdl_StrCache {
  char        *cstr;
  size_t       len;
  unsigned int hash;
  int          valid;
} cdl_StrCache;

typedef struct cdl_GlbCache {
  char     *name;
  size_t    len;
  cdl_Slot  slot;
  int       valid;
} cdl_GlbCache;

typedef struct cdl_TblSnap {
  long long     tbl_id;
  int           count;
  int           dense_prefix;
  unsigned char no_mt;
  cdl_Slot      keys[CDL_SNAP_ENTRIES];
  cdl_Slot      vals[CDL_SNAP_ENTRIES];
} cdl_TblSnap;

typedef struct cdl_IterChunk {
  cdl_Slot keys[CDL_ITER_CHUNK];
  cdl_Slot vals[CDL_ITER_CHUNK];
} cdl_IterChunk;

typedef struct cdl_SubHdr {
  long long tbl_id;
  int       off;
  int       count;
} cdl_SubHdr;

typedef struct cdl_SubPool {
  cdl_SubHdr hdrs[CDL_SUB_TABLES];
  cdl_Slot   keys[CDL_SUB_ENTRIES];
  cdl_Slot   vals[CDL_SUB_ENTRIES];
} cdl_SubPool;

typedef struct cdl_IterFrame {
  long long tbl_id;
  int       tbl_abs;
  int       key_abs;
  int       snap_idx;
  int       sub_off;
  int       count;
  int       next_pos;
  int       eof;
} cdl_IterFrame;

struct lua_State {
  uintptr_t      id; /* MUST remain at offset 0 */
  int            active;
  int            synced;
  int            no_mut;
  int            top;
  int            nupvals;
  int            globals_nomt;
  int            op_len;
  int            str_used;
  int            str_cap;
  char          *str_arena;
  int            snap_count;
  int            iter_depth;
  int            sub_cnt;
  int            sub_used;
  cdl_IterChunk *iter_chunks;
  cdl_SubPool   *sub_pool;
  cdl_Slot       slots[CDL_VSTACK_MAX];
  cdl_Slot       upvals[CDL_UPVAL_MAX];
  cdl_Op         tape[CDL_TAPE_MAX];
  cdl_StrCache   str_cache[CDL_STRCACHE_SIZE];
  cdl_GlbCache   glb_cache[CDL_GLBCACHE_SIZE];
  cdl_TblSnap    snaps[CDL_SNAP_SLOTS];
  cdl_IterFrame  iter_stack[CDL_ITER_MAX];
};

static inline unsigned int cdl_str_hash(const char *s, size_t len) {
  unsigned int h = (unsigned int)len ^ 0x811c9dc5u;
  size_t i;
  for (i = 0; i < len; i++) {
    h ^= (unsigned char)s[i];
    h *= 0x01000193u;
  }
  return h;
}

/* ---- the callbacks cdlbridge.c uses to reach the Go side ----
   These are //export-ed from Go, so cgo declares them too; the
   declarations must match cgo's exactly, which is why no const. */
extern char *cdl_pushlstring_cb(lua_State *L, char *s, size_t n);
extern void cdl_error_prepare_cb(lua_State *L, char *s);
extern void cdl_error_prepare_len_cb(lua_State *L, char *s, size_t n);
extern void cdl_error_badopt_cb(lua_State *L, int opt);
extern int cdl_error_throw_cb(lua_State *L);
extern int cdl_gc_cb(lua_State *L, int what, int a1, int a2, int a3);
extern int cdl_runerror_cb(lua_State *L, char *s);
extern int cdl_badopt_cb(lua_State *L, int opt);

/* Slow-path / sync callbacks into Go (//export-ed in cdlopen.go) */
extern void cdl_sync_cb(lua_State *L);
extern void cdl_flush_sync_cb(lua_State *L);
extern int  cdl_gettop_slow(lua_State *L);
extern void cdl_settop_slow(lua_State *L, int idx);
extern int  cdl_absindex_slow(lua_State *L, int idx);
extern int  cdl_checkstack_slow(lua_State *L, int n);
extern void cdl_rotate_slow(lua_State *L, int idx, int n);
extern void cdl_copy_slow(lua_State *L, int from, int to);
extern void cdl_pushnil_slow(lua_State *L);
extern void cdl_pushnumber_slow(lua_State *L, lua_Number n);
extern void cdl_pushinteger_slow(lua_State *L, lua_Integer n);
extern char *cdl_pushlstring_slow(lua_State *L, char *s, size_t l);
extern char *cdl_pushstring_slow(lua_State *L, char *s);
extern void cdl_pushboolean_slow(lua_State *L, int b);
extern void cdl_pushlightuserdata_slow(lua_State *L, void *ud);
extern void cdl_pushvalue_slow(lua_State *L, int idx);
extern int  cdl_type_slow(lua_State *L, int idx);
extern int  cdl_isnumber_slow(lua_State *L, int idx);
extern int  cdl_iscfunction_slow(lua_State *L, int idx);
extern lua_Number  cdl_tonumberx_slow(lua_State *L, int idx, int *isnum);
extern lua_Integer cdl_tointegerx_slow(lua_State *L, int idx, int *isnum);
extern int         cdl_toboolean_slow(lua_State *L, int idx);
extern char       *cdl_tolstring_slow(lua_State *L, int idx, size_t *len);
extern size_t      cdl_rawlen_slow(lua_State *L, int idx);
extern void       *cdl_touserdata_slow(lua_State *L, int idx);
extern int  cdl_getglobal_slow(lua_State *L, char *name);
extern int  cdl_getfield_slow(lua_State *L, int idx, char *k);
extern int  cdl_rawgeti_slow(lua_State *L, int idx, lua_Integer n);
extern int  cdl_next_slow(lua_State *L, int idx);
extern int  cdl_getmetatable_slow(lua_State *L, int idx);
extern void cdl_createtable_slow(lua_State *L, int narr, int nrec);
extern void cdl_setglobal_slow(lua_State *L, char *name);
extern void cdl_setfield_slow(lua_State *L, int idx, char *k);
extern void cdl_seti_slow(lua_State *L, int idx, lua_Integer n);
extern void cdl_rawset_slow(lua_State *L, int idx);
extern void cdl_rawseti_slow(lua_State *L, int idx, lua_Integer n);
extern void cdl_call_slow(lua_State *L, int nargs, int nresults);
extern int  cdl_pcall_slow(lua_State *L, int nargs, int nresults, int msgh);
extern lua_Integer cdl_checkinteger_slow(lua_State *L, int arg);
extern lua_Integer cdl_optinteger_slow(lua_State *L, int arg, lua_Integer def);
extern lua_Number  cdl_checknumber_slow(lua_State *L, int arg);
extern lua_Number  cdl_optnumber_slow(lua_State *L, int arg, lua_Number def);
extern char       *cdl_checklstring_slow(lua_State *L, int arg, size_t *l);
extern char       *cdl_optlstring_slow(lua_State *L, int arg, char *def, size_t *l);

/* ---- functions defined in cdlbridge.c ---- */
const char *lua_pushvfstring(lua_State *L, const char *fmt, va_list ap);
const char *lua_pushfstring(lua_State *L, const char *fmt, ...);
int luaL_error(lua_State *L, const char *fmt, ...);
int lua_gc(lua_State *L, int what, int data);

static inline int cdl_get_errno(void) { return errno; }
static inline const char *cdl_strerror(int en) { return strerror(en); }
/* Returns: 0 = exited with 0 (*code=0); 1 = exited non-zero (*code=exitstatus);
   2 = signaled (*code=termsig). */
static inline int cdl_decode_waitstatus(int stat, int *code) {
#if !defined(_WIN32) && defined(WIFEXITED)
  if (WIFEXITED(stat)) {
    *code = WEXITSTATUS(stat);
    return (*code == 0) ? 0 : 1;
  }
  if (WIFSIGNALED(stat)) {
    *code = WTERMSIG(stat);
    return 2;
  }
#endif
  *code = stat;
  return (stat == 0) ? 0 : 1;
}

/* test hooks: how many formatted buffers lua_pushfstring / luaL_error
   have not freed, and one call of each. */
int cdl_out_live_count(void);
const char *cdl_test_one_fstring(lua_State *L, int i);
int cdl_err_live_count(void);
int cdl_test_error_round(lua_State *L, int n);
/* Fills a stat-like table. A truthy arg also pushes "PosixStat", which
   shares a short-string cache slot with st_mode / st_ctime. */
int cdl_test_fill_stat(lua_State *L);
void cdl_test_install_warnf(lua_State *L, void *ud);
void *cdl_test_warn_ud_seen(void);

/* the buffer keeps the state it was made with, which luaL_addgsub needs */
static inline lua_State *cdl_buf_L(luaL_Buffer *B) { return B->L; }

#endif

/* ---- a file handle as C sees it ----
   PUC-Lua's file handle is a luaL_Stream: a FILE* and a close function,
   in that order, and an extension -- LuaFileSystem's setmode is one --
   casts the userdata it is handed to one and reads straight out of it.
   The port's handles are Go's, so the block behind one is filled in as
   if it were C's: a real FILE* on the same descriptor (which is what
   makes fileno and friends work) and a close function that is nothing
   but an address, since C never calls it here.  Both are cleared when
   the file is closed, which is how an extension sees a closed handle
   the way it sees one in PUC-Lua. */
FILE *cdl_fdopen (int fd);
void cdl_stream_set (void *block, FILE *f);
void cdl_stream_clear (void *block);
void cdl_stream_close (FILE *f);
