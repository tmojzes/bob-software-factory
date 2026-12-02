package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// MaxFile is the most that ReadFile reads of a file.
const MaxFile = 1 << 20

// ReadFile reads a regular file of the owner's, of at most MaxFile bytes.
// found is false if there is none. A link on the way to it that leads nowhere
// is an error, so that a file that is missing is never taken for one that the
// owner has not made.
func ReadFile(path string) (data []byte, found bool, err error) {
	// Not blocked by a FIFO, which is no regular file.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		if broken := brokenLink(path); broken != "" {
			return nil, false, fmt.Errorf("%s is a link that leads nowhere", broken)
		}
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", path)
	}
	if data, err = io.ReadAll(io.LimitReader(f, MaxFile+1)); err != nil {
		return nil, false, fmt.Errorf("%s: %w", path, err)
	}
	if len(data) > MaxFile {
		return nil, false, fmt.Errorf("%s is larger than %d bytes", path, MaxFile)
	}
	return data, true, nil
}

// brokenLink is the first part of path that is a link that leads nowhere, or
// "" if there is none.
func brokenLink(path string) string {
	path, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	var parts []string
	for p := path; ; p = filepath.Dir(p) {
		parts = append(parts, p)
		if filepath.Dir(p) == p {
			break
		}
	}
	for i := len(parts) - 1; i >= 0; i-- {
		info, err := os.Lstat(parts[i])
		if err != nil {
			// Nothing below it is there either.
			return ""
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if _, err := os.Stat(parts[i]); err != nil {
				return parts[i]
			}
		}
	}
	return ""
}
