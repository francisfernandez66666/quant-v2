//go:build windows

package filelock

import (
	"os"

	"golang.org/x/sys/windows"
)

// Lock acquires an exclusive lock on the first byte of f (blocking until
// available). Windows LockFileEx is per-handle, so callers must Lock and
// Unlock the same *os.File handle; the handle must be opened for read+write
// (O_RDWR), because LockFileEx rejects write-only handles with access denied.
func Lock(f *os.File) error {
	ol := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ol)
}

// Unlock releases the lock acquired by Lock on f.
func Unlock(f *os.File) error {
	ol := new(windows.Overlapped)
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
}
