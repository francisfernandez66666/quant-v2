//go:build !windows

package filelock

import (
	"os"
	"syscall"
)

// Lock acquires an exclusive advisory lock on f (blocking until available).
// Unlock releases the lock previously acquired by Lock.
func Lock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

// Unlock releases the exclusive lock acquired by Lock.
func Unlock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
