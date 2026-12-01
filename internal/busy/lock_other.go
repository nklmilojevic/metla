//go:build !unix

package busy

// IsLocked is a no-op on non-Unix platforms.
func IsLocked(string) bool { return false }
