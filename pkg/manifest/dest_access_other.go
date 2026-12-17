//go:build !linux && !darwin

package manifest

// canMakeIn is the error os.Mkdir gives a directory made in dir, found
// without making one (#2146 review, I1): nil, as only a dry run on Linux or
// macOS asks. Windows decides it by the directory's ACL, which no dry run
// reads.
func canMakeIn(_ string) (definite bool, err error) {
	return false, nil
}

// canWriteThrough is the error a restore that writes through os.Root, opened
// at root, gets making a file or a directory in dir (#2459): nil, as for
// canMakeIn.
func canWriteThrough(_, _ string) (definite bool, err error) {
	return false, nil
}
