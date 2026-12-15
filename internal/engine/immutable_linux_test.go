//go:build linux

package engine

import (
	"os"
	"syscall"
	"testing"
	"unsafe"
)

const (
	// fsIOCSetFlags is FS_IOC_SETFLAGS, and fsImmutableFL is FS_IMMUTABLE_FL.
	fsIOCSetFlags = 0x40086602
	fsImmutableFL = 0x10
)

// makeImmutable marks path immutable, so that renaming another file onto it
// fails for every user, root included. A test cannot rely on permissions for
// that: root keeps a read-only directory writable.
func makeImmutable(t *testing.T, path string) {
	t.Helper()
	setImmutable(t, path, fsImmutableFL)
}

// clearImmutable makes path mutable again, so that it can be removed.
func clearImmutable(t *testing.T, path string) {
	t.Helper()
	setImmutable(t, path, 0)
}

func setImmutable(t *testing.T, path string, flags int32) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), fsIOCSetFlags, uintptr(unsafe.Pointer(&flags))); errno != 0 {
		t.Fatalf("setting the flags of %s: %v", path, errno)
	}
}
