//go:build linux

package engine

import (
	"os"
	"syscall"
	"testing"
	"unsafe"
)

const (
	// fsImmutableFL is FS_IMMUTABLE_FL.
	fsImmutableFL = 0x10
	// 'f' is the type of the flags ioctls.
	fsIOCType = 102
)

// fsIOCSetFlags is FS_IOC_SETFLAGS, which is _IOW('f', 2, long). The size
// field is the width of a long, so it is 0x40086602 on 64-bit Linux and
// 0x40046602 on 32-bit.
var fsIOCSetFlags = uintptr(0x40000000) | unsafe.Sizeof(uintptr(0))<<16 | fsIOCType<<8 | 2

// makeImmutable marks path immutable, so that renaming another file onto it
// fails for every user, root included, and reports whether it could. The flag
// needs CAP_LINUX_IMMUTABLE, which root usually has but ordinary users and
// containers that drop the capability do not; the caller has a fallback for
// that.
func makeImmutable(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	flags := int32(fsImmutableFL)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), fsIOCSetFlags, uintptr(unsafe.Pointer(&flags))); errno != 0 {
		t.Logf("%s cannot be made immutable: %v", path, errno)
		return false
	}
	return true
}

// clearImmutable makes path mutable again, so that it can be removed.
func clearImmutable(t *testing.T, path string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var flags int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), fsIOCSetFlags, uintptr(unsafe.Pointer(&flags))); errno != 0 {
		t.Fatalf("making %s mutable: %v", path, errno)
	}
}
