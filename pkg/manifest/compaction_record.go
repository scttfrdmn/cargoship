package manifest

import (
	"strings"
)

// CompactionBackupSuffix is the suffix of the backup a prune stores of a
// version's manifest, beside it, before it compacts the version (#1013):
// uploads/<id>/manifest.json.gz.pre-compact.bak.
const CompactionBackupSuffix = ".pre-compact.bak"

// NamesOtherUploads reports whether m names, by a file's or a chunk's key, a
// chunk under another upload's uploads/<id>/, as a version dataset prune
// compacted does: it lists the chunks of the versions it merged. Such a
// manifest's shard statistics count only its own version's chunks
// (MergeChain doesn't recompute them), so list and info sum its chunks for
// its compressed size (#2679).
func NamesOtherUploads(m *Manifest) bool { return namesOtherUploads(m) }

// namesOtherUploads reports whether m names, by Files[].S3Key or
// Chunks[].S3Key, a chunk under another upload's uploads/<id>/: a compaction
// does, merging its versions. The deduplication index isn't read
// (FileReferences): its keys are the upload's own, and go stale.
func namesOtherUploads(m *Manifest) bool {
	other := func(key string) bool {
		u := uploadOfKey(m.Prefix, m.Bucket, key)
		return u != "" && u != m.UploadID
	}
	for i := range m.Chunks {
		if other(m.Chunks[i].S3Key) {
			return true
		}
	}
	for i := range m.Files {
		if other(m.Files[i].S3Key) {
			return true
		}
	}
	return false
}

// uploadOfKey is the <id> of the uploads/<id>/ a chunk key of a manifest
// that records prefix and bucket is under, "" when it isn't under one.
func uploadOfKey(prefix, bucket, key string) string {
	rel := ResolveObjectKey(prefix, bucket, key)
	if p := strings.Trim(prefix, "/"); p != "" {
		var ok bool
		if rel, ok = strings.CutPrefix(rel, p+"/"); !ok {
			return ""
		}
	}
	rel = strings.TrimLeft(rel, "/")
	rest, ok := strings.CutPrefix(rel, "uploads/")
	if !ok {
		return ""
	}
	id, _, ok := strings.Cut(rest, "/")
	if !ok {
		return ""
	}
	return id
}
