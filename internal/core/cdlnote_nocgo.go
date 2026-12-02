//go:build !cgo || !unix

package core

// cdlNoteTableWrite is a no-op when the C-bridge cache is not built.
func cdlNoteTableWrite(L *State, t *Table) {}
