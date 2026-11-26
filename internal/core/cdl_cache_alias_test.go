//go:build cgo && unix

package core

import "testing"

// TestCBridgeSetFieldCacheAlias is the macOS luaposix failure: st_mode and
// st_ctime share a short-string cache slot. The first fill leaves that
// slot holding "PosixStat", so the second fill records both keys from the
// arena and finishes with the slot holding "st_ctime". The third fill then
// emits st_mode from the arena and st_ctime from the cache; flushing must
// not let the arena intern rewrite the cached key.
func TestCBridgeSetFieldCacheAlias(t *testing.T) {
	L := NewState()
	t.Cleanup(L.Close)
	L.OpenLibs()
	fn := cdlTestFillStatPtr()
	cdlPushCClosurePtr(L, cFunc(fn), fn, 0)
	L.SetGlobal("fillstat")
	err := L.DoString(`
		local function check(tag, prime)
			local t = fillstat(prime)
			if t.st_mode ~= 33188 then
				error(tag.." st_mode="..tostring(t.st_mode))
			end
			if t.st_ctime ~= 1795651200 then
				error(tag.." st_ctime="..tostring(t.st_ctime))
			end
			if t.st_ino ~= 42 then
				error(tag.." st_ino="..tostring(t.st_ino))
			end
			if t.st_mtime ~= 1795651201 then
				error(tag.." st_mtime="..tostring(t.st_mtime))
			end
			if t.st_size ~= 5 or t.st_nlink ~= 1 then
				error(tag.." size/nlink")
			end
		end
		check("a", true)
		check("b", false)
		check("c", false)
	`)
	if err != nil {
		t.Fatal(err)
	}
}
