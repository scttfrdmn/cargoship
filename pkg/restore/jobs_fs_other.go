//go:build !windows

package restore

// isTransientFileError is always false off Windows: POSIX rename replaces a
// file whatever handles are open on it, and opens are never refused for
// sharing.
func isTransientFileError(error) bool { return false }
