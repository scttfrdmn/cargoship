//go:build integration

package manifest

import (
	"bytes"
	"context"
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

// chainFetchFrom reads each version from bucket under prefix, as the readers
// do.
func chainFetchFrom(c *s3.Client, bucket, prefix string) ChainFetcher {
	return func(ctx context.Context, id string) (*Manifest, error) {
		return DownloadFromS3(ctx, c, bucket, prefix, id)
	}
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

// TestCompactedVersion_ReadsItsRootsFilesWhereTheRootStoredThem pins #2689.
// A direct upload before #2052 to s3://b/x//y stored each file under the
// prefix as path.Join cleaned it, x/y/uploads/<id>/files/…, and recorded
// that key. #2088 (v0.52.0) reads such a key only for the manifest's own
// upload ID, and a prune before v0.52.0 compacted a later version by merging
// the root's entries into it, keys and all: so the compacted version, and
// every version built on it, read the root's files under x//y, where nothing
// was stored, and couldn't be restored. v0.51.1 itself couldn't restore any
// of it either: it scoped every such key under the prefix again.
//
// The compacted version records the root as its dataset, and the cleaned
// prefix holds no upload's manifest, so no dataset stored there can own the
// key: the root's file is read where the root stored it, through the
// compacted version and through the head built on it.
func TestCompactedVersion_ReadsItsRootsFilesWhereTheRootStoredThem(t *testing.T) {
	bucket, c, fx := replayCleanedCompacted(t)
	ctx := context.Background()
	root, compacted, head := fx.UploadIDs[0], fx.UploadIDs[1], fx.UploadIDs[2]
	want := fx.CleanedKeyPrefix + "uploads/" + root + "/files/data.bin"
	require.True(t, headsAt(t, c, bucket, want), "the fixture stores the root's data.bin at %s", want)

	m2, err := DownloadFromS3(ctx, c, bucket, fx.Prefix, compacted)
	require.NoError(t, err)
	require.Equal(t, root, m2.DatasetID)
	k2 := NewObjectKeys(m2, fx.Prefix)
	got := k2.Key(fileNamed(t, m2, "data.bin").S3Key)
	assert.Equal(t, want, got, "the compacted version reads the root's file where the root stored it")
	assert.True(t, k2.InCleanedPrefix(got), "and it is outside the prefix the manifest is read from")

	m3, err := DownloadFromS3(ctx, c, bucket, fx.Prefix, head)
	require.NoError(t, err)
	chain, err := ResolveChain(ctx, m3, chainFetchFrom(c, bucket, fx.Prefix))
	require.NoError(t, err)
	merged := MergeChain(chain)
	k3 := NewObjectKeys(merged, fx.Prefix)
	for _, name := range []string{"data.bin", "notes.txt", "more.txt"} {
		key := k3.Key(fileNamed(t, merged, name).S3Key)
		assert.True(t, headsAt(t, c, bucket, key), "the head reads %s at %s, where nothing is stored", name, key)
	}
	// A compaction of the head can record the root's key, which it reads by
	// the same root. The compacted version's own notes.txt it can't, as
	// #2088 review Q3 has it.
	assert.Equal(t, []string{fileNamed(t, merged, "notes.txt").Path}, UnrecordableCleanedKeys(merged))
}

// plantedAtTypedPrefix stores, at prefix as typed, the manifest of a direct
// version id that a prune compacted, of the dataset whose root is root, with
// one file recorded at key, and returns it.
func plantedAtTypedPrefix(t *testing.T, c *s3.Client, bucket, prefix, id, root, key string) *Manifest {
	t.Helper()
	b, err := NewBuilder(id, "/src", bucket, prefix, "us-east-1")
	require.NoError(t, err)
	now := time.Now()
	b.AddFile(FileEntry{Path: "/src/data.bin", Size: 5, ModTime: now})
	b.RecordDirect("/src/data.bin", DirectFileRecord{S3Key: key, Size: 5, ModTime: now, Mode: 0o600})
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
// dataset whose root is d1, with d1's file recorded at its key. The cleaned
// prefix holds the manifest of an upload of that dataset, so the key is read
// as every other key of the planted manifest is, under x//y, where nothing
// is stored: it can't be restored, verified or deleted through it.
func TestCompactedVersion_APlantedManifestCantReadAnotherDatasetsPrunedFiles(t *testing.T) {
	bucket, c := newPrefixKeysBucket(t)
	ctx := context.Background()
	const typed, cleaned = "x//y", "x/y"
	d1, dc := "20261208-00000000000000d1", "20261208-00000000000000dc"
	victim := cleaned + "/uploads/" + d1 + "/files/data.bin"
	putTestObject(t, c, bucket, victim, []byte("owned"))
	plantedAtTypedPrefix(t, c, bucket, cleaned, dc, d1, victim) // the dataset's own compacted version

	planted := "20261208-00000000000000a7"
	plantedAtTypedPrefix(t, c, bucket, typed, planted, d1, victim)
	m, err := DownloadFromS3(ctx, c, bucket, typed, planted)
	require.NoError(t, err)
	k := NewObjectKeys(m, typed)
	got := k.Key(fileNamed(t, m, "data.bin").S3Key)
	assert.NotEqual(t, victim, got, "the planted manifest reads the file of the dataset at %s", cleaned)
	assert.False(t, k.InCleanedPrefix(got), "and delete, prune and lifecycle may act on it")
	assert.False(t, headsAt(t, c, bucket, got), "nothing is stored at %s", got)
}
