package fleet

import (
	"fmt"
	"path"
	"strings"
)

// CleanBase returns a fleet base prefix in the form the prefixes built from it
// take, with empty segments dropped ("a//b" is "a/b"), and refuses a base with
// a "." or ".." segment (#1611). S3 keys are literal, but a writer's data and
// control prefixes are built with path.Join, which resolves those segments: a
// base of "." or "a/.." passed every check made on the string as typed, then
// named the bucket root, so scuttle --purge-data deleted the bucket-root
// writers/<id>/ its guard exists to protect, and init and sign-config wrote a
// bundle and a signature for the bucket root's fleet/<id>/.
func CleanBase(base string) (string, error) {
	for _, seg := range strings.Split(base, "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("fleet base %q has a %q segment: S3 keys are literal, but the fleet's prefixes "+
				"would resolve it, so the base would name another prefix than the one typed (#1611); give the base "+
				"without one, or s3://BUCKET for the bucket root", base, seg)
		}
	}
	return strings.Trim(path.Clean("/"+base), "/"), nil
}
