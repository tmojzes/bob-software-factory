//go:build darwin

package engine

import (
	"syscall"
	"testing"
)

// ufImmutable is UF_IMMUTABLE, which the syscall package does not name.
const ufImmutable = 0x2

// makeImmutable marks path immutable, so that renaming another file onto it
// fails for every user, root included, and reports whether it could. An owner
// may set the flag, so a non-root owner takes this path; the caller has a
// fallback for a file system that does not keep the flag.
func makeImmutable(t *testing.T, path string) bool {
	t.Helper()
	if err := syscall.Chflags(path, ufImmutable); err != nil {
		t.Logf("%s cannot be made immutable: %v", path, err)
		return false
	}
	return true
}

// clearImmutable makes path mutable again, so that it can be removed.
func clearImmutable(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Chflags(path, 0); err != nil {
		t.Fatalf("making %s mutable: %v", path, err)
	}
}
