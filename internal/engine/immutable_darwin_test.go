//go:build darwin

package engine

import (
	"syscall"
	"testing"
)

// ufImmutable is UF_IMMUTABLE, which the syscall package does not name.
const ufImmutable = 0x2

// makeImmutable marks path immutable, so that renaming another file onto it
// fails for every user, root included. A test cannot rely on permissions for
// that: root keeps a read-only directory writable.
func makeImmutable(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Chflags(path, ufImmutable); err != nil {
		t.Fatalf("making %s immutable: %v", path, err)
	}
}

// clearImmutable makes path mutable again, so that it can be removed.
func clearImmutable(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Chflags(path, 0); err != nil {
		t.Fatalf("making %s mutable: %v", path, err)
	}
}
