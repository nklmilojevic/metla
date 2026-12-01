//go:build unix

package busy

import (
	"errors"
	"os"
	"syscall"
)

// IsLocked reports whether another process holds a BSD flock or POSIX fcntl
// advisory lock on path. Missing or unreadable files return false.
func IsLocked(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	fd := int(f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true
		}
	} else {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
	}

	fl := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 0}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &fl); err == nil && fl.Type != syscall.F_UNLCK {
		return true
	}
	return false
}
