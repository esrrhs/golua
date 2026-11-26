//go:build cgo && unix && amd64

package core

import (
	"testing"

	"github.com/esrrhs/golua/internal/fastcall"
)

func TestRawCallSysVStackAlignment(t *testing.T) {
	if got := fastcall.RawCall0(ffiAlign0Fn()); got != 0x12345678 {
		t.Fatalf("RawCall0 = %#x, want 0x12345678 (misaligned SP)", got)
	}
	if got := fastcall.RawCall1(ffiAlign1Fn(), 41); got != 42 {
		t.Fatalf("RawCall1 = %d, want 42 (misaligned SP)", got)
	}
	if got := fastcall.RawCall2(ffiAlign2Fn(), 19, 23); got != 42 {
		t.Fatalf("RawCall2 = %d, want 42 (misaligned SP)", got)
	}
}
