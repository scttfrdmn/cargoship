//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// runStreams1854 runs c with args and returns what it wrote to stdout and to
// stderr, apart.
func runStreams1854(t *testing.T, c *cobra.Command, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	c.SetArgs(args)
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage = true
	err = c.Execute()
	return out.String(), errOut.String(), err
}

// mixTree1854 writes a two-file tree, which a writer stores direct.
func mixTree1854(t *testing.T) string {
	t.Helper()
	return writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 1854 mix warning a\n", "b.txt": "cargoship-test 1854 mix warning b\n",
	})
}

// mixChange1854 changes a.txt in src, for the next version.
func mixChange1854(t *testing.T, src string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1854 mix warning a, changed\n"), 0o600))
}

// TestWriters_AModeMixWarningPrintsUnderQuiet pins #1854's item 2: --quiet
// hid the warning that a version mixes its dataset's transfer modes, and
// `sync --quiet` is how a cron job runs. A dataset that --encrypt-manifest
// mixes can't be pruned from then on, so the warning prints on stderr under
// --quiet. upload's mix warnings (#1845 review) were hidden the same way, and
// print the same way now. The note that chunk-only flags wait for a full
// version changes nothing prune can do, so it stays a note --quiet hides.
func TestWriters_AModeMixWarningPrintsUnderQuiet(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	dest := func(prefix string) string { return "s3://" + e.bucket + "/" + prefix }

	t.Run("sync --encrypt-manifest on a direct dataset", func(t *testing.T) {
		const prefix = "mixwarn-sync-encrypt"
		src := mixTree1854(t)
		require.NoError(t, e.sync(t, src, prefix))
		ms := e.versionsUnder(t, prefix, 1)
		require.True(t, ms[0].IsDirectUpload(), "v1 must go direct")
		mixChange1854(t, src)
		stdout, stderr, err := runStreams1854(t, NewSyncCmd(), src, dest(prefix), "--region", testRegion,
			"--ignore-budget", "--quiet", "--kms-key-id", key, "--encrypt-manifest")
		require.NoError(t, err, stdout+stderr)
		assert.Contains(t, stderr, encryptManifestModeNotice(), "on stderr, under --quiet")
		assert.NotContains(t, stdout, encryptManifestModeNoticeText)
	})

	how := uploadFullVersionHow
	for _, tc := range []struct {
		name, prefix string
		v1, v2       []string
		want         string
	}{
		{"upload --encrypt-manifest on a direct dataset", "mixwarn-upload-encrypt", nil,
			[]string{"--kms-key-id", key, "--encrypt-manifest"}, encryptManifestModeNotice()},
		{"upload --direct-upload=false on a direct dataset", "mixwarn-upload-nodirect", nil,
			[]string{"--direct-upload=false"},
			incrementalModeMixNotice("--direct-upload=false", resume.TransferModeDirect, how)},
		{"upload --direct-upload-threshold-mb 0 on a direct dataset", "mixwarn-upload-threshold", nil,
			[]string{"--direct-upload-threshold-mb", "0"},
			incrementalModeMixNotice("--direct-upload-threshold-mb 0", resume.TransferModeDirect, how)},
		{"upload --force-direct-upload on a chunked dataset", "mixwarn-upload-force", []string{"--shard-count", "4"},
			[]string{"--force-direct-upload"},
			incrementalModeMixNotice("--force-direct-upload", resume.TransferModeChunked, how)},
		// #1889: the warning names the flag given.
		{"upload --direct-upload on a chunked dataset", "mixwarn-upload-direct", []string{"--shard-count", "4"},
			[]string{"--direct-upload"},
			incrementalModeMixNotice("--direct-upload", resume.TransferModeChunked, how)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := mixTree1854(t)
			_, err := e.upload(t, src, tc.prefix, tc.v1...)
			require.NoError(t, err)
			ms := e.versionsUnder(t, tc.prefix, 1)
			mixChange1854(t, src)
			stdout, stderr, err := runStreams1854(t, NewUploadCmd(), append([]string{src, dest(tc.prefix),
				"--region", testRegion, "--ignore-budget", "--quiet", "--incremental",
				"--prev-manifest", e.prevManifestFile(t, tc.prefix, ms[0].UploadID)}, tc.v2...)...)
			require.NoError(t, err, stdout+stderr)
			assert.Contains(t, stderr, tc.want, "on stderr, under --quiet")
			assert.True(t, strings.HasPrefix(tc.want, "⚠️  "), "a warning: %q", tc.want)
			assert.NotContains(t, stdout, "so from this version it mixes the two")
		})
	}

	t.Run("a chunk flag on a direct dataset stays a note", func(t *testing.T) {
		const prefix = "mixwarn-upload-note"
		src := mixTree1854(t)
		_, err := e.upload(t, src, prefix)
		require.NoError(t, err)
		ms := e.versionsUnder(t, prefix, 1)
		mixChange1854(t, src)
		stdout, stderr, err := runStreams1854(t, NewUploadCmd(), src, dest(prefix), "--region", testRegion,
			"--ignore-budget", "--quiet", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, ms[0].UploadID),
			"--shard-count", "4")
		require.NoError(t, err, stdout+stderr)
		assert.NotContains(t, stdout+stderr, chunkFlagDeferred, "--quiet hides a note")
	})
}

// ghostshipCycle1854 runs one `ghostship run --once` cycle of src to the
// dataset name, as writer w1, and returns what it logged.
func ghostshipCycle1854(t *testing.T, e *uploadEmulator, src, name string, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	c := NewGhostshipCmd()
	c.SetOut(&buf)
	c.SetErr(&buf)
	c.SilenceUsage = true
	c.SetArgs(append([]string{"run", src, "s3://" + e.bucket + "/" + name, "--writer-id", "w1", "--once",
		"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir()}, args...))
	err := c.Execute()
	return buf.String(), err
}

// logLine1854 returns the line of out that holds msg="msg", or "".
func logLine1854(out, msg string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "msg="+strconv.Quote(msg)) {
			return l
		}
	}
	return ""
}

// encryptedManifestStored1854 reports whether an upload under prefix other
// than known has stored an encrypted manifest.
func encryptedManifestStored1854(t *testing.T, e *uploadEmulator, prefix string, known ...string) bool {
	t.Helper()
	for _, k := range e.keys(t, prefix) {
		if newUploadIn(prefix, k, known...) != "" && strings.HasSuffix(k, "/"+manifest.EncryptedManifestFileNameGZ) {
			return true
		}
	}
	return false
}

// refuseChunksProxy is a proxy in front of the emulator that answers each
// PUT of a chunk of an upload under prefix other than known with 403
// AccessDenied, so the run stores no version.
func refuseChunksProxy(t *testing.T, e *uploadEmulator, prefix string, known ...string) string {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+e.bucket), "/")
		if (r.Method == http.MethodPut || r.Method == http.MethodPost) && strings.Contains(key, "/shard-") &&
			newUploadIn(prefix, key, known...) != "" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>cargoship-test 1854: refused</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestGhostshipRun_AModeMixWarningIsAWarning pins #1854's item 1: a ghostship
// run cycle whose --encrypt-manifest packs an incremental of a direct dataset
// into chunks, so that the dataset mixes the two modes and prune refuses it
// from then on, logged that at INFO, as "chunk flags", and the heartbeat
// didn't carry it. It is a WARN now, and the source's heartbeat warning. It
// was logged only for a cycle that succeeded. A failed cycle records no
// version, so it mixes nothing, but one whose manifest may be stored (#1622)
// may have recorded it, and the next cycle then builds on that chunked
// version and says nothing. Such a cycle warns with its failure; a cycle that
// failed otherwise doesn't.
func TestGhostshipRun_AModeMixWarningIsAWarning(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	want := strings.TrimSpace(strings.TrimPrefix(encryptManifestModeNotice(), modeMixWarningPrefix))
	// v1 writes a direct version of a new dataset name; then the tree changes.
	v1 := func(t *testing.T, name string) (src, prefix, v1ID string) {
		t.Helper()
		src = mixTree1854(t)
		out, err := ghostshipCycle1854(t, e, src, name)
		require.NoError(t, err, out)
		prefix = pipeline.WriterPrefix(name, "w1")
		ms := e.versionsUnder(t, prefix, 1)
		require.True(t, ms[0].IsDirectUpload(), "v1 must go direct")
		mixChange1854(t, src)
		return src, prefix, ms[0].UploadID
	}
	heartbeat := func(t *testing.T, prefix string) fleet.SourceStatus {
		t.Helper()
		st, found, err := fleet.ReadWriterStatus(context.Background(), e.s3, e.bucket, prefix)
		require.NoError(t, err)
		require.True(t, found, "the cycle must write a heartbeat")
		require.Len(t, st.Sources, 1)
		return st.Sources[0]
	}

	t.Run("a cycle that stores its version", func(t *testing.T) {
		src, prefix, v1ID := v1(t, "mixwarn-ghostship")
		out, err := ghostshipCycle1854(t, e, src, "mixwarn-ghostship", "--kms-key-id", key, "--encrypt-manifest")
		require.NoError(t, err, out)
		require.True(t, encryptedManifestStored1854(t, e, prefix, v1ID), "v2 must be stored:\n%s", out)
		line := logLine1854(out, "transfer mode")
		require.NotEmpty(t, line, "the cycle must log the warning:\n%s", out)
		assert.Contains(t, line, "level=WARN")
		assert.Contains(t, line, "warning="+strconv.Quote(want))
		assert.Empty(t, logLine1854(out, "chunk flags"), "it is no note of chunk flags:\n%s", out)
		ss := heartbeat(t, prefix)
		assert.True(t, ss.OK)
		assert.Contains(t, ss.Warning, want, "the heartbeat must carry it")
	})

	t.Run("a cycle whose manifest may be stored", func(t *testing.T) {
		src, prefix, v1ID := v1(t, "mixwarn-ghostship-unconfirmed")
		lp := newLostManifestProxy(t, e, prefix, true, v1ID)
		t.Setenv("AWS_ENDPOINT_URL", lp.url)
		out, err := ghostshipCycle1854(t, e, src, "mixwarn-ghostship-unconfirmed", "--kms-key-id", key, "--encrypt-manifest")
		require.Error(t, err, out)
		_, puts, stored, reads := lp.counts()
		require.True(t, stored, "the proxy must have stored the new version's manifest:\n%s", out)
		require.Greater(t, puts, 1, "the SDK must have retried the write whose response was lost")
		require.Positive(t, reads, "the cycle must have tried to read its manifest back")
		require.Contains(t, out, "may or may not be stored")
		line := logLine1854(out, "transfer mode")
		require.NotEmpty(t, line, "the failed cycle must log the warning:\n%s", out)
		assert.Contains(t, line, "level=WARN")
		assert.Contains(t, line, "warning="+strconv.Quote(want))
		ss := heartbeat(t, prefix)
		assert.False(t, ss.OK)
		assert.Contains(t, ss.LastError, "may or may not be stored")
		assert.Equal(t, want, ss.Warning, "the heartbeat must carry it")
	})

	t.Run("a cycle that fails otherwise", func(t *testing.T) {
		src, prefix, v1ID := v1(t, "mixwarn-ghostship-failed")
		t.Setenv("AWS_ENDPOINT_URL", refuseChunksProxy(t, e, prefix, v1ID))
		out, err := ghostshipCycle1854(t, e, src, "mixwarn-ghostship-failed", "--kms-key-id", key, "--encrypt-manifest")
		require.Error(t, err, out)
		require.Contains(t, out, "sync completed with", "the pipeline must have run, and failed:\n%s", out)
		require.False(t, encryptedManifestStored1854(t, e, prefix, v1ID), "the cycle must record no version")
		assert.Empty(t, logLine1854(out, "transfer mode"), "a cycle that recorded no version mixes nothing:\n%s", out)
		ss := heartbeat(t, prefix)
		assert.False(t, ss.OK)
		assert.NotContains(t, ss.Warning, want)
	})
}

// TestRunOneSync_TheChunkFlagNoteNamesTheFullVersion pins #1854's item 1: an
// agent cycle on a dataset whose versions are direct objects keeps that, so
// its chunk-only flags apply from the next full version, and its note named
// no way to write one. A cycle that read S3 names fleetForceSync's
// `cargoship sync --force`, which takes the flags and continues the dataset:
// run as given, it writes a chunked full version there, and the next cycle
// builds on it. A cycle on its manifest cache names removing the entry,
// since a writer that can't read its manifests doesn't build on that sync
// (#1784): with the entry gone, the next cycle writes a chunked full
// version.
func TestRunOneSync_TheChunkFlagNoteNamesTheFullVersion(t *testing.T) {
	ctx := context.Background()
	// cycles returns the params of a writer of a new tree and the result of
	// its second cycle, with --shard-count 4 set after a first, direct one.
	cycles := func(t *testing.T, e *uploadEmulator, client func(*uploadEmulator) *s3.Client) (syncRunParams, *syncRunResult) {
		t.Helper()
		src := mixTree1854(t)
		p := fleetCycleParams(t, e, src, client(e))
		first, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.True(t, first.Result.Success)
		p.shardCount, p.chunkFlags = 4, []string{"--shard-count"} // as ghostship run sets them
		touchFile(t, src, "a.txt", "cargoship-test 1854 mix warning a, v2\n", time.Now().Add(-time.Hour))
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		return p, res
	}

	t.Run("a cycle that read S3", func(t *testing.T) {
		e := newUploadEmulator(t)
		p, res := cycles(t, e, func(e *uploadEmulator) *s3.Client { return e.s3 })
		p.manifestCache = nil
		require.Equal(t, deltaSourceS3, res.DeltaSource)
		assert.Contains(t, res.ModeNote, "--shard-count applies from the next full version; run `docker compose exec "+
			"ghostship cargoship sync --force ")
		assert.Contains(t, res.ModeNote, "to write it now")
		args := namedSync(t, errors.New(res.ModeNote))
		assert.Contains(t, strings.Join(args, " "), "--shard-count 4", "the sync takes the cycle's flags")

		var out bytes.Buffer
		c := NewSyncCmd()
		c.SetArgs(append(args, "--quiet"))
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage = true
		require.NoError(t, c.Execute(), "the named sync runs as given: %s", out.String())
		vs := deletionTestVersions(t, e, p.prefix)
		require.Len(t, vs, 3)
		forced := vs[2]
		assert.Equal(t, manifest.SyncTypeFull, forced.SyncType)
		assert.Positive(t, forced.TotalChunks, "the flags pack the full version into chunks")
		assert.Equal(t, vs[0].DatasetID, forced.DatasetID, "in the dataset")

		touchFile(t, p.sourcePath, "b.txt", "cargoship-test 1854 mix warning b, v4\n", time.Now().Add(-time.Hour))
		next, err := runOneSync(ctx, p)
		require.NoError(t, err)
		assert.Equal(t, forced.UploadID, next.PrevUploadID, "the next cycle builds on the full version")
		assert.Empty(t, next.ModeNote, "the dataset's mode is now chunks, so the flags apply")
	})

	t.Run("a cycle on its manifest cache", func(t *testing.T) {
		e := newUploadEmulator(t)
		p, res := cycles(t, e, func(e *uploadEmulator) *s3.Client { return fleetRoleS3(e.s3, "writers/w1", nil) })
		require.Equal(t, deltaSourceCache, res.DeltaSource)
		entry := p.manifestCache.EntryPath(cacheKeyFor(p))
		assert.Contains(t, res.ModeNote, "--shard-count applies from the next full version; to write it, remove this "+
			"source's manifest cache entry, "+cacheEntryRemoval(agentPath(entry)))
		assert.Contains(t, res.ModeNote, "A `cargoship sync --force` doesn't make this writer's cycles build on one")
		assert.NotContains(t, res.ModeNote, "end the refusals")

		require.NoError(t, os.Remove(entry))
		touchFile(t, p.sourcePath, "b.txt", "cargoship-test 1854 mix warning b, v3\n", time.Now().Add(-time.Hour))
		next, err := runOneSync(ctx, p)
		require.NoError(t, err)
		assert.Equal(t, manifest.SyncTypeFull, next.SyncType, "with the entry gone, the cycle writes a full version")
		assert.Positive(t, next.Result.TotalChunks, "packed into chunks by the flags")
	})
}

// cacheEntryRemoval is how removeCacheEntryFor names the removal of the
// manifest cache entry at path on the platform the test runs on (#2046):
// through compose, quoted for a POSIX shell, or, on Windows, where the
// agent runs without compose, in PowerShell.
func cacheEntryRemoval(path string) string {
	if runtime.GOOS == "windows" {
		return "with " + removalCommand(path) + " in PowerShell"
	}
	return "with " + removalCommand(path)
}
