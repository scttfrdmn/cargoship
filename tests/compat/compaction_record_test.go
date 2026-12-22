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
	const prefix = "compacted"
	src := filepath.Join(s.work, "compaction-src")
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
	var newest, dataset string
	for id := range ids {
		m := manifestJSON(t, s.data, prefix+"/uploads/"+id+"/manifest.json.gz")
		if m["previous_manifest_id"] != nil && m["previous_manifest_id"] != "" {
			newest = id
		}
		if d, _ := m["dataset_id"].(string); d != "" {
			dataset = d
		}
	}
	require.NotEmpty(t, newest, "the second version builds on the first")
	require.NotEmpty(t, dataset)

	s.run(t, currentBin, "dataset", "prune", dest, "--dataset-id", dataset, "--keep-last", "1", "--force", "--region", "us-east-1")
	m := manifestJSON(t, s.data, prefix+"/uploads/"+newest+"/manifest.json.gz")
	require.Contains(t, m, "compaction", "this build's compaction records itself")
	assert.Empty(t, m["previous_manifest_id"], "it is self-contained")

	url := dest + "/uploads/" + newest
	out := s.run(t, old, "verify", url, "--deep", "--region", "us-east-1")
	assert.NotContains(t, out, "CORRUPTED", "%s's verify --deep", binName(old))
	to := filepath.Join(s.work, "restored")
	s.run(t, old, "restore", url, to, "--all", "--region", "us-east-1")
	for name, body := range want {
		var got []byte
		err := filepath.Walk(to, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && filepath.Base(p) == name {
				got, err = os.ReadFile(p)
			}
			return err
		})
		require.NoError(t, err)
		assert.True(t, bytes.Equal(body, got), "%s's restore restores %s", binName(old), name)
	}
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
