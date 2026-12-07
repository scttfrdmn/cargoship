//go:build integration

package cmd

import (
	"bytes"
	"context"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// syncedPaths resolves m's chain and returns its files' paths relative to
// the source, in slash form, sorted.
func syncedPaths(t *testing.T, e *uploadEmulator, prefix string, m *manifest.Manifest) []string {
	t.Helper()
	eff, err := manifest.ResolveEffective(context.Background(), m, func(ctx context.Context, id string) (*manifest.Manifest, error) {
		return manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	})
	require.NoError(t, err)
	paths := make([]string, 0, len(eff.Files))
	for _, f := range eff.Files {
		rel, err := filepath.Rel(m.SourcePath, f.Path)
		require.NoError(t, err)
		paths = append(paths, filepath.ToSlash(rel))
	}
	sort.Strings(paths)
	return paths
}

// shellWords splits s as a POSIX shell splits words that are bare or
// single-quoted, as fleetForceSyncCommand writes them.
func shellWords(t *testing.T, s string) []string {
	t.Helper()
	var words []string
	var cur strings.Builder
	quoted, word := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quoted && c == '\'':
			quoted = false
		case quoted:
			cur.WriteByte(c)
		case c == '\'':
			quoted, word = true, true
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			word = true
		case c == ' ':
			if word {
				words = append(words, cur.String())
				cur.Reset()
				word = false
			}
		default:
			cur.WriteByte(c)
			word = true
		}
	}
	require.False(t, quoted, "an unterminated quote in %q", s)
	if word {
		words = append(words, cur.String())
	}
	return words
}

// namedSync returns the arguments of the `cargoship sync` a refusal tells
// the operator to run in the agent's container.
func namedSync(t *testing.T, err error) []string {
	t.Helper()
	require.Error(t, err)
	const lead = "`docker compose exec ghostship cargoship sync "
	_, rest, ok := strings.Cut(err.Error(), lead)
	require.True(t, ok, "the refusal names no %s…`: %v", lead, err)
	cmdline, _, ok := strings.Cut(rest, "`")
	require.True(t, ok, "the command isn't closed: %v", err)
	return shellWords(t, cmdline)
}

// TestSync_ExcludeLeavesPathsOut pins #1784's `sync --exclude`: the patterns
// of a watch path's exclude_patterns, for the full version a fleet refusal
// names. They apply to the scan and to the upload, a first sync and a
// --force one alike, so an excluded file is neither stored nor a change. A
// malformed pattern is a usage error.
func TestSync_ExcludeLeavesPathsOut(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 1784 a\n", "sub/c.txt": "cargoship-test 1784 c\n", "b.tmp": "cargoship-test 1784 b\n",
		"scratch/x.txt": "cargoship-test 1784 x\n", "sub/scratch/y.txt": "cargoship-test 1784 y\n",
	})
	const prefix = "exclude1784"
	excl := []string{"--exclude", "*.tmp", "--exclude", "scratch/"}
	kept := []string{"a.txt", "sub/c.txt"}

	require.NoError(t, e.sync(t, src, prefix, excl...))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	assert.Equal(t, kept, syncedPaths(t, e, prefix, vs[0]), "a first sync leaves the excluded paths out")

	touchFile(t, src, "b.tmp", "cargoship-test 1784 b, v2\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, excl...))
	assert.Len(t, deletionTestVersions(t, e, prefix), 1, "a change to an excluded file is no change")

	touchFile(t, src, "a.txt", "cargoship-test 1784 a, v2\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, append(excl, "--force")...))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	assert.Equal(t, manifest.SyncTypeFull, vs[1].SyncType)
	assert.Equal(t, kept, syncedPaths(t, e, prefix, vs[1]), "so does a --force one")

	err := e.sync(t, src, prefix, "--exclude", "[")
	t.Log(err)
	require.ErrorIs(t, err, ErrUsage)
	assert.ErrorContains(t, err, `--exclude "["`)
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "nothing is synced")
}

// TestRunOneSync_TheSyncARefusalNamesKeepsTheWatchPath pins #1784 end to
// end: the `cargoship sync --force` a cycle's refusal names (#1629, a
// manifest the guard refuses) runs as given, uploads the cycle's source
// without what its exclude patterns keep out and under its key, and the
// next cycle builds on it. The bare `cargoship sync --force` it named before
// backed up the excluded files, with no key.
func TestRunOneSync_TheSyncARefusalNamesKeepsTheWatchPath(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	k := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1784 a\n", "b.txt": "cargoship-test 1784 b\n",
		"c.tmp": "cargoship-test 1784 c\n", "scratch/x.txt": "cargoship-test 1784 x\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	p.enc = syncEncryption{kmsKeyID: k, kmsClient: e.kms}
	p.excludePatterns = []string{"scratch", "*.tmp"}
	p.projectID = p.writerID

	_, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 1784 a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceS3, res.DeltaSource)
	e.reputWithoutSSE(t, manifest.UploadKey(p.prefix, res.Result.UploadID, manifest.ManifestFileNameGZ))
	touchFile(t, src, "b.txt", "cargoship-test 1784 b, v3\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	t.Log(err)
	require.ErrorIs(t, err, manifest.ErrManifestDowngrade)

	var out bytes.Buffer
	c := NewSyncCmd()
	c.SetArgs(append(namedSync(t, err), "--quiet"))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), "the named sync runs as given: %s", out.String())

	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	forced := vs[2]
	assert.Equal(t, manifest.SyncTypeFull, forced.SyncType)
	assert.Equal(t, []string{"a.txt", "b.txt"}, syncedPaths(t, e, p.prefix, forced), "it keeps the watch path's excludes")
	if assert.NotNil(t, forced.Encryption, "it keeps the watch path's encryption") {
		assert.Equal(t, k, forced.Encryption.DataKMSKeyID)
	}
	assert.Equal(t, p.writerID, forced.WriterID)

	touchFile(t, src, "a.txt", "cargoship-test 1784 a, v4\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err, "the next cycle builds on the full version")
	assert.Equal(t, deltaSourceS3, res.DeltaSource)
	assert.Equal(t, forced.UploadID, res.PrevUploadID)
}

// TestRunOneSync_TheSyncTheLostDataRefusalNamesRuns pins the #1828 review,
// end to end. A cycle that read S3 and found the version it builds on
// missing data objects of its own (#1638) named a bare `cargoship sync
// --force`, which backed up what the watch path's excludes keep out. It
// names the sync that keeps them, and the chunk-shaping flags ghostship run
// was started with, and that sync runs as given: its full version leaves the
// excluded paths out and is packed as the cycles are, and the next cycle
// builds on it.
func TestRunOneSync_TheSyncTheLostDataRefusalNamesRuns(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1828 a\n", "b.txt": "cargoship-test 1828 b\n",
		"c.tmp": "cargoship-test 1828 c\n", "scratch/x.txt": "cargoship-test 1828 x\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	p.manifestCache = nil
	p.excludePatterns = []string{"scratch", "*.tmp"}
	p.shardCount, p.compressionLevel = 3, 5
	p.chunkFlags = []string{"--compression-level", "--shard-count"} // as ghostship run sets them

	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := first.Result.UploadID
	dropUploadData(t, e, p.prefix, v1)
	touchFile(t, src, "a.txt", "cargoship-test 1828 a, v2\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	t.Log(err)
	var lost *parentDataLostError
	require.ErrorAs(t, err, &lost)

	var out bytes.Buffer
	c := NewSyncCmd()
	c.SetArgs(append(namedSync(t, err), "--quiet"))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), "the named sync runs as given: %s", out.String())

	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	forced := vs[1]
	assert.Equal(t, manifest.SyncTypeFull, forced.SyncType)
	assert.Equal(t, []string{"a.txt", "b.txt"}, syncedPaths(t, e, p.prefix, forced), "it keeps the watch path's excludes")
	assert.Positive(t, forced.TotalChunks, "packed into chunks, as the cycles are")
	assert.Equal(t, 3, forced.ShardCount, "with the cycles' --shard-count")
	assert.Equal(t, p.writerID, forced.WriterID)

	touchFile(t, src, "b.txt", "cargoship-test 1828 b, v3\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "the next cycle builds on the full version")
	assert.Equal(t, deltaSourceS3, res.DeltaSource)
	assert.Equal(t, forced.UploadID, res.PrevUploadID)
}
