//go:build cgo && unix && amd64

package core

/*
#include <stdint.h>

static int cdl_empty_c(void) { return 42; }
static int cdl_add1(int x) { return x + 1; }

__attribute__((noinline))
static uintptr_t cdl_sysv_align0(void) {
	volatile __int128 aligned_local __attribute__((aligned(16))) = 0x12345678;
	return (((uintptr_t)&aligned_local) & 15) == 0 ? (uintptr_t)aligned_local : 0;
}

__attribute__((noinline))
static uintptr_t cdl_sysv_align1(uintptr_t a) {
	volatile __int128 aligned_local __attribute__((aligned(16))) = a;
	return (((uintptr_t)&aligned_local) & 15) == 0 ? (uintptr_t)aligned_local + 1 : 0;
}

__attribute__((noinline))
static uintptr_t cdl_sysv_align2(uintptr_t a, uintptr_t b) {
	volatile __int128 aligned_local __attribute__((aligned(16))) = a + b;
	return (((uintptr_t)&aligned_local) & 15) == 0 ? (uintptr_t)aligned_local : 0;
}

static uintptr_t cdl_empty_c_fn(void) { return (uintptr_t)cdl_empty_c; }
static uintptr_t cdl_add1_fn(void) { return (uintptr_t)cdl_add1; }
static uintptr_t cdl_sysv_align0_fn(void) { return (uintptr_t)cdl_sysv_align0; }
static uintptr_t cdl_sysv_align1_fn(void) { return (uintptr_t)cdl_sysv_align1; }
static uintptr_t cdl_sysv_align2_fn(void) { return (uintptr_t)cdl_sysv_align2; }
*/
import "C"

func ffiEmptyC() int       { return int(C.cdl_empty_c()) }
func ffiAdd1C(x int) int   { return int(C.cdl_add1(C.int(x))) }
func ffiEmptyFn() uintptr  { return uintptr(C.cdl_empty_c_fn()) }
func ffiAdd1Fn() uintptr   { return uintptr(C.cdl_add1_fn()) }
func ffiAlign0Fn() uintptr { return uintptr(C.cdl_sysv_align0_fn()) }
func ffiAlign1Fn() uintptr { return uintptr(C.cdl_sysv_align1_fn()) }
func ffiAlign2Fn() uintptr { return uintptr(C.cdl_sysv_align2_fn()) }
