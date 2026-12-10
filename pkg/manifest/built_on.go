package manifest

import (
	"sort"
	"strings"
)

// BuiltOnMisread is an object of a version that the readers of a version
// built on it would look for at another key than a read of that version on
// its own finds it at (BuiltOnMisreads).
type BuiltOnMisread struct {
	// UploadID is the version that records the object, and Path the file's
	// path, or "" for a chunk.
	UploadID, Path string
	// Key is where a read of that version finds the object, and ReadAt
	// where the merged view of a version built on the chain reads it.
	Key, ReadAt string
}

// BuiltOnMisreads returns the objects of chain, the version chain a new
// version written to bucket under prefix builds on, newest first, that the
// new version's readers would read at another key than a read of the
// version that records each, from prefix on its own, finds it at, sorted by
// Key.
// Restore and verify read a version through the merged view of its chain
// (MergeChain), so a version whose view reads its parents' objects where
// they don't is one a writer must not store: it records the files it
// doesn't change as stored, at keys nothing reads (#2151). Sync and
// incremental upload judge the version they build on as it is read on its
// own (#1638); this judges the chain as the new version's readers will.
// MergeChain carries each entry's own prefix and bucket (entryPrefix), so a
// copy of the chain at prefix, in this bucket or another, reads alike both
// ways, and nothing is returned.
//
// A chain every version of which records prefix, but for slashes, which
// key resolution trims, and bucket is read by one prefix and bucket both
// ways, so it isn't merged and read twice: on two versions of a million
// files that cost 2 s and 1.7 GB, for nothing to find (#2151 review, M1).
func BuiltOnMisreads(chain []*Manifest, bucket, prefix string) []BuiltOnMisread {
	if len(chain) == 0 || chain[0] == nil || !recordsAnother(chain, bucket, prefix) {
		return nil
	}
	head := chain[0]
	next := &Manifest{Version: ManifestVersion, Bucket: bucket, Prefix: prefix, SourcePath: head.SourcePath,
		DatasetID: head.DatasetID, PreviousManifestID: head.UploadID}
	view := MergeChain(append([]*Manifest{next}, chain...))
	merged := NewObjectKeys(view, prefix)
	own := make([]*ObjectKeys, len(chain))
	var out []BuiltOnMisread
	seen := map[string]bool{}
	check := func(path, s3Key string, member int) {
		if s3Key == "" || seen[s3Key] || member < 0 || member >= len(chain) {
			return
		}
		seen[s3Key] = true
		if own[member] == nil {
			own[member] = NewObjectKeys(chain[member], prefix)
		}
		if key, at := own[member].Key(s3Key), merged.Key(s3Key); key != at {
			out = append(out, BuiltOnMisread{UploadID: chain[member].UploadID, Path: path, Key: key, ReadAt: at})
		}
	}
	// A file's entry is that of the version its chain depth names: next
	// is depth 0.
	for i := range view.Files {
		check(view.Files[i].Path, view.Files[i].S3Key, view.Files[i].chainDepth-1)
	}
	// A chunk's is that of the newest version holding its key, as
	// MergeChain takes it.
	chunkOf := map[string]int{}
	for j := len(chain) - 1; j >= 0; j-- {
		for i := range chain[j].Chunks {
			chunkOf[chain[j].Chunks[i].S3Key] = j
		}
	}
	for i := range view.Chunks {
		member, ok := chunkOf[view.Chunks[i].S3Key]
		if !ok {
			member = -1
		}
		check("", view.Chunks[i].S3Key, member)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// recordsAnother reports whether a version of chain records another prefix
// than prefix, slashes trimmed, or another bucket than bucket, those the new
// version is written to: only then can the merged view, which takes those of
// a stub of the new version, read an entry by another version's than its
// own (entryPrefix). Not chain[0]'s bucket: the chain a first version on a
// copy in another bucket builds on is the copied parent alone, which records
// the bucket it was copied from, as its copied parents do.
//
// It trims a leading slash. #2139 refuses to build a version on a chain with
// a version held rooted (HeldRooted), whose objects are under
// /y/uploads/<id>/, and reads one moved to the current layout, which records
// "/y" with nothing there, as y, so the two are one prefix here. Once #2141
// lets a version be built on a held-rooted chain, which is read apart from
// y, this must tell the two apart too, or the check is skipped on a chain it
// should read.
func recordsAnother(chain []*Manifest, bucket, prefix string) bool {
	at := strings.Trim(prefix, "/")
	for _, m := range chain {
		if m != nil && (strings.Trim(m.Prefix, "/") != at || m.Bucket != bucket) {
			return true
		}
	}
	return false
}
