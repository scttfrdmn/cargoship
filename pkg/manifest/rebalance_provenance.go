package manifest

import "strings"

// IsRebalanceChunkKey reports whether key, a chunk key of a manifest that
// records prefix and bucket, names a chunk balance --execute wrote (#1940):
// relative to the prefix, it is uploads/<id>/shard-<n>/chunk-rebalance-<m>
// with .tar.zst, or .tar uncompressed, n and m decimal. The key is read in
// every form a writer records a chunk key in, or a read re-roots it to
// (RelocateUploadID): relative, with a leading slash, scoped under the
// prefix, bucket-qualified or a URL (ResolveObjectKey). Only balance names a
// chunk so. A direct upload's file key isn't a chunk key: since v0.31.0 it is
// under uploads/<id>/files/, which this never matches, and before it was the
// file's own <prefix>/<path>, which may have any shape. So this is asked only
// of a chunked manifest's keys.
func IsRebalanceChunkKey(prefix, bucket, key string) bool {
	if key == "" {
		return false
	}
	rel := ResolveObjectKey(prefix, bucket, key)
	if p := strings.Trim(prefix, "/"); p != "" {
		var ok bool
		if rel, ok = strings.CutPrefix(rel, p+"/"); !ok {
			return false
		}
	}
	// #1966 r2, N-a: and the slash of a pre-#1012 "p//uploads/" key, as
	// resolveFullKey drops it.
	rel = strings.TrimLeft(rel, "/")
	seg := strings.Split(rel, "/")
	if len(seg) != 4 || seg[0] != "uploads" || seg[1] == "" {
		return false
	}
	if n, ok := strings.CutPrefix(seg[2], "shard-"); !ok || !isDecimal(n) {
		return false
	}
	name, ok := strings.CutPrefix(seg[3], rebalancedChunkName)
	if !ok {
		return false
	}
	for _, ext := range []string{".tar.zst", ".tar"} {
		if id, cut := strings.CutSuffix(name, ext); cut {
			return isDecimal(id)
		}
	}
	return false
}

// isDecimal reports whether s is one or more ASCII digits.
func isDecimal(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}
