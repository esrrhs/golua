package core

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"unsafe"
)

func TestTableSizeRemains80Bytes(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		if got := unsafe.Sizeof(Table{}); got != 80 {
			t.Fatalf("sizeof(Table) = %d, want 80", got)
		}
	}
}

func TestWeakMetatableCallIndexNewindex(t *testing.T) {
	L2 := NewState()
	defer L2.Close()
	L2.OpenLibs()
	if err := L2.DoString(`
		local fn = function(self, x) return x + 40 end
		local mtCall = setmetatable({ __call = fn }, { __mode = "v" })
		local objCall = setmetatable({}, mtCall)
		assert(objCall(2) == 42)

		local sink = {}
		local proto = { x = 99 }
		local mtIdx = setmetatable({ __index = proto, __newindex = sink }, { __mode = "v" })
		local objIdx = setmetatable({}, mtIdx)
		assert(objIdx.x == 99)
		objIdx.y = 77
		assert(sink.y == 77)
		assert(fn ~= nil and proto ~= nil and sink ~= nil)

		-- math.random must not be stuck at 0.0 on fresh state or 2^32 seed
		local sawNonZero = false
		for i = 1, 10 do
			if math.random() ~= 0.0 then sawNonZero = true end
		end
		assert(sawNonZero, "math.random stuck at 0.0")
		math.randomseed(4294967296)
		local sawNonZeroSeed = false
		for i = 1, 10 do
			if math.random() ~= 0.0 then sawNonZeroSeed = true end
		end
		assert(sawNonZeroSeed, "math.randomseed(2^32) wedged RNG at 0.0")
	`); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentNewStateAndWeakSweepNoRace(t *testing.T) {
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				L := NewState()
				L.OpenLibs()
				if err := L.DoString(`
					local wt = setmetatable({}, { __mode = "kv" })
					for j = 1, 40 do wt[{j}] = {j} end
					collectgarbage()
				`); err != nil {
					t.Errorf("DoString: %v", err)
				}
				L.Close()
			}
		}()
	}
	wg.Wait()
}

func TestDynamicWeakModeMutationAndProtoCacheWeak(t *testing.T) {
	L := NewState()
	defer L.Close()
	L.OpenLibs()
	if err := L.DoString(`
		mt = { __mode = "v" }
		t = setmetatable({}, mt)
		t[1] = {}
		mt.__mode = ""
		local function put() t[2] = { alive = true } end
		put()
		for i = 1, 4 do
			for j = 1, 5000 do local _ = {j} end
		end
	`); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.GC()
	if err := L.DoString(`
		collectgarbage()
		assert(t[2] ~= nil and t[2].alive == true, "mt.__mode = '' failed to strengthen table")
	`); err != nil {
		t.Fatal(err)
	}

	// Proto.cache must not strongly pin the last closure and its upvalues.
	if err := L.DoString(`
		wt = setmetatable({}, { __mode = "kv" })
		finalized = false
		function make_closure(x) return function() return x end end
		local function create_dead()
			local obj = setmetatable({}, { __gc = function() finalized = true end })
			wt[1] = make_closure(obj)
			wt[2] = obj
		end
		create_dead()
	`); err != nil {
		t.Fatal(err)
	}
	if err := L.DoString(`
		for i = 1, 2000000 do
			local _ = {}
			if finalized and wt[1] == nil and wt[2] == nil then break end
		end
		collectgarbage()
		assert(wt[1] == nil and wt[2] == nil and finalized == true,
			string.format("Proto.cache pinned closure: wt1=%s wt2=%s fin=%s",
				tostring(wt[1]), tostring(wt[2]), tostring(finalized)))
	`); err != nil {
		t.Fatal(err)
	}
}

func TestFloatHashDistribution(t *testing.T) {
	seen := map[int]bool{}
	for i := 1; i <= 200; i++ {
		seen[l_hashfloat(float64(i)+0.1)] = true
	}
	if len(seen) < 150 {
		t.Fatalf("poor float hash distribution: %d distinct hashes for 200 keys", len(seen))
	}
}

func TestGCClearPreservesLiveExpressionTemporaries(t *testing.T) {
	L := NewState()
	defer L.Close()
	L.OpenLibs()
	if err := L.DoString(`
		setmetatable({}, { __gc = function() end })
		local a, b
		a, b = { "ALIVE_1" }, {}
		assert(a ~= nil and a[1] == "ALIVE_1" and type(b) == "table")

		local t = setmetatable({}, { __newindex = function() collectgarbage() end })
		local c
		c, t.x = { "ALIVE_2" }, 123
		assert(c ~= nil and c[1] == "ALIVE_2")

		local eqObj = setmetatable({}, { __eq = function() collectgarbage(); return true end })
		local function take(x, y) return x[1], y end
		local s, eq = take({ "ALIVE_3" }, eqObj == setmetatable({}, getmetatable(eqObj)))
		assert(s == "ALIVE_3" and eq == true)
	`); err != nil {
		t.Fatal(err)
	}
}

func TestVMAndCoroutineStateMachineFixes(t *testing.T) {
	L := NewState()
	defer L.Close()
	L.OpenLibs()
	if err := L.DoString(`
		-- 1. OP_TFORCALL passes exactly 2 arguments (state, ctrl)
		local function iter(...)
			assert(select("#", ...) == 2, "expected 2 args, got " .. select("#", ...))
			return nil
		end
		for x in iter, "state", "ctrl" do
			local a, b, c, d = 1, 2, 3, 4
		end

		-- 2. OP_CONCAT + migrateNested does not duplicate folded suffix
		local obj = setmetatable({ v = "X" }, {
			__concat = function(x, y) return x.v .. y end
		})
		local coConcat = coroutine.create(function()
			local a, b = "a", "b"
			return obj .. a .. b
		end)
		local ok, res = coroutine.resume(coConcat)
		assert(ok and res == "Xab", "got " .. tostring(res))

		-- 3. Sync yield unroll restores L.top = ci.top so error does not clobber local/upvalue
		local get_vars
		local coUpv = coroutine.create(function()
			coroutine.yield("first")
			local a, b = "A_VAL", "B_VAL"
			get_vars = function() return a, b end
			return 1 // 0
		end)
		assert(coroutine.resume(coUpv))
		local ok2 = coroutine.resume(coUpv)
		assert(not ok2)
		local va, vb = get_vars()
		assert(va == "A_VAL" and vb == "B_VAL", "corrupted upvalue: " .. tostring(va))

		-- 4. debug.sethook on a fastYield-suspended coroutine
		local coHook = coroutine.create(function()
			coroutine.yield(1)
			local x = 2
			return x + 3
		end)
		assert(coroutine.resume(coHook))
		local hookLines = 0
		debug.sethook(coHook, function(ev, line)
			tostring(ev)
			hookLines = hookLines + 1
		end, "l")
		local ok3, sum = coroutine.resume(coHook)
		assert(ok3 and sum == 5 and hookLines > 0, tostring(sum))

		-- 5. coroutine.resume / wrap on error(nil) returns nil
		local coNil = coroutine.create(function() local z = 123; error(nil) end)
		local ok4, errNil = coroutine.resume(coNil)
		assert(ok4 == false and errNil == nil, "got " .. tostring(errNil))

		-- 6. Resume hitting LUAI_MAXCCALLS keeps coroutine suspended and retryable
		local hitOverflow = false
		for n = 195, 202 do
			local co = coroutine.create(function(x) return x + 1 end)
			local function chain(k)
				if k == 0 then return "HIT", coroutine.resume(co, 41) end
				local c = coroutine.create(function() return chain(k - 1) end)
				local okc, tag, r1, r2 = coroutine.resume(c)
				if okc then return tag, r1, r2 end
			end
			local tag, r1, r2 = chain(n)
			if tag == "HIT" and r1 == false then
				hitOverflow = true
				assert(r2 == "C stack overflow", tostring(r2))
				assert(coroutine.status(co) == "suspended", coroutine.status(co))
				local okRetry, valRetry = coroutine.resume(co, 41)
				assert(okRetry and valRetry == 42)
				break
			end
		end
		assert(hitOverflow, "did not trigger C stack overflow on resume")

		-- 7. pcallK preserves post-resume nCcalls across yields
		local coPCall = coroutine.create(function()
			pcall(function() coroutine.yield() end)
			local function rec(n) if n > 0 then assert(pcall(rec, n - 1)) end end
			rec(15)
			return "ok"
		end)
		local function deep(n)
			if n > 0 then return select(2, pcall(deep, n - 1)) end
			return coroutine.resume(coPCall)
		end
		deep(195)
		local ok5, res5 = coroutine.resume(coPCall)
		assert(ok5 and res5 == "ok", tostring(res5))
	`); err != nil {
		t.Fatal(err)
	}
}

func TestNewThreadStatusAndCalls(t *testing.T) {
	L := NewState()
	defer L.Close()
	L.OpenLibs()
	co := L.NewThread()
	if co.Status() != LUA_OK {
		t.Fatalf("fresh NewThread Status = %d, want LUA_OK", co.Status())
	}
	L.SetGlobal("empty_co")
	if err := L.DoString(`
		assert(coroutine.status(empty_co) == "dead")
		local ok, msg = coroutine.resume(empty_co)
		assert(not ok and msg == "cannot resume dead coroutine")
	`); err != nil {
		t.Fatal(err)
	}
	co2 := L.NewThread()
	if err := co2.DoString(`_G.from_child_thread = 777`); err != nil {
		t.Fatalf("DoString on fresh NewThread failed: %v", err)
	}
	L.GetGlobal("from_child_thread")
	if v, ok := L.ToInteger(-1); !ok || v != 777 {
		t.Fatalf("from_child_thread = %d (%v), want 777", v, ok)
	}
}

func TestLoadReaderEdgeCasesAndMalformedBytecode(t *testing.T) {
	L := NewState()
	defer L.Close()
	L.OpenLibs()
	if err := L.DoString(`
		-- 1. Reader error preserves table error object and does not leak nny
		local co = coroutine.create(function()
			local tbl = { code = 42 }
			local f, err = load(function() error(tbl, 0) end)
			assert(f == nil and type(err) == "table" and err == tbl)
			return coroutine.yield("still_yieldable")
		end)
		local ok, yv = coroutine.resume(co)
		assert(ok and yv == "still_yieldable")

		-- 2. Binary chunk error on 2nd piece is caught by load()
		local n = 0
		local ok2, f2, err2 = pcall(load, function()
			n = n + 1
			if n == 1 then return "\27" end
			error("boom_chunk2", 0)
		end)
		assert(ok2 and f2 == nil and err2 == "boom_chunk2")

		-- 3. Binary chunk with mode "t" rejects immediately on 1st piece
		local calls = 0
		local f3, err3 = load(function()
			calls = calls + 1
			if calls == 1 then return "\27" end
			error("should_not_be_called")
		end, "chunk", "t")
		assert(f3 == nil and calls == 1 and string.find(err3, "mode is 't'"))

		-- 4. Mode NUL truncation
		local f4, err4 = load("return 1", "c", "\0t")
		assert(f4 == nil and string.find(err4, "mode is ''"))

		-- 5. Zero-sized string constant in binary chunk returns clean error, not Go panic
		local d = string.dump(function() return "hi" end)
		local idx = d:find("\4\3hi", 1, true)
		local bad = d:sub(1, idx) .. "\0" .. d:sub(idx + 4)
		local ok5, f5, err5 = pcall(load, bad)
		assert(ok5 and f5 == nil and string.find(err5, "corrupted precompiled chunk"), tostring(err5))
	`); err != nil {
		t.Fatal(err)
	}

	// 6. Crafted huge sizek must not OOM-allocate
	if err := L.LoadString(`return 1`, "=hdr"); err != nil {
		t.Fatal(err)
	}
	var dumped bytes.Buffer
	luaDump(L, func(_ *State, b []byte) int {
		dumped.Write(b)
		return 0
	}, true)
	L.Pop(1)
	raw := append([]byte(nil), dumped.Bytes()...)
	// Overwrite sizecode = 0, sizek = 0x7fffffff right before end of header
	if len(raw) > 48 {
		var leMax [4]byte
		binary.LittleEndian.PutUint32(leMax[:], 0x7fffffff)
		// Corrupt instruction count to 0x7fffffff: must reject cleanly without OOM
		for off := 30; off+4 <= len(raw); off++ {
			mut := append([]byte(nil), raw[:off]...)
			mut = append(mut, leMax[:]...)
			err := L.LoadBytes(mut, "=crafted")
			if err == nil {
				L.Pop(1)
			}
		}
	}
}

func TestDebugStdlibAndShebangBinaryFixes(t *testing.T) {
	L := NewState()
	defer L.Close()
	L.OpenLibs()
	if err := L.DoString(`
		-- 1. debug.getlocal / setlocal with math.mininteger must not panic
		local function f(...)
			assert(debug.getlocal(1, math.mininteger) == nil)
			assert(debug.setlocal(1, math.mininteger, 1) == nil)
		end
		f(10, 20)

		-- 2. debug.getinfo(co, 0, ">S") on yielded coroutine with empty top must not panic
		local co = coroutine.create(function() coroutine.yield() end)
		coroutine.resume(co)
		local ok, err = pcall(debug.getinfo, co, 0, ">S")
		assert(not ok and string.find(err, "invalid option"))

		-- 3. debug.getinfo "n" preserves empty-string function name ""
		_G[""] = function() return debug.getinfo(1, "n") end
		local info = _G[""]()
		assert(info.namewhat == "field" and info.name == "")
		_G[""] = nil

		-- 4. io.read("n") enforces 200-char L_MAXLENNUM limit
		local tmp = io.tmpfile()
		tmp:write("0" .. string.rep("0", 205) .. "7abc")
		tmp:seek("set", 0)
		assert(tmp:read("n") == nil)
		assert(#tmp:read("a") == 10)
		tmp:close()

		-- 5. string.format trailing '%', %Ns UBox stack discipline, packsize overflow order
		local okFmt, errFmt = pcall(string.format, "%", 1)
		assert(not okFmt and errFmt == "invalid option '%<\\0>' to 'format'", tostring(errFmt))

		local obj = setmetatable({}, { __tostring = function() return "hello" end })
		local bigFmt = string.format("%s%10s%s", string.rep("x", 8190), obj, "!")
		assert(#bigFmt == 8201 and bigFmt:sub(-11) == "     hello!")

		local okPs, errPs = pcall(string.packsize, "c2147483639c8s")
		assert(not okPs and string.find(errPs, "format result too large"), tostring(errPs))

		-- 6. CheckOption NUL truncation
		assert(type(collectgarbage("count\0ignored")) == "number")
		local okOpt, errOpt = pcall(collectgarbage, "bad\0ignored")
		assert(not okOpt and string.find(errOpt, "invalid option 'bad'"), tostring(errOpt))
	`); err != nil {
		t.Fatal(err)
	}

	// 7. Precompiled binary chunk preceded by #!/usr/bin/env lua shebang
	if err := L.LoadString(`return "shebang_bin_ok"`, "=sb"); err != nil {
		t.Fatal(err)
	}
	var bin bytes.Buffer
	bin.WriteString("#!/usr/bin/env lua\n")
	luaDump(L, func(_ *State, b []byte) int {
		bin.Write(b)
		return 0
	}, false)
	L.Pop(1)

	p := filepath.Join(t.TempDir(), "shebang_bin.luac")
	if err := os.WriteFile(p, bin.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := L.LoadFile(p); err != nil {
		t.Fatalf("LoadFile on shebang+binary chunk failed: %v", err)
	}
	if L.PCall(0, 1, 0) != LUA_OK {
		msg, _ := L.ToString(-1)
		t.Fatalf("running shebang+binary chunk failed: %s", msg)
	}
	if got, _ := L.ToString(-1); got != "shebang_bin_ok" {
		t.Fatalf("got %q, want shebang_bin_ok", got)
	}
}

func TestGoAPIStackBoundsSafety(t *testing.T) {
	L := NewState()
	defer L.Close()
	L.OpenLibs()

	// index 0 and out-of-range negative indices must not expose or overwrite ci.funcIdx
	if L.Type(0) != LUA_TNIL && L.Type(0) != LUA_TNONE {
		t.Fatalf("Type(0) = %d", L.Type(0))
	}
	mustPanicSub := func(fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic, got none")
			}
		}()
		fn()
	}
	L.PushInteger(10)
	mustPanicSub(func() { L.Copy(1, 0) })
	mustPanicSub(func() { L.Copy(1, -5) })
	mustPanicSub(func() { L.Rotate(0, 0) })
	mustPanicSub(func() { L.Pop(5) })
	mustPanicSub(func() { L.Arith(LUA_OPADD) })
}
