//go:build cgo && unix

package core

// The C library's locale. os.setlocale, strcoll and the ctype predicates
// are all that library's: Go has none of them.

/*
#include "cdlbridge.h"
*/
import "C"

import "unsafe"

func init() {
	setLocaleHook = func(cat int, name string) (string, string, bool) {
		cname := C.CString(name)
		defer C.free(unsafe.Pointer(cname))
		r := C.cdl_setlocale(C.int(cat), cname)
		if r == nil {
			return "", "", false /* not available, as in C */
		}
		return C.GoString(r), C.GoString(C.cdl_decpoint()), true
	}
	localeQueryHook = func(cat int) string {
		r := C.cdl_setlocale(C.int(cat), nil) /* setlocale(cat, NULL) */
		if r == nil {
			return ""
		}
		return C.GoString(r)
	}
	strColl = func(a, b string) int {
		ca := C.CString(a)
		cb := C.CString(b)
		defer C.free(unsafe.Pointer(ca))
		defer C.free(unsafe.Pointer(cb))
		return int(C.cdl_strcoll(ca, cb))
	}
	ctypeToLower = func(c byte) byte { return byte(C.cdl_tolower(C.int(c))) }
	ctypeToUpper = func(c byte) byte { return byte(C.cdl_toupper(C.int(c))) }
	ctypeIsAlpha = func(c byte) bool { return C.cdl_isalpha(C.int(c)) != 0 }
	ctypeIsCntrl = func(c byte) bool { return C.cdl_iscntrl(C.int(c)) != 0 }
	ctypeIsDigit = func(c byte) bool { return C.cdl_isdigit(C.int(c)) != 0 }
	ctypeIsGraph = func(c byte) bool { return C.cdl_isgraph(C.int(c)) != 0 }
	ctypeIsLower = func(c byte) bool { return C.cdl_islower(C.int(c)) != 0 }
	ctypeIsPunct = func(c byte) bool { return C.cdl_ispunct(C.int(c)) != 0 }
	ctypeIsSpace = func(c byte) bool { return C.cdl_isspace(C.int(c)) != 0 }
	ctypeIsUpper = func(c byte) bool { return C.cdl_isupper(C.int(c)) != 0 }
	ctypeIsAlnum = func(c byte) bool { return C.cdl_isalnum(C.int(c)) != 0 }
	ctypeIsXDigit = func(c byte) bool { return C.cdl_isxdigit(C.int(c)) != 0 }

	/* os.date: libc strftime so LC_TIME from os.setlocale is visible. */
	osStrftimeC = func(epoch int64, utc bool, spec string) (string, bool) {
		cspec := C.CString(spec)
		defer C.free(unsafe.Pointer(cspec))
		var buf [250]byte /* SIZETIMEFMT in loslib.c */
		u := C.int(0)
		if utc {
			u = 1
		}
		n := C.cdl_strftime((*C.char)(unsafe.Pointer(&buf[0])), C.size_t(len(buf)),
			cspec, C.longlong(epoch), u)
		if n == ^C.size_t(0) { /* (size_t)-1: gmtime/localtime failed */
			return "", false
		}
		return C.GoStringN((*C.char)(unsafe.Pointer(&buf[0])), C.int(n)), true
	}

	osMktimeC = func(sec, min, hour, mday, mon, year, isdst int) (t int64, osec, omin, ohour, omday, omon, oyear, owday, oyday, oisdst int) {
		csec := C.int(sec)
		cmin := C.int(min)
		chour := C.int(hour)
		cmday := C.int(mday)
		cmon := C.int(mon)
		cyear := C.int(year)
		cwday := C.int(0)
		cyday := C.int(0)
		cisdst := C.int(isdst)
		res := C.cdl_mktime(&csec, &cmin, &chour, &cmday, &cmon, &cyear, &cwday, &cyday, &cisdst)
		return int64(res), int(csec), int(cmin), int(chour), int(cmday), int(cmon), int(cyear), int(cwday), int(cyday), int(cisdst)
	}
}

// localeCatOf turns the category os.setlocale was given into the LC_* it
// means, by its place in Lua's list. The LC_* are not plain numbers on
// every platform, so C answers this one.
func localeCatOf(which int) int { return int(C.cdl_lc_cat(C.int(which))) }
