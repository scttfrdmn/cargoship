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

// RebalanceChunkMetaKey is the user metadata
// (x-amz-meta-cargoship-rebalance) that balance --execute stores a chunk it
// writes with, from v0.52.0, and RebalanceChunkByKey its value (#1940). It
// says that the balance read each file it moved into the chunk from the
// chunk that file's entry's key names (#1938), and that each records its
// origin (FileEntry.RebalancedFrom), which a compaction by an older release
// drops from the manifest; the mark is on the chunk object, which no
// compaction rewrites. A chunk holding a file moved out of a rebalance chunk
// that records no origin, as an older balance of a compacted version may
// have filled with another version's bytes (#1930), isn't marked (#1995
// review, F1): only a content check can vouch for that file. It is sent with
// the chunk's PutObject, so it needs no permission beyond s3:PutObject. S3
// keeps it on a single CopyObject in place under the default COPY metadata
// directive, such as a change of storage class, and through a lifecycle
// transition; a multipart copy keeps it only if the tool copies the
// metadata. A chunk that has lost it is left to the content checks.
const (
	RebalanceChunkMetaKey = "cargoship-rebalance"
	RebalanceChunkByKey   = "by-key"
)
