package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestGoneUploads_UnchainedVersionsByRecords pins #2051 at the chain check
// itself. The entry records the chain h → m → g → o, newest first, and its
// stamp of h's manifest is from before a `cargoship balance --execute`
// rewrote it, as a cycle within the entry's age that records the rewrite
// leaves it. A `dataset prune` then compacted h, backing up the balance's
// manifest, removed the manifests of m and o, and removed g, which the
// dataset reads nothing of. By the stamp alone, no compaction explains g's
// absence. The record of h's rewrite lists the balance's manifest and its
// size, and the backup is matched against it, as the expiry check matches
// it (#2005 review F2): the chain is cut at h. So it is when the record
// marks h's manifest a compaction (Rewrite.Compacted).
func TestGoneUploads_UnchainedVersionsByRecords(t *testing.T) {
	const prefix = "p"
	up := manifest.UploadsPrefix(prefix)
	mkey := func(id string) string { return up + id + "/" + manifest.ManifestFileNameGZ }
	chunk := func(id string) string { return up + id + "/chunks/c-000.tar.zst" }
	objects := map[string]manifest.ObjectStamp{
		mkey("h"):                          {Key: mkey("h"), Size: 400, ETag: `"h-compacted"`},
		mkey("h") + preCompactBackupSuffix: {Key: mkey("h") + preCompactBackupSuffix, Size: 200, ETag: `"h-balanced"`},
	}
	for _, id := range []string{"h", "m", "o"} {
		objects[chunk(id)] = manifest.ObjectStamp{Key: chunk(id), Size: 1 << 20, ETag: `"c"`}
	}
	stamps := make(map[string]manifest.ObjectStamp)
	for _, id := range []string{"h", "m", "g", "o"} {
		stamps[id] = manifest.ObjectStamp{Key: mkey(id), Size: 100, ETag: `"` + id + `-v1"`}
	}
	rec := manifestcache.Recorded{Chain: []string{"h", "m", "g", "o"}, Stamps: stamps}
	cached := &manifest.Manifest{UploadID: "h", Prefix: prefix, Files: []manifest.FileEntry{
		{Path: "a.txt", S3Key: up + "h/files/a.txt"}, {Path: "b.txt", S3Key: up + "o/files/b.txt"}}}
	recordOf := func(etag string, size int64, compacted bool) map[string]manifestcache.Rewrite {
		r := manifestcache.Rewrite{UploadID: "h", Manifests: map[string]string{mkey("h"): etag}, Compacted: compacted}
		if size > 0 {
			r.ManifestSizes = map[string]int64{mkey("h"): size}
		}
		return map[string]manifestcache.Rewrite{"h": r}
	}

	tests := []struct {
		name    string
		records map[string]manifestcache.Rewrite
		want    []string // the versions named gone from the chain
		cut     []string // the chain for the entry to record
	}{
		{"no record: by the stamp alone, no compaction", nil, []string{"g", "m"}, nil},
		{"the record lists the balance's manifest and its size", recordOf(`"h-balanced"`, 200, false), nil, []string{"h"}},
		{"the record lists the balance's manifest, with no size", recordOf(`"h-balanced"`, 0, false), nil, []string{"h"}},
		{"the record marks a compaction", recordOf(`"h-compacted"`, 400, true), nil, []string{"h"}},
		{"the record lists another manifest", recordOf(`"h-other"`, 300, false), []string{"g", "m"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			gone, links, err := goneUploads(context.Background(), objectLister2012{objects: objects, requests: &requests},
				"b", prefix, cached, rec, tt.records)
			require.NoError(t, err)
			require.NoError(t, links.err)
			assert.Empty(t, gone, "the dataset reads files from h and o, which are stored")
			assert.Equal(t, tt.want, links.unchained)
			assert.Equal(t, tt.cut, links.cut)
		})
	}
}

// TestGoneUploads_APutBackOverACompactionKeepsTheChain pins #2054's review
// and #2057 at the chain check. The entry records the chain h → m → g → o,
// as in TestGoneUploads_UnchainedVersionsByRecords, and g, which the dataset
// reads nothing of, is gone. A compacted version's backup is listed, but the
// manifest listed at its key is a copy of the backup, put back over the
// compaction with the backup kept, as prune's failed undo or an operator
// leaves it: it builds on the versions before it, so none explains g's
// absence, and the check names g, with no chain to cut. The record marks
// the compaction (Rewrite.Compacted) of the parent or of a version below it,
// whose manifest checkRewrites doesn't hold to the record, or the put-back
// has a new ETag, as under SSE-KMS or as a multipart write, and the backup's
// size, of the record's manifest or the stamp's.
func TestGoneUploads_APutBackOverACompactionKeepsTheChain(t *testing.T) {
	const prefix = "p"
	up := manifest.UploadsPrefix(prefix)
	mkey := func(id string) string { return up + id + "/" + manifest.ManifestFileNameGZ }
	chunk := func(id string) string { return up + id + "/chunks/c-000.tar.zst" }
	stamps := make(map[string]manifest.ObjectStamp)
	for _, id := range []string{"h", "m", "g", "o"} {
		stamps[id] = manifest.ObjectStamp{Key: mkey(id), Size: 100, ETag: `"` + id + `-v1"`}
	}
	rec := manifestcache.Recorded{Chain: []string{"h", "m", "g", "o"}, Stamps: stamps}
	cached := &manifest.Manifest{UploadID: "h", Prefix: prefix, Files: []manifest.FileEntry{
		{Path: "a.txt", S3Key: up + "h/files/a.txt"}, {Path: "b.txt", S3Key: up + "o/files/b.txt"},
		{Path: "c.txt", S3Key: up + "m/files/c.txt"}}}
	// listed is the chunks of h, m and o, and, of version id, the manifest
	// and its backup as given.
	listed := func(id string, cur, bak manifest.ObjectStamp) map[string]manifest.ObjectStamp {
		objects := map[string]manifest.ObjectStamp{}
		for _, v := range []string{"h", "m", "o"} {
			objects[chunk(v)] = manifest.ObjectStamp{Key: chunk(v), Size: 1 << 20, ETag: `"c"`}
		}
		cur.Key, bak.Key = mkey(id), mkey(id)+preCompactBackupSuffix
		objects[cur.Key], objects[bak.Key] = cur, bak
		return objects
	}
	recordOf := func(id, etag string, size int64, compacted bool) map[string]manifestcache.Rewrite {
		return map[string]manifestcache.Rewrite{id: {UploadID: id, Manifests: map[string]string{mkey(id): etag},
			ManifestSizes: map[string]int64{mkey(id): size}, Compacted: compacted}}
	}
	balanced := manifest.ObjectStamp{Size: 200, ETag: `"h-balanced"`}
	tests := []struct {
		name    string
		objects map[string]manifest.ObjectStamp
		records map[string]manifestcache.Rewrite
		want    []string // the versions named gone from the chain
	}{
		{"the parent, its compaction marked, the backup put back",
			listed("h", balanced, balanced), recordOf("h", `"h-compacted"`, 400, true), []string{"g", "m"}},
		{"a version below the parent, its compaction marked, the backup put back",
			listed("m", manifest.ObjectStamp{Size: 200, ETag: `"m-balanced"`},
				manifest.ObjectStamp{Size: 200, ETag: `"m-balanced"`}), recordOf("m", `"m-compacted"`, 400, true),
			[]string{"g"}},
		{"a put-back of the record's manifest with a new ETag",
			listed("h", manifest.ObjectStamp{Size: 200, ETag: `"h-put-back-1"`}, balanced),
			recordOf("h", `"h-balanced"`, 200, false), []string{"g", "m"}},
		{"a put-back of the manifest stamped with a new ETag, no record (#2057)",
			listed("h", manifest.ObjectStamp{Size: 100, ETag: `"h-put-back-1"`},
				manifest.ObjectStamp{Size: 100, ETag: `"h-v1"`}), nil, []string{"g", "m"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			gone, links, err := goneUploads(context.Background(), objectLister2012{objects: tt.objects, requests: &requests},
				"b", prefix, cached, rec, tt.records)
			require.NoError(t, err)
			require.NoError(t, links.err)
			assert.Empty(t, gone, "the dataset reads files from h, m and o, which are stored")
			assert.Equal(t, tt.want, links.unchained)
			assert.Empty(t, links.cut, "a copy of the backup is no compaction")
		})
	}
}
