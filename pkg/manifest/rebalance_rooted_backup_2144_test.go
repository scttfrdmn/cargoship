package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rootedBackupV2 is where a prune of a release from v0.31.0 to v0.43.1 left
// the backup of v2, a version a release before v0.44.0 stored under
// s3://b//x: beside its manifest, under the prefix "/x" it recorded
// (rootedUploadsPrefix, #2132).
const rootedBackupV2 = "/x/uploads/v2/manifest.json.gz" + CompactionBackupSuffix

// rootedV2 is plainV2(withR), as a release before v0.44.0 recorded it under
// s3://b//x: the prefix "/x", and its keys built from it, with a.txt's
// mtime, which its own chunk holds it with.
func rootedV2(withR bool) *Manifest {
	m := plainV2(withR)
	m.Prefix = "/x"
	m.Files[0].ModTime = v2Time
	for i := range m.Chunks {
		m.Chunks[i].S3Key = "/x/" + m.Chunks[i].S3Key
	}
	for i := range m.Files {
		m.Files[i].S3Key = "/x/" + m.Files[i].S3Key
	}
	return m
}

// TestCheckRebalancedFiles_ARootedVersionsBackup pins #2144. A version a
// release before v0.44.0 stored under s3://b//x records the prefix "/x", and
// its objects are under /x/uploads/<id>/, as are those of a prune of a
// release up to v0.43.1 that compacted it, its .pre-compact.bak included. A
// balance from v0.42.0 to v0.43.1 could then leave it naming only its own
// chunks, with another version's bytes under a file's name. The check HEADed
// the backup only under x/uploads/ and x//uploads/, found none, and took the
// version for one never compacted: clean by order. It HEADs the rooted key
// too, for such a version read from x, and judges a backup there as it
// judges the others (#2032): one of a plain manifest that names the
// balance's chunk clears the file, and one that can't be read clears
// nothing.
func TestCheckRebalancedFiles_ARootedVersionsBackup(t *testing.T) {
	type outcome struct {
		byOrder                          int
		misbalanced, unresolved, unknown []string
	}
	const (
		atX       = "x/uploads/v2/manifest.json.gz" + CompactionBackupSuffix
		atLegacyX = "x//uploads/v2/manifest.json.gz" + CompactionBackupSuffix
	)
	for _, tc := range []struct {
		name       string
		readPrefix string
		backups    map[string]bool // by key: whether the backup stored there names R
		unreadable string          // a key a backup that isn't a manifest is stored at
		noOriginal bool            // v2's own chunk is gone, so R's content proves nothing
		want       outcome
		heads      []string // of the backups
	}{
		{name: "a rooted backup naming no R: the balance came after, and R holds v1's bytes", readPrefix: "x",
			backups: map[string]bool{rootedBackupV2: false}, want: outcome{misbalanced: []string{"a.txt"}},
			heads: []string{atX, atLegacyX, rootedBackupV2}},
		{name: "read from /x", readPrefix: "/x",
			backups: map[string]bool{rootedBackupV2: false}, want: outcome{misbalanced: []string{"a.txt"}},
			heads: []string{atX, atLegacyX, rootedBackupV2}},
		{name: "a rooted backup naming R: balanced while plain", readPrefix: "x",
			backups: map[string]bool{rootedBackupV2: true}, want: outcome{byOrder: 1},
			heads: []string{atX, atLegacyX, rootedBackupV2}},
		{name: "a rooted backup that isn't a manifest, and v2's chunk gone: order unknown", readPrefix: "x",
			unreadable: rootedBackupV2, noOriginal: true, want: outcome{unknown: []string{"a.txt"}},
			heads: []string{atX, atLegacyX, rootedBackupV2}},
		{name: "one under x/uploads/ naming R beside a rooted one naming none: either clears, as of two (#2032)",
			readPrefix: "x", backups: map[string]bool{atX: true, rootedBackupV2: false}, want: outcome{byOrder: 1},
			heads: []string{atX, atLegacyX, rootedBackupV2}},
		{name: "none stored: never compacted", readPrefix: "x", want: outcome{byOrder: 1},
			heads: []string{atX, atLegacyX, rootedBackupV2}},
		// Copied to y, its objects are under y/uploads/, which is where it is
		// read (ObjectKeys): no release stored it under /y.
		{name: "read from another prefix: no rooted key", readPrefix: "y", want: outcome{byOrder: 1},
			heads: []string{"y/uploads/v2/manifest.json.gz" + CompactionBackupSuffix,
				"y//uploads/v2/manifest.json.gz" + CompactionBackupSuffix}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCheckStore()
			// v2's own chunk holds a.txt as v2 stored it, and R, which an old
			// balance made after the compaction, v1's bytes under its name.
			if !tc.noOriginal {
				s.put("/x/"+v2Chunk, chunkTar(t, map[string]member{"a.txt": {aV2, v2Time}}), v2Time)
			}
			s.put("/x/"+v2Rebal, chunkTar(t, map[string]member{"a.txt": {aV1, v2Time}}), compactedAt.Add(time.Hour))
			for key, namesR := range tc.backups {
				storeBackup(t, s, key, rootedV2(namesR), compactedAt)
			}
			if tc.unreadable != "" {
				s.put(tc.unreadable, []byte("cargoship-test 2144: not a manifest"), compactedAt)
			}
			r, err := CheckRebalancedFiles(context.Background(), s, rootedV2(true), "b", tc.readPrefix)
			require.NoError(t, err)
			paths := func(fs []MovedFile) []string {
				var out []string
				for _, f := range fs {
					out = append(out, f.Path)
				}
				return out
			}
			got := outcome{byOrder: r.ByOrder, misbalanced: paths(r.Misbalanced), unresolved: paths(r.Unresolved),
				unknown: paths(r.OrderUnknown)}
			assert.Equal(t, tc.want, got, "misbalanced: %+v; unresolved: %+v; order unknown: %+v",
				r.Misbalanced, r.Unresolved, r.OrderUnknown)
			var heads []string
			for _, k := range s.heads {
				if strings.HasSuffix(k, CompactionBackupSuffix) {
					heads = append(heads, k)
				}
			}
			assert.Equal(t, tc.heads, heads, "the backups HEADed")
		})
	}
}
