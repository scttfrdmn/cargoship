package cost

import (
	"fmt"
	"strings"
	"unicode"
)

// An upload's location in its accrual entries (#1444 §1.1, the plan's PR 4,
// #1472): the s3://bucket/prefix it stored its objects under. A delete closes
// the entries of the upload it deleted there (#1473), and reconcile lists the
// locations its entries name (#1477), so both match an entry by its upload ID
// and its location, and every writer gives the location in one form.

// UploadLocation is the location of an upload under bucket and prefix, as
// an accrual entry records it: s3://bucket/prefix, the prefix without
// surrounding slashes (manifest.NormalizePrefix, #1012: "p", "/p/" and
// "p//" are one prefix), or s3://bucket for an upload at a bucket's root.
// A record site passes it as ClassUsage.Location.
func UploadLocation(bucket, prefix string) string {
	if p := strings.Trim(prefix, "/"); p != "" {
		return "s3://" + bucket + "/" + p
	}
	return "s3://" + bucket
}

// canonicalLocation is loc, an upload's s3://bucket/prefix, in
// UploadLocation's form; "" for "". It refuses one that isn't an S3 URI
// with a bucket, or that holds a control character, which an entry would
// carry into every listing and message that names it.
func canonicalLocation(loc string) (string, error) {
	if loc == "" {
		return "", nil
	}
	if strings.ContainsFunc(loc, unicode.IsControl) {
		return "", fmt.Errorf("location %q has a control character", loc)
	}
	rest, ok := strings.CutPrefix(loc, "s3://")
	if !ok {
		return "", fmt.Errorf("location %q is not an s3://bucket/prefix", loc)
	}
	bucket, prefix, _ := strings.Cut(rest, "/")
	if bucket == "" {
		return "", fmt.Errorf("location %q names no bucket", loc)
	}
	return UploadLocation(bucket, prefix), nil
}
