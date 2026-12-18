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

// ParseLocation splits loc, an upload's s3://bucket/prefix, into its bucket
// and its prefix, the prefix without surrounding slashes, so
// UploadLocation(bucket, prefix) is loc's one form. It refuses one that
// isn't an S3 URI with a bucket, or that holds a control character, which an
// entry would carry into every listing and message that names it. A
// character that isn't a control character but changes how a line reads (a
// bidi override, a zero-width space) passes: S3 keys may hold one, so a
// message names a location with %q.
func ParseLocation(loc string) (bucket, prefix string, err error) {
	if strings.ContainsFunc(loc, unicode.IsControl) {
		return "", "", fmt.Errorf("location %q has a control character", loc)
	}
	rest, ok := strings.CutPrefix(loc, "s3://")
	if !ok {
		return "", "", fmt.Errorf("location %q is not an s3://bucket/prefix", loc)
	}
	bucket, prefix, _ = strings.Cut(rest, "/")
	if bucket == "" {
		return "", "", fmt.Errorf("location %q names no bucket", loc)
	}
	return bucket, strings.Trim(prefix, "/"), nil
}

// canonicalLocation is loc, an upload's s3://bucket/prefix, in
// UploadLocation's form; "" for "". It refuses what ParseLocation refuses.
// A delete (#1473) and reconcile (#1477) compare locations only in this
// form, never as given.
func canonicalLocation(loc string) (string, error) {
	if loc == "" {
		return "", nil
	}
	bucket, prefix, err := ParseLocation(loc)
	if err != nil {
		return "", err
	}
	return UploadLocation(bucket, prefix), nil
}

// IsRootedLocation reports whether loc, an upload's s3://bucket/prefix,
// spells its prefix with the slash after the bucket that a release before
// v0.44.0 kept for s3://b//p, as the upload's manifest records it ("/p",
// manifest.IsRootedPrefix): s3://b//p, or s3://b//p/. Such a release, or a
// resume of its state before v0.52.0, stored the upload's data under
// /p/uploads/<id>/, outside the prefix's own roots. A record site keeps that
// spelling in the entry (recordedLocation), so `budget reconcile` lists those
// roots for it (#2141). Every comparison of locations is in UploadLocation's
// form, so the entry is matched as one at s3://b/p is, by this build and an
// older one alike.
func IsRootedLocation(loc string) bool {
	if _, err := canonicalLocation(loc); err != nil || loc == "" {
		return false
	}
	_, raw, _ := strings.Cut(strings.TrimPrefix(loc, "s3://"), "/")
	return strings.HasPrefix(raw, "/") && strings.Trim(raw, "/") != ""
}

// recordedLocation is loc as a record site's accrual entry keeps it:
// UploadLocation's form, but loc as given when it is a rooted location
// (IsRootedLocation, #2141). It refuses what ParseLocation refuses.
func recordedLocation(loc string) (string, error) {
	key, err := canonicalLocation(loc)
	if err != nil || !IsRootedLocation(loc) {
		return key, err
	}
	return loc, nil
}
