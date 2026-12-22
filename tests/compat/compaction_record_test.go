//go:build compat

package compat

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// compactionRelease is the release the lane reads a compaction of this build
// with: the last before a compaction records itself in its manifest (the
// review of #2665, round 6, finding 1).
const compactionRelease = "v0.54.0"

// TestOldBinaryReadsACompactionThatRecordsItself: since v0.55.0 the manifest
// a dataset prune compacts records that it is a compaction (`compaction`),
// an additive field the format doesn't require. The last release before it
// reads such a manifest: its verify --deep passes, and its restore restores
// the version's files.
func TestOldBinaryReadsACompactionThatRecordsItself(t *testing.T) {
	old := releasedBinary(t, compactionRelease)
	s := newBudgetStore(t, "s3")
	c := compactWithThisBuild(t, s, "compacted", nil)
	require.Contains(t, c.manifest, "compaction", "this build's compaction records itself")
	c.readWith(t, s, old)
}

// TestOldBinaryReadsACompactionThatKeepsUnstoredFiles: since v0.55.0 a
// compaction keeps, apart from its files (`unstored_files`), each entry with
// no stored copy, as a version before v0.42.0 may record a failed upload's
// (#902), that the rule for a file renamed only in case still counts (#2728
// review round 7, #2747). The field is additive and not required, and the
// files are as a compaction before it stored them, so the last release before
// it reads such a manifest as it reads its own compaction: its verify --deep
// passes, its list doesn't name the entry, and its restore restores the
// version's files and nothing else.
func TestOldBinaryReadsACompactionThatKeepsUnstoredFiles(t *testing.T) {
	old := releasedBinary(t, compactionRelease)
	s := newBudgetStore(t, "s3")
	c := compactWithThisBuild(t, s, "compacted-unstored", recordUnstored(t, s))
	kept, _ := c.manifest["unstored_files"].([]any)
	require.Len(t, kept, 1, "this build's compaction keeps the entry apart from its files")
	for _, f := range c.manifest["files"].([]any) {
		assert.NotEqual(t, "c.dat", filepath.Base(f.(map[string]any)["path"].(string)), "and not among them")
	}
	out := s.run(t, old, "list", c.url, "--region", "us-east-1")
	assert.NotContains(t, out, "c.dat", "%s's list", binName(old))
	c.readWith(t, s, old)
}

// recordUnstored has the manifest object at a key in s's data bucket record
// c.dat beside its files, never stored, as a failed run before v0.42.0
// recorded such an entry (#902).
func recordUnstored(t *testing.T, s *budgetStore) func(key string) {
	return func(key string) {
		t.Helper()
		m := manifestJSON(t, s.data, key)
		files, _ := m["files"].([]any)
		require.NotEmpty(t, files)
		first, _ := files[0].(map[string]any)
		entry := map[string]any{}
		for k, v := range first {
			entry[k] = v
		}
		p, _ := entry["path"].(string)
		entry["path"], entry["s3_key"], entry["checksum"] = filepath.Join(filepath.Dir(p), "c.dat"), "", ""
		m["files"] = append(files, entry)
		m["total_files"] = m["total_files"].(float64) + 1
		m["total_bytes"] = m["total_bytes"].(float64) + entry["size"].(float64)
		putManifestJSON(t, s.data, key, m)
	}
}

// compacted is a dataset of two versions a prune of this build compacted
// into its newest (compactWithThisBuild).
type compacted struct {
	url      string            // the newest version's
	manifest map[string]any    // its manifest
	want     map[string][]byte // the files the source holds, by name
}

// compactWithThisBuild syncs two versions of a source of two files to prefix
// in s's data bucket with this build, the second changing f000.dat, has
// edit, when not nil, change the first version's manifest object (by key),
// and prunes the dataset to its newest version with this build, which
// compacts it.
func compactWithThisBuild(t *testing.T, s *budgetStore, prefix string, edit func(key string)) compacted {
	t.Helper()
	src := filepath.Join(s.work, prefix+"-src")
	require.NoError(t, os.MkdirAll(src, 0o755))
	want := map[string][]byte{}
	write := func(name string) {
		b := make([]byte, 16<<10)
		_, err := rand.Read(b)
		require.NoError(t, err)
		want[name] = b
		require.NoError(t, os.WriteFile(filepath.Join(src, name), b, 0o600))
	}
	write("f000.dat")
	write("f001.dat")
	dest := "s3://" + s.data + "/" + prefix
	sync := func() {
		s.run(t, currentBin, "sync", src, dest, "--region", "us-east-1", "--shard-count", "2")
	}
	sync()
	time.Sleep(1100 * time.Millisecond) // a later mtime, and a later upload ID
	write("f000.dat")
	sync()

	ids := map[string]bool{}
	for _, k := range s.dataKeys(t) {
		if rest, ok := strings.CutPrefix(k, prefix+"/uploads/"); ok {
			id, _, _ := strings.Cut(rest, "/")
			ids[id] = true
		}
	}
	require.Len(t, ids, 2, "two versions")
	var newest, oldest, dataset string
	for id := range ids {
		m := manifestJSON(t, s.data, prefix+"/uploads/"+id+"/manifest.json.gz")
		if m["previous_manifest_id"] != nil && m["previous_manifest_id"] != "" {
			newest = id
		} else {
			oldest = id
		}
		if d, _ := m["dataset_id"].(string); d != "" {
			dataset = d
		}
	}
	require.NotEmpty(t, newest, "the second version builds on the first")
	require.NotEmpty(t, oldest)
	require.NotEmpty(t, dataset)
	if edit != nil {
		edit(prefix + "/uploads/" + oldest + "/manifest.json.gz")
	}

	s.run(t, currentBin, "dataset", "prune", dest, "--dataset-id", dataset, "--keep-last", "1", "--force", "--region", "us-east-1")
	m := manifestJSON(t, s.data, prefix+"/uploads/"+newest+"/manifest.json.gz")
	assert.Empty(t, m["previous_manifest_id"], "it is self-contained")
	return compacted{url: dest + "/uploads/" + newest, manifest: m, want: want}
}

// readWith checks that old's verify --deep of c passes, and that its restore
// restores c's files, and no c.dat, which no version stored.
func (c compacted) readWith(t *testing.T, s *budgetStore, old string) {
	t.Helper()
	out := s.run(t, old, "verify", c.url, "--deep", "--region", "us-east-1")
	assert.NotContains(t, out, "CORRUPTED", "%s's verify --deep", binName(old))
	to := filepath.Join(s.work, "restored-"+filepath.Base(c.url))
	s.run(t, old, "restore", c.url, to, "--all", "--region", "us-east-1")
	got := map[string][]byte{}
	require.NoError(t, filepath.Walk(to, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			got[filepath.Base(p)], err = os.ReadFile(p)
		}
		return err
	}))
	assert.NotContains(t, got, "c.dat", "%s's restore restores no file a version never stored: %v", binName(old),
		slices.Sorted(maps.Keys(got)))
	for name, body := range c.want {
		assert.True(t, bytes.Equal(body, got[name]), "%s's restore restores %s", binName(old), name)
	}
}

// putManifestJSON stores m, gzipped JSON, as the manifest at key in bucket.
func putManifestJSON(t *testing.T, bucket, key string, m map[string]any) {
	t.Helper()
	data, err := json.Marshal(m)
	require.NoError(t, err)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err = zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	_, err = s3Client().PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key),
		Body: bytes.NewReader(buf.Bytes())})
	require.NoError(t, err, "put %s", key)
}

// manifestJSON is the manifest stored at key in bucket, decoded as JSON.
func manifestJSON(t *testing.T, bucket, key string) map[string]any {
	t.Helper()
	got, err := s3Client().GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err, "get %s", key)
	defer func() { _ = got.Body.Close() }()
	zr, err := gzip.NewReader(got.Body)
	require.NoError(t, err, fmt.Sprintf("%s is gzipped", key))
	data, err := io.ReadAll(zr)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(data, &m))
	return m
}
