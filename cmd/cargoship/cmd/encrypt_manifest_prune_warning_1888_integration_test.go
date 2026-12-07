//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// encryptPruneText1888 is the warning a version that gives its dataset an
// encrypted manifest prints, without its ⚠️ prefix.
const encryptPruneText1888 = "--encrypt-manifest gives this dataset a version with an encrypted manifest, and " +
	"`dataset prune` refuses a dataset that holds one, whatever it would keep, so from this version on this " +
	"dataset can't be pruned"

// pruneTree1888 writes a three-file tree, which a writer stores direct.
func pruneTree1888(t *testing.T) string {
	t.Helper()
	return writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 1888 a\n", "b.txt": "cargoship-test 1888 b\n", "c.txt": "cargoship-test 1888 c\n",
	})
}

// change1888 changes a.txt in src, for the next version.
func change1888(t *testing.T, src string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1888 a, changed\n"), 0o600))
}

// versions1888 counts the final manifests under prefix, encrypted or not.
func versions1888(t *testing.T, e *uploadEmulator, prefix string) int {
	t.Helper()
	n := 0
	for _, k := range e.keys(t, prefix) {
		if strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ) || strings.HasSuffix(k, "/"+manifest.EncryptedManifestFileNameGZ) {
			n++
		}
	}
	return n
}

// TestWriters_AVersionThatEncryptsItsDatasetsManifestWarns pins #1888.
// `dataset prune` refuses a dataset that holds a version with an encrypted
// manifest, but a writer warned of that only when --encrypt-manifest packed an
// incremental of a direct dataset into chunks, and only on some paths:
//
//   - P1: with --direct-upload=false or --direct-upload-threshold-mb 0 as well,
//     upload printed only incrementalModeMixNotice, whose advice to prune to a
//     full version prune refuses.
//   - P2: the first encrypted manifest of a chunked dataset, by upload
//     --incremental or sync, and a deletion-only sync on a direct dataset,
//     printed nothing. So did a --force full version, which stays in the
//     dataset (#1454).
//
// Each now warns on stderr under --quiet. A version of a dataset whose
// versions already have one, and a first version, which starts a dataset,
// don't.
func TestWriters_AVersionThatEncryptsItsDatasetsManifestWarns(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	dest := func(prefix string) string { return "s3://" + e.bucket + "/" + prefix }
	encrypt := []string{"--kms-key-id", key, "--encrypt-manifest"}
	prune := modeMixWarningPrefix + encryptPruneText1888 + "\n"

	for _, tc := range []struct {
		name, prefix string
		v1, v2       []string
		want         string
	}{
		{"upload --direct-upload=false --encrypt-manifest on a direct dataset", "encprune-upload-nodirect", nil,
			append([]string{"--direct-upload=false"}, encrypt...), encryptManifestModeNotice()},
		{"upload --direct-upload-threshold-mb 0 --encrypt-manifest on a direct dataset", "encprune-upload-threshold", nil,
			append([]string{"--direct-upload-threshold-mb", "0"}, encrypt...), encryptManifestModeNotice()},
		{"upload --encrypt-manifest on a chunked dataset", "encprune-upload-chunked", []string{"--shard-count", "4"},
			encrypt, prune},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := pruneTree1888(t)
			_, err := e.upload(t, src, tc.prefix, tc.v1...)
			require.NoError(t, err)
			ms := e.versionsUnder(t, tc.prefix, 1)
			change1888(t, src)
			stdout, stderr, err := runStreams1854(t, NewUploadCmd(), append([]string{src, dest(tc.prefix),
				"--region", testRegion, "--ignore-budget", "--quiet", "--incremental",
				"--prev-manifest", e.prevManifestFile(t, tc.prefix, ms[0].UploadID)}, tc.v2...)...)
			require.NoError(t, err, stdout+stderr)
			assert.Contains(t, stderr, tc.want, "on stderr, under --quiet")
			assert.NotContains(t, stdout+stderr, "Prune with a --keep-last", "prune refuses the dataset, whatever it keeps")
			assert.Equal(t, 1, strings.Count(stderr, "dataset can't be pruned"), "one warning: %s", stderr)
		})
	}

	for _, tc := range []struct {
		name, prefix string
		v1           []string
		next         func(t *testing.T, src string)
		v2           []string
		want         string // "" for no warning
	}{
		{name: "sync --encrypt-manifest on a chunked dataset", prefix: "encprune-sync-chunked",
			v1: []string{"--shard-count", "4"}, next: change1888, v2: encrypt, want: prune},
		{name: "a deletion-only sync --encrypt-manifest on a direct dataset", prefix: "encprune-sync-deletion",
			v1:   []string{"--track-deletes"},
			next: func(t *testing.T, src string) { require.NoError(t, os.Remove(filepath.Join(src, "c.txt"))) },
			v2:   append([]string{"--track-deletes"}, encrypt...), want: prune},
		{name: "sync --force --encrypt-manifest of a dataset", prefix: "encprune-sync-force",
			next: func(*testing.T, string) {}, v2: append([]string{"--force"}, encrypt...), want: prune},
		{name: "sync --encrypt-manifest on a dataset already encrypted", prefix: "encprune-sync-encrypted",
			v1: append([]string{"--shard-count", "4"}, encrypt...), next: change1888, v2: encrypt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := pruneTree1888(t)
			require.NoError(t, e.sync(t, src, tc.prefix, tc.v1...))
			tc.next(t, src)
			stdout, stderr, err := runStreams1854(t, NewSyncCmd(), append([]string{src, dest(tc.prefix),
				"--region", testRegion, "--ignore-budget", "--quiet"}, tc.v2...)...)
			require.NoError(t, err, stdout+stderr)
			require.Equal(t, 2, versions1888(t, e, tc.prefix), "the sync writes a version: %s", stdout+stderr)
			if tc.want == "" {
				assert.NotContains(t, stdout+stderr, "dataset can't be pruned", "its dataset couldn't be pruned before it")
				return
			}
			assert.Contains(t, stderr, tc.want, "on stderr, under --quiet")
			assert.Equal(t, 1, strings.Count(stderr, "dataset can't be pruned"), "one warning: %s", stderr)
		})
	}

	t.Run("a first sync --encrypt-manifest starts a dataset", func(t *testing.T) {
		const prefix = "encprune-sync-first"
		src := pruneTree1888(t)
		stdout, stderr, err := runStreams1854(t, NewSyncCmd(), append([]string{src, dest(prefix),
			"--region", testRegion, "--ignore-budget", "--quiet"}, encrypt...)...)
		require.NoError(t, err, stdout+stderr)
		assert.NotContains(t, stdout+stderr, "dataset can't be pruned")
	})

	// Review round 2: --force is the way past refuseEncryptionDowngrade, and
	// its plaintext full version continues the dataset (#1454), which still
	// holds the encrypted version, so prune still refuses it. It said nothing.
	for _, tc := range []struct {
		name, prefix string
		v1           []string
		warns        bool
	}{
		{"sync --force without --encrypt-manifest of an encrypted dataset", "encprune-force-plain", encrypt, true},
		{"sync --force of a plaintext dataset", "encprune-force-plaintext", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := pruneTree1888(t)
			require.NoError(t, e.sync(t, src, tc.prefix, tc.v1...))
			var v1 string
			for _, k := range e.keys(t, tc.prefix) {
				if rest, ok := strings.CutPrefix(k, tc.prefix+"/uploads/"); ok { // v1 is the only upload
					v1, _, _ = strings.Cut(rest, "/")
				}
			}
			require.NotEmpty(t, v1)
			stdout, stderr, err := runStreams1854(t, NewSyncCmd(), src, dest(tc.prefix), "--region", testRegion,
				"--ignore-budget", "--quiet", "--force")
			require.NoError(t, err, stdout+stderr)
			require.Equal(t, 2, versions1888(t, e, tc.prefix), "the sync writes a version: %s", stdout+stderr)
			if !tc.warns {
				assert.NotContains(t, stdout+stderr, "encrypted manifest")
				return
			}
			assert.Contains(t, stderr, modeMixWarningPrefix+"this full version has a plaintext manifest, but the dataset "+
				"it continues still holds 1 version(s) with an encrypted manifest (upload "+v1+"), so `dataset prune` "+
				"refuses the dataset until you `cargoship delete` them", "on stderr, under --quiet")
			assert.NotContains(t, stdout, "encrypted manifest")
		})
	}
}

// TestRunOneSync_AVersionThatEncryptsItsDatasetsManifestWarns is #1888 for
// a ghostship run cycle: the first encrypted manifest of a chunked dataset,
// and a deletion-only cycle's on a direct one, warned of nothing. Each is the
// cycle's ModeWarning now, which the agent logs at WARN and puts in its
// heartbeat (#1854).
func TestRunOneSync_AVersionThatEncryptsItsDatasetsManifestWarns(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	key := e.newKey(t)
	enc := syncEncryption{kmsKeyID: key, encryptManifest: true, kmsClient: e.kms}

	// Review round 2: a cycle whose version is a full version that continues
	// the dataset (#1454), as after an expired entry that couldn't be
	// re-validated (#1757), builds on no version, so it is judged against
	// the dataset it continues (prev.identity).
	t.Run("a cycle's full version that continues the dataset", func(t *testing.T) {
		e := newUploadEmulator(t)
		p, _, _ := expiredWriter(t, e)
		v := deletionTestVersions(t, e, p.prefix)
		expireToAFullVersion(t, e, p)
		p.enc = syncEncryption{kmsKeyID: e.newKey(t), encryptManifest: true, kmsClient: e.kms}
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.NotNil(t, res.Result)
		require.True(t, res.Result.Success)
		require.Equal(t, manifest.SyncTypeFull, res.SyncType)
		m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, p.prefix, res.Result.UploadID)
		require.NoError(t, err)
		dataset, err := manifest.DatasetIDOf(ctx, v[0], nil)
		require.NoError(t, err)
		require.Equal(t, dataset, m.DatasetID, "the full version continues the dataset")
		assert.Equal(t, encryptPruneText1888, res.ModeWarning)
	})

	t.Run("a cycle of a chunked dataset", func(t *testing.T) {
		src := pruneTree1888(t)
		p := fleetCycleParams(t, e, src, e.s3)
		p.prefix = "encprune-cycle-chunked/writers/w1"
		p.shardCount, p.chunkFlags = 4, []string{"--shard-count"} // as ghostship run sets them
		first, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.True(t, first.Result.Success)
		require.Positive(t, e.versionsUnder(t, p.prefix, 1)[0].TotalChunks, "v1 must be chunked")
		change1888(t, src)
		p.enc = enc
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.True(t, res.Result.Success)
		assert.Equal(t, encryptPruneText1888, res.ModeWarning)

		change1888(t, src)
		require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("cargoship-test 1888 b, v3\n"), 0o600))
		next, err := runOneSync(ctx, p)
		require.NoError(t, err)
		assert.Empty(t, next.ModeWarning, "its dataset couldn't be pruned before it")
	})

	t.Run("a deletion-only cycle of a direct dataset", func(t *testing.T) {
		src := pruneTree1888(t)
		p := fleetCycleParams(t, e, src, e.s3)
		p.prefix = "encprune-cycle-deletion/writers/w1"
		p.trackDeletes = true
		first, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.True(t, e.versionsUnder(t, p.prefix, 1)[0].IsDirectUpload(), "v1 must go direct")
		require.NoError(t, os.Remove(filepath.Join(src, "c.txt")))
		p.enc = enc
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.NotNil(t, res.Result)
		require.Equal(t, first.Result.UploadID, res.PrevUploadID, "a version of the dataset")
		assert.Equal(t, encryptPruneText1888, res.ModeWarning)
	})

	t.Run("ghostship run puts it in the heartbeat", func(t *testing.T) {
		const name = "encprune-ghostship"
		src := pruneTree1888(t)
		out, err := ghostshipCycle1854(t, e, src, name, "--shard-count", "4")
		require.NoError(t, err, out)
		prefix := pipeline.WriterPrefix(name, "w1")
		require.Positive(t, e.versionsUnder(t, prefix, 1)[0].TotalChunks, "v1 must be chunked")
		change1888(t, src)
		out, err = ghostshipCycle1854(t, e, src, name, "--shard-count", "4", "--kms-key-id", key, "--encrypt-manifest")
		require.NoError(t, err, out)
		line := logLine1854(out, "transfer mode")
		require.NotEmpty(t, line, "the cycle must log the warning:\n%s", out)
		assert.Contains(t, line, "level=WARN")
		assert.Contains(t, line, "warning="+strconv.Quote(encryptPruneText1888))
		st, found, err := fleet.ReadWriterStatus(ctx, e.s3, e.bucket, prefix)
		require.NoError(t, err)
		require.True(t, found, "the cycle must write a heartbeat")
		require.Len(t, st.Sources, 1)
		assert.Contains(t, st.Sources[0].Warning, encryptPruneText1888, "the heartbeat must carry it")
	})
}
