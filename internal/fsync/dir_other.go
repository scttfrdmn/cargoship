//go:build !unix

package fsync

// syncDir does nothing: Windows can't open a directory to sync it, and NTFS
// journals the rename.
func syncDir(string) error { return nil }
