//go:build integration

package manifest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// cleanedCompactedFixture is the v0.51.1 fixture of a direct dataset synced
// three times to s3://b/archives//dataset and then pruned by that release
// (#2689): its prune compacted the second version, which merged the first's
// data.bin at the key the first stored it at, under the prefix as path.Join
// cleaned it, and removed the first's manifest.
const cleanedCompactedFixture = "../../tests/e2e/testdata/archives/v0.51.1/cleaned-direct-compacted"

// cleanedCompactedLayout is that fixture's record of itself.
type cleanedCompactedLayout struct {
	Prefix           string   `json:"prefix"`
	KeyPrefix        string   `json:"key_prefix"`
	CleanedKeyPrefix string   `json:"cleaned_key_prefix"`
	UploadIDs        []string `json:"upload_ids"`
}

// replayCleanedCompacted stores the fixture's objects, as v0.51.1 stored
// them, in a fresh bucket, and returns the bucket, its client and the
// fixture's record.
func replayCleanedCompacted(t *testing.T) (string, *s3.Client, cleanedCompactedLayout) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(cleanedCompactedFixture, "fixture.json"))
	require.NoError(t, err)
	var fx cleanedCompactedLayout
	require.NoError(t, json.Unmarshal(raw, &fx))
	require.Len(t, fx.UploadIDs, 3)
	bucket, c := newPrefixKeysBucket(t)
	for dir, keyPrefix := range map[string]string{"objects": fx.KeyPrefix, "objects-cleaned": fx.CleanedKeyPrefix} {
		root := filepath.Join(cleanedCompactedFixture, dir)
		require.NoError(t, filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			putTestObject(t, c, bucket, keyPrefix+filepath.ToSlash(rel), body)
			return nil
		}))
	}
	return bucket, c, fx
}

// putTestObject stores body at key in bucket.
func putTestObject(t *testing.T, c *s3.Client, bucket, key string, body []byte) {
	t.Helper()
	_, err := c.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
		Body: bytes.NewReader(body)})
	require.NoError(t, err)
}

// fileNamed returns the entry of m whose path ends in /name.
func fileNamed(t *testing.T, m *Manifest, name string) FileEntry {
	t.Helper()
	for _, f := range m.Files {
		if strings.HasSuffix(f.Path, "/"+name) {
			return f
		}
	}
	t.Fatalf("no file %s in %s", name, m.UploadID)
	return FileEntry{}
}

// headsAt reports whether an object is stored at key.
func headsAt(t *testing.T, c *s3.Client, bucket, key string) bool {
	t.Helper()
	_, err := c.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	return err == nil
}

// TestCompactedVersion_ReadsItsRootsFilesWhereTheRootStoredThem pinned
// #2689 against the v0.51.1 fixture: a direct upload before #2052 to
// s3://b/x//y stored each file under the prefix as path.Join cleaned it, and
// a prune before v0.52.0 compacted a later version by merging the root's
// entries into it, keys and all. Every manifest of that fixture was written
// by a release before the format floor (#3166), so the compacted version
// and the head built on it are refused, with the one message, before any
// key of theirs is read.
func TestCompactedVersion_ReadsItsRootsFilesWhereTheRootStoredThem(t *testing.T) {
	bucket, c, fx := replayCleanedCompacted(t)
	ctx := context.Background()
	root := fx.UploadIDs[0]
	want := fx.CleanedKeyPrefix + "uploads/" + root + "/files/data.bin"
	require.True(t, headsAt(t, c, bucket, want), "the fixture stores the root's data.bin at %s", want)

	for _, id := range fx.UploadIDs[1:] {
		m, err := DownloadFromS3(ctx, c, bucket, fx.Prefix, id)
		assert.Nil(t, m, id)
		requireFloorRefusal(t, err, "")
	}
}

// plantedAtTypedPrefix stores, at prefix as typed, the manifest of a direct
// version id that a prune compacted, of the dataset whose root is root, with
// one file recorded at key, and returns it.
func plantedAtTypedPrefix(t *testing.T, c *s3.Client, bucket, prefix, id, root, key string) *Manifest {
	t.Helper()
	return plantedFileAtTypedPrefix(t, c, bucket, prefix, id, root, "data.bin", key)
}

// plantedFileAtTypedPrefix is plantedAtTypedPrefix with the file at rel in
// the source, as its entry records it. The entry records the SHA-256 of
// "owned", the bytes the tests store at key, as a planter who can read them
// would, so only the listing decides where it is read (#2689 review round
// 5): an entry with none is never read where a merged upload stored it.
func plantedFileAtTypedPrefix(t *testing.T, c *s3.Client, bucket, prefix, id, root, rel, key string) *Manifest {
	t.Helper()
	b, err := NewBuilder(id, "/src", bucket, prefix, "us-east-1")
	require.NoError(t, err)
	now := time.Now()
	sum := sha256.Sum256([]byte("owned"))
	b.AddFile(FileEntry{Path: "/src/" + rel, Size: 5, ModTime: now})
	b.RecordDirect("/src/"+rel, DirectFileRecord{S3Key: key, Size: 5, ModTime: now, Mode: 0o600,
		Checksum: hex.EncodeToString(sum[:])})
	m := b.Finalize()
	m.DatasetID, m.VersionOrdinal, m.SyncType = root, 2, SyncTypeFull
	require.NoError(t, m.UploadToS3(context.Background(), c, true))
	return m
}

// TestCompactedVersion_APlantedManifestCantReadAnotherDatasetsPrunedFiles
// pins the binding #2689 reads a compacted version's root's file by, which a
// manifest planted at the prefix as typed must not satisfy (#2088 review H1).
// The dataset at x/y, the prefix as path.Join cleans x//y, pruned its root
// d1 and compacted dc, whose manifest names d1's file, and d1's root holds no
// manifest any more. A manifest planted under x//y claims a compaction of a
// dataset whose root is d1, with d1's file recorded at its key. It records a
// prefix that isn't its canonical spelling, a form no release since v0.58.0
// writes, so it is refused as the floor refuses (#3168), before any key of
// it is read: it can't restore, verify or delete d1's file.
func TestCompactedVersion_APlantedManifestCantReadAnotherDatasetsPrunedFiles(t *testing.T) {
	bucket, c := newPrefixKeysBucket(t)
	ctx := context.Background()
	const typed, cleaned = "x//y", "x/y"
	d1, dc := "20261208-00000000000000d1", "20261208-00000000000000dc"
	victim := cleaned + "/uploads/" + d1 + "/files/data.bin"
	putTestObject(t, c, bucket, victim, []byte("owned"))
	plantedAtTypedPrefix(t, c, bucket, cleaned, dc, d1, victim) // the dataset's own compacted version
	own, err := DownloadFromS3(ctx, c, bucket, cleaned, dc)
	require.NoError(t, err, "the dataset's own compacted version is read")
	assert.Equal(t, victim, NewObjectKeys(own, cleaned).Key(fileNamed(t, own, "data.bin").S3Key))

	planted := "20261208-00000000000000a7"
	plantedAtTypedPrefix(t, c, bucket, typed, planted, d1, victim)
	m, err := DownloadFromS3(ctx, c, bucket, typed, planted)
	assert.Nil(t, m)
	require.Error(t, err)
	assert.True(t, floor.Refused(err), "%v", err)
	assert.Contains(t, err.Error(), `prefix "x//y" is not its canonical spelling "x/y"`)
}
