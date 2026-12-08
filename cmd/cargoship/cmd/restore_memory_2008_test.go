package cmd

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// countingGets serves one object for every GetObject and counts them.
type countingGets struct {
	body []byte
	n    atomic.Int64
}

func (c *countingGets) GetObject(_ context.Context, _ *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	c.n.Add(1)
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(c.body)), ContentLength: aws.Int64(int64(len(c.body)))}, nil
}

// getsOfTwoCalls restores one direct object twice with the extractor make
// builds, and returns how many times it was read.
func getsOfTwoCalls(t *testing.T, make func(*manifest.Manifest, manifest.S3Downloader) *manifest.SelectiveExtractor) int64 {
	t.Helper()
	body := []byte("cargoship-test 2008 one call\n")
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-2008", Bucket: "b", SourcePath: "/src",
		Files: []manifest.FileEntry{{Path: "/src/a.txt", Size: int64(len(body)), ModTime: time.Now(), S3Key: "uploads/u-2008/files/a.txt"}}}
	store := &countingGets{body: body}
	se := make(m, store)
	for i := 0; i < 2; i++ {
		stats, err := se.BatchRestore(context.Background(), []string{"/src/a.txt"}, t.TempDir())
		require.NoError(t, err)
		require.Equal(t, int64(1), stats.Restored, "%v", stats.Errors)
	}
	return store.n.Load()
}

// TestOneCallExtractor_KeepsNoCache pins #2008 where the commands make their
// extractor. restore, download, browse and restore jobs download each make
// one restore call, which reads each object once; their 10 GB cache was
// never read, and held every object the call read until it ended. Two calls
// on oneCallExtractor's extractor read the object twice: nothing was kept.
func TestOneCallExtractor_KeepsNoCache(t *testing.T) {
	assert.Equal(t, int64(2), getsOfTwoCalls(t, oneCallExtractor),
		"the second call read the object again: the extractor kept nothing")
}

// TestShellExtractor_KeepsItsCache: shell's later command reads the object an
// earlier one kept, with --cache-gb's default, 0, too (#2008).
func TestShellExtractor_KeepsItsCache(t *testing.T) {
	for _, gb := range []int64{0, 1} {
		gets := getsOfTwoCalls(t, func(m *manifest.Manifest, s manifest.S3Downloader) *manifest.SelectiveExtractor {
			return shellExtractor(m, s, gb)
		})
		assert.Equal(t, int64(1), gets, "--cache-gb %d: the second command read the object again", gb)
	}
}

// TestCacheGB_DeprecatedWhereARestoreIsOneCall: --cache-gb still sizes
// shell's cache, whose later commands read what an earlier one kept. Where a
// restore is one call it has no effect now (#2008), so it is deprecated
// there and says so on stderr, rather than being taken and ignored.
func TestCacheGB_DeprecatedWhereARestoreIsOneCall(t *testing.T) {
	for _, path := range [][]string{{"restore"}, {"browse"}, {"restore", "jobs", "download"}} {
		t.Run(path[len(path)-1], func(t *testing.T) {
			// The missing arguments fail the command after its flags are parsed,
			// so nothing else runs.
			stdout, stderr, err := runRootSplit(t, append(append([]string(nil), path...), "--cache-gb", "5")...)
			require.Error(t, err)
			assert.Contains(t, stderr, "Flag --cache-gb has been deprecated, it has no effect: a restore reads each object it needs once")
			assert.NotContains(t, stdout, "deprecated")
		})
	}
	root := NewRootCmd(io.Discard)
	sh, _, err := root.Find([]string{"shell"})
	require.NoError(t, err)
	require.NotNil(t, sh.Flags().Lookup("cache-gb"))
	assert.Empty(t, sh.Flags().Lookup("cache-gb").Deprecated, "shell's --cache-gb sizes its cache")
}

// TestShellCacheBytes: shell's --cache-gb is its cache in GB, and 0 is the
// default 10 GB. An extractor made with 0 keeps no cache (#2008), so shell
// mustn't pass 0 through.
func TestShellCacheBytes(t *testing.T) {
	tests := []struct {
		gb   int64
		want int64
	}{
		{0, manifest.DefaultChunkCacheSize},
		{1, 1 << 30},
		{10, 10 << 30},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, shellCacheBytes(tt.gb), "--cache-gb %d", tt.gb)
	}
}
