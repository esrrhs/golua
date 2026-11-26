//go:build !cgo || !unix

package core

import "sync"

// Pure-Go stand-in for POSIX random()/srandom() (TYPE_3, degree 31)
// when cgo is off. Matches glibc's default initstate for small seeds
// well enough for suite files that do not depend on exact sequences;
// with cgo the real libc generators are used.

var (
	nocgoRandMu    sync.Mutex
	nocgoRandState [31]int32
	nocgoRandFptr  int
	nocgoRandRptr  int
)

func init() {
	lSrand(1)
}

func lSrand(seed uint) {
	nocgoRandMu.Lock()
	defer nocgoRandMu.Unlock()
	s := int32(seed)
	if s == 0 {
		s = 1
	}
	nocgoRandState[0] = s
	for i := 1; i < 31; i++ {
		/* glibc: long int hi = s / 127773; ... */
		hi := s / 127773
		lo := s % 127773
		s = 16807*lo - 2836*hi
		if s < 0 {
			s += 0x7fffffff
		}
		nocgoRandState[i] = s
	}
	nocgoRandFptr = 3
	nocgoRandRptr = 0
	for i := 0; i < 10*31; i++ {
		nocgoRandLocked()
	}
}

func nocgoRandLocked() int32 {
	nocgoRandState[nocgoRandFptr] += nocgoRandState[nocgoRandRptr]
	i := nocgoRandState[nocgoRandFptr]
	/* discard sign bit (glibc TYPE_3) */
	val := i >> 1
	nocgoRandFptr++
	if nocgoRandFptr >= 31 {
		nocgoRandFptr = 0
	}
	nocgoRandRptr++
	if nocgoRandRptr >= 31 {
		nocgoRandRptr = 0
	}
	return val & 0x7fffffff
}

func lRand() int32 {
	nocgoRandMu.Lock()
	v := nocgoRandLocked()
	nocgoRandMu.Unlock()
	return v
}

const lRandMax = 2147483647
