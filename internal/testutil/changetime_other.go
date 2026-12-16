//go:build !windows

package testutil

// VolumeKeepsChangeTime reports whether the volume a path is on keeps a
// status change time (#2418). Every Unix file system keeps a ctime, so it
// does here, and a test that reads none has a broken reader. fileSystem is
// "".
func VolumeKeepsChangeTime(_ string) (keeps bool, fileSystem string, err error) {
	return true, "", nil
}
