//go:build !unix

package manifest

// canMakeIn is the error os.Mkdir gives a directory made in dir, found
// without making one (#2146 review, I1): nil, as only a dry run off Windows
// asks. Windows decides it by the directory's ACL, which no dry run reads.
func canMakeIn(_ string) error {
	return nil
}
