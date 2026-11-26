//go:build cgo && unix

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCAPIBridgeAlignFixes(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler in PATH")
	}
	dir := t.TempDir()
	cSrc := filepath.Join(dir, "extalign.c")
	soPath := filepath.Join(dir, "extalign.so")
	inc, err := filepath.Abs("../../include")
	if err != nil {
		t.Fatal(err)
	}

	const code = `#include <errno.h>
#include <string.h>
#include "lua.h"
#include "lauxlib.h"
#include "lualib.h"

static int dummy_fn(lua_State *L) {
  lua_pushinteger(L, 123);
  return 1;
}

static int hook_probe_line = -1;
static const char *hook_probe_local = NULL;

static void my_hook(lua_State *L, lua_Debug *ar) {
  if (lua_getinfo(L, "Sln", ar)) {
    hook_probe_line = ar->currentline;
    const char *nm = lua_getlocal(L, ar, 1);
    if (nm != NULL) {
      hook_probe_local = nm;
      lua_pop(L, 1);
    }
  }
}

static int test_utf8_esc_and_nul(lua_State *L) {
  /* Negative / huge unsigned long must not underflow C stack buffer */
  lua_pushfstring(L, "%U", -1L);
  lua_pop(L, 1);
  /* Embedded NUL from %c(0) and non-printable %c escaping */
  size_t len = 0;
  lua_pushfstring(L, "A%cB", 0);
  const char *s = lua_tolstring(L, -1, &len);
  if (s == NULL) return luaL_error(L, "null pushfstring");
  lua_pushinteger(L, (lua_Integer)len);
  return 2;
}

static int test_gsub_literal(lua_State *L) {
  luaL_gsub(L, "a.b(c)%d", ".", "/");
  return 1;
}

static int test_exec_and_fileresult(lua_State *L) {
  int n1 = luaL_execresult(L, 0);
  if (n1 != 3 || !lua_toboolean(L, -3)) {
    return luaL_error(L, "bad execresult(0): n=%d", n1);
  }
  lua_pop(L, 3);
  errno = ENOENT;
  int n2 = luaL_fileresult(L, 0, NULL);
  if (n2 != 3 || !lua_isnil(L, -3) || lua_tointeger(L, -1) != ENOENT) {
    return luaL_error(L, "bad fileresult");
  }
  return 3;
}

static int test_load_errors_and_cfunc(lua_State *L) {
  int st = luaL_loadstring(L, "local =");
  if (st != LUA_ERRSYNTAX || lua_type(L, -1) != LUA_TSTRING) {
    return luaL_error(L, "loadstring did not push syntax error");
  }
  lua_pop(L, 1);

  st = luaL_loadfile(L, "/nonexistent/golua_no_such_file.lua");
  if (st != LUA_ERRFILE || lua_type(L, -1) != LUA_TSTRING) {
    return luaL_error(L, "loadfile status=%d type=%d", st, lua_type(L, -1));
  }
  lua_pop(L, 1);

  /* Same C function pushed twice is rawequal and survives lua_tocfunction */
  lua_pushcfunction(L, dummy_fn);
  lua_pushcfunction(L, dummy_fn);
  int eq = lua_rawequal(L, -1, -2);
  int same_ptr = (lua_tocfunction(L, -1) == dummy_fn);
  lua_pop(L, 2);

  /* lua_upvaluejoin on non-Lua closures must not crash */
  lua_pushcfunction(L, dummy_fn);
  lua_newtable(L);
  lua_upvaluejoin(L, -2, 1, -1, 1);
  lua_pop(L, 2);

  /* luaopen_bit32 symbol must resolve and open bit32 */
  luaopen_bit32(L);
  lua_pop(L, 1);

  /* lua_gc 3-argument signature */
  int running = lua_gc(L, LUA_GCISRUNNING, 0);

  lua_pushboolean(L, eq && same_ptr && running == 1);
  return 1;
}

static int test_debug_capi(lua_State *L) {
  /* lua_getinfo(">S") without prior lua_getstack, and lua_getlocal(L, NULL, 1) */
  lua_pushvalue(L, 1);
  const char *p1 = lua_getlocal(L, NULL, 1);
  const char *p2 = lua_getlocal(L, NULL, 2);
  lua_pop(L, 1);

  lua_Debug ar;
  lua_pushvalue(L, 1);
  int ok = lua_getinfo(L, ">S", &ar);

  /* Hook registration, lua_gethook, and lua_getinfo/getlocal inside hook */
  hook_probe_line = -1;
  hook_probe_local = NULL;
  lua_sethook(L, my_hook, LUA_MASKLINE, 0);
  int got_hook = (lua_gethook(L) == my_hook);
  lua_pushvalue(L, 1);
  lua_pushinteger(L, 55);
  lua_call(L, 1, 0);
  lua_sethook(L, NULL, 0, 0);
  int cleared_hook = (lua_gethook(L) == NULL);

  /* Out-of-range lua_getlocal must return NULL (not "") */
  int loop_terminated = 0;
  if (lua_getstack(L, 0, &ar)) {
    int count = 0;
    while (lua_getlocal(L, &ar, count + 1) != NULL) {
      lua_pop(L, 1);
      count++;
      if (count > 50) break;
    }
    loop_terminated = (count <= 50);
  }

  lua_pushboolean(L, p1 != NULL && strcmp(p1, "arg_a") == 0 && p2 == NULL &&
                     ok == 1 && got_hook && cleared_hook &&
                     hook_probe_line > 0 && hook_probe_local != NULL &&
                     strcmp(hook_probe_local, "arg_a") == 0 && loop_terminated);
  return 1;
}

static const luaL_Reg regs[] = {
  {"utf8_esc", test_utf8_esc_and_nul},
  {"gsub_lit", test_gsub_literal},
  {"exec_file", test_exec_and_fileresult},
  {"load_cfunc", test_load_errors_and_cfunc},
  {"debug_capi", test_debug_capi},
  {NULL, NULL}
};

int luaopen_extalign(lua_State *L) {
  luaL_newlib(L, regs);
  return 1;
}
`
	if err := os.WriteFile(cSrc, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"-O2", "-std=c99", "-shared", "-fPIC", "-I" + inc, "-o", soPath, cSrc}
	if hasUndefinedDynamicLookup() {
		args = append(args, "-undefined", "dynamic_lookup")
	}
	if out, err := exec.Command(cc, args...).CombinedOutput(); err != nil {
		t.Fatalf("compile extalign.c failed (%v): %s", err, out)
	}

	L := NewState()
	defer L.Close()
	L.OpenLibs()
	if err := L.DoString("package.cpath = " + quoteLuaString(filepath.Join(dir, "?.so"))); err != nil {
		t.Fatal(err)
	}
	if err := L.DoString(`
		local ext = require("extalign")
		local s, slen = ext.utf8_esc()
		assert(s == "A<\\0>B" and slen == 6, tostring(s) .. " len=" .. tostring(slen))
		assert(ext.gsub_lit() == "a/b(c)%d")
		local r1, r2, r3 = ext.exec_file()
		assert(r1 == nil and type(r2) == "string" and not r2:find("^: ") and r3 > 0)
		assert(ext.load_cfunc() == true)
		local function target(arg_a)
			local y = arg_a + 1
			return y
		end
		assert(ext.debug_capi(target) == true)

		-- 0-upvalue C function must not be collected from weak-value table
		local wt = setmetatable({ fn = ext.gsub_lit }, { __mode = "v" })
		ext = nil
		package.loaded["extalign"] = nil
		_G.wt_hold = wt
	`); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.GC()
	if err := L.DoString(`
		collectgarbage()
		assert(_G.wt_hold.fn ~= nil and _G.wt_hold.fn() == "a/b(c)%d")
	`); err != nil {
		t.Fatal(err)
	}
}

func TestCBridgeVirtualStackAndTapeEdgeCases(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler in PATH")
	}
	dir := t.TempDir()
	csrc := `#include <string.h>
#include "lua.h"
#include "lauxlib.h"

/* 1. Snapshot invalidation on in-call mutation + nested lua_next + early abort */
static int l_snap_and_iter(lua_State *L) {
  lua_Integer a, b, sum = 0;
  /* First read populates snapshot (or uses entry snapshot) */
  lua_getfield(L, 1, "a");
  a = lua_tointeger(L, -1);
  lua_pop(L, 1);

  /* Mutate 'a' and add 'c', then immediately read back in the SAME C call */
  lua_pushinteger(L, a + 100);
  lua_setfield(L, 1, "a");
  lua_pushinteger(L, 77);
  lua_setfield(L, 1, "c");

  lua_getfield(L, 1, "a");
  a = lua_tointeger(L, -1);
  lua_getfield(L, 1, "c");
  b = lua_tointeger(L, -1);
  lua_pop(L, 2);

  /* Early-abort lua_next via lua_pop(L, 2), then full nested iteration */
  lua_pushnil(L);
  if (lua_next(L, 1) != 0) {
    lua_pop(L, 2);
  }

  lua_pushnil(L);
  while (lua_next(L, 1) != 0) {
    if (lua_istable(L, -1)) {
      lua_pushnil(L);
      while (lua_next(L, -2) != 0) {
        if (lua_isinteger(L, -1)) sum += lua_tointeger(L, -1);
        lua_pop(L, 1);
      }
    } else if (lua_isinteger(L, -1)) {
      sum += lua_tointeger(L, -1);
    }
    lua_pop(L, 1);
  }

  lua_pushinteger(L, a);
  lua_pushinteger(L, b);
  lua_pushinteger(L, sum);
  return 3;
}

/* 2. Tape overflow (> 300 ops without slow call) + rawset fusion + long strings */
static int l_tape_overflow(lua_State *L) {
  int i;
  char longbuf[64];
  lua_createtable(L, 8, 8);
  for (i = 1; i <= 200; i++) {
    lua_pushinteger(L, i * 3);
    lua_rawseti(L, -2, i);
  }
  lua_pushstring(L, "k_short");
  lua_pushinteger(L, 999);
  lua_rawset(L, -3);
  /* Overwrite same key via setfield */
  lua_pushinteger(L, 1001);
  lua_setfield(L, -2, "k_short");

  memset(longbuf, 'x', 52);
  longbuf[52] = '\0';
  lua_pushlstring(L, longbuf, 52);
  lua_setfield(L, -2, "k_long");
  return 1;
}

/* 3. Nested C -> pcall -> Lua (mutates _G + calls inner C) -> outer C reads updated _G */
static int l_inner(lua_State *L) {
  lua_Integer v = luaL_checkinteger(L, 1);
  lua_pushinteger(L, v * 2);
  return 1;
}

static int l_outer_pcall(lua_State *L) {
  lua_Integer before, after, ret;
  lua_getglobal(L, "g_dyn");
  before = lua_tointeger(L, -1);
  lua_pop(L, 1);

  lua_getglobal(L, "step_fn");
  lua_pushinteger(L, before);
  if (lua_pcall(L, 1, 1, 0) != LUA_OK) {
    return lua_error(L);
  }
  ret = lua_tointeger(L, -1);
  lua_pop(L, 1);

  /* Must observe updated _G.g_dyn after pcall! */
  lua_getglobal(L, "g_dyn");
  after = lua_tointeger(L, -1);
  lua_pop(L, 1);

  lua_pushinteger(L, before);
  lua_pushinteger(L, ret);
  lua_pushinteger(L, after);
  return 3;
}

/* 4. Metatable __index / __newindex must NEVER be bypassed */
static int l_mt_respect(lua_State *L) {
  lua_Integer v;
  lua_getfield(L, 1, "virt");
  v = lua_tointeger(L, -1);
  lua_pop(L, 1);
  lua_pushinteger(L, v + 5);
  lua_setfield(L, 1, "out");
  lua_pushinteger(L, v);
  return 1;
}

static const luaL_Reg funcs[] = {
  {"snap_and_iter", l_snap_and_iter},
  {"tape_overflow", l_tape_overflow},
  {"inner", l_inner},
  {"outer_pcall", l_outer_pcall},
  {"mt_respect", l_mt_respect},
  {NULL, NULL}
};

int luaopen_cbridge_edge(lua_State *L) {
  luaL_newlib(L, funcs);
  return 1;
}
`
	cfile := filepath.Join(dir, "cbridge_edge.c")
	sofile := filepath.Join(dir, "cbridge_edge.so")
	if err := os.WriteFile(cfile, []byte(csrc), 0o644); err != nil {
		t.Fatal(err)
	}
	inc, err := filepath.Abs("../../include")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-O2", "-shared", "-fPIC", "-I" + inc, "-o", sofile, cfile}
	if hasUndefinedDynamicLookup() {
		args = append(args, "-undefined", "dynamic_lookup")
	}
	if out, err := exec.Command(cc, args...).CombinedOutput(); err != nil {
		t.Fatalf("compile cbridge_edge.c failed (%v): %s", err, out)
	}

	L := NewState()
	defer L.Close()
	L.OpenLibs()
	if err := L.DoString("package.cpath = " + quoteLuaString(filepath.Join(dir, "?.so"))); err != nil {
		t.Fatal(err)
	}
	if err := L.DoString(`
		local m = require("cbridge_edge")

		-- 1. Snapshot mutation invalidation + nested lua_next
		local t = { a = 10, sub = { 1, 2, 3, x = 4 } }
		local a, c, sum = m.snap_and_iter(t)
		assert(a == 110 and c == 77, string.format("a=%s c=%s", tostring(a), tostring(c)))
		assert(sum == 110 + 77 + 1 + 2 + 3 + 4, "bad sum: " .. tostring(sum))

		-- 2. Tape overflow + rawset fusion + overwrite + long string GC
		for round = 1, 5 do
			local big = m.tape_overflow()
			assert(#big == 200 and big[1] == 3 and big[200] == 600)
			assert(big.k_short == 1001)
			assert(#big.k_long == 52 and big.k_long == string.rep("x", 52))
		end
		collectgarbage("collect")

		-- 3. Nested C -> pcall -> Lua -> inner C + _G cache refresh
		_G.g_dyn = 21
		function _G.step_fn(x)
			_G.g_dyn = x + 9
			return m.inner(_G.g_dyn)
		end
		for round = 1, 3 do
			local b0, r0, a0 = m.outer_pcall()
			assert(a0 == b0 + 9 and r0 == a0 * 2)
		end

		-- 4. Metatable __index / __newindex respected
		local sink = {}
		local proxy = setmetatable({}, {
			__index = function(_, k)
				if k == "virt" then return 42 end
			end,
			__newindex = function(_, k, v)
				sink[k] = v * 10
			end,
		})
		assert(m.mt_respect(proxy) == 42)
		assert(sink.out == 470)
	`); err != nil {
		t.Fatal(err)
	}
}
