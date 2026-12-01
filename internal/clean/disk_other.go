//go:build !unix

package clean

import "errors"

// ErrAlreadyLocked is returned when another process holds the lock.
var ErrAlreadyLocked = errors.New("lock already held by another process")

// FreeBytes is unsupported on non-Unix platforms.
func FreeBytes(string) (uint64, error) {
	return 0, errors.New("statfs unsupported on this platform")
}

// FileLock is a no-op on non-Unix platforms.
type FileLock struct{}

// TryLock is a no-op on non-Unix platforms.
func TryLock(string) (*FileLock, error) { return &FileLock{}, nil }

// Release is a no-op on non-Unix platforms.
func (*FileLock) Release() {}
