//go:build integration

package cmd

import (
	"context"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// requireStandalone2141 checks that upload id, stored under prefix, is a full
// version that names none of its dataset's older versions' objects (#2141,
// option (c)): it builds on nothing, every key it names is under its own
// x/uploads/<id>/, it records the prefix as this build does, and it needs no
// feature a v0.53.0 reader lacks but the format floor (#3166). It returns its
// manifest.
func (e *uploadEmulator) requireStandalone2141(t *testing.T, prefix, id string, older ...string) *manifest.Manifest {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	assert.Empty(t, m.PreviousManifestID, "a full version builds on nothing")
	assert.Equal(t, manifest.SyncTypeFull, m.SyncType)
	assert.Equal(t, prefix, m.Prefix, "it records the prefix as this build does")
	// No format marker for the layout (option (c)). These are the features
	// v0.53.0 knows (git show v0.53.0:pkg/manifest/manifest.go), and the
	// format floor, which every manifest since v0.58.0 requires so that
	// such a reader refuses it (#3166).
	known := []string{manifest.FormatFeatureFrames, manifest.FormatFeatureDirect, manifest.FormatFeatureEncryptedManifest,
		manifest.FormatFeatureVersioning, manifest.FormatFeatureWriters, manifest.FormatFeatureFloor}
	for _, f := range m.RequiredFeatures {
		assert.Contains(t, known, f, "feature %q is a v0.53.0 reader's or the floor's", f)
	}
	assert.Contains(t, m.RequiredFeatures, manifest.FormatFeatureFloor)
	assert.Equal(t, manifest.ManifestVersion, m.Version)
	own := manifest.UploadsPrefix(prefix) + id + "/"
	at := manifest.NewObjectKeys(m, prefix) // a chunked version's keys are relative to its prefix
	var keys []string
	for _, f := range m.Files {
		keys = append(keys, f.S3Key)
	}
	for _, c := range m.Chunks {
		keys = append(keys, c.S3Key)
	}
	for _, s := range m.Shards {
		keys = append(keys, s.ChunkKeys...)
	}
	require.NotEmpty(t, keys)
	for _, k := range keys {
		if k == "" {
			continue
		}
		assert.True(t, strings.HasPrefix(at.Key(k), own), "key %s is under %s", at.Key(k), own)
		for _, o := range older {
			assert.NotContains(t, k, o, "it names no key of upload %s", o)
		}
	}
	return m
}

// restoresAll2141 restores upload id under prefix with --all, and checks
// every file of want, and that verify --deep passes.
func (e *uploadEmulator) restoresAll2141(t *testing.T, prefix, id string, want map[string]string) {
	t.Helper()
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
	require.NoError(t, err, "restore --all of the full version:\n%s", out)
	for name, body := range want {
		got, err := os.ReadFile(findRestored(t, dest, path.Base(name)))
		require.NoError(t, err, name)
		assert.Equal(t, body, string(got), name)
	}
	out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	require.NoError(t, err, "verify --deep of the full version:\n%s", out)
}

// TestBuildOn_AChainWithARootedVersionGetsAFullVersion pins option (c) of
// #2141 (issuecomment-7781588025). A version built on a chain with a version
// held rooted (manifest.HeldRooted: its manifest records the prefix "/x", and
// objects of it are under /x/uploads/<id>/, or the listing there fails)
// wouldn't restore that version's files, as the chain is merged under the new
// version's prefix, where they aren't. #2132 refused to build one. A sync and
// `upload --incremental` now store a full version instead, which builds on
// nothing and names no key of the chain, continue the dataset, and say why:
// one re-upload, on which later versions build as on any other.
func TestBuildOn_AChainWithARootedVersionGetsAFullVersion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sync    bool
		older   bool   // the rooted version is the one before the version built on
		chunked bool   // version 1 is chunked; direct otherwise
		layout  string // "" (rootUpload), "split" (splitUpload), or "denied" (unrootUpload, with the listing denied)
	}{
		{name: "sync on a version that records /x", sync: true},
		{name: "sync on a version built on one that records /x", sync: true, older: true},
		{name: "sync on a chunked version that records /x", sync: true, chunked: true},
		{name: "upload --incremental on a version that records /x"},
		{name: "upload --incremental on a version built on one that records /x", older: true},
		{name: "upload --incremental on a chunked version that records /x", chunked: true},
		{name: "upload --incremental on a chunked version with some chunks under /x/", chunked: true, layout: "split"},
		{name: "sync on a moved version whose rooted root can't be listed", sync: true, layout: "denied"},
		{name: "upload --incremental on a moved version whose rooted root can't be listed", layout: "denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			ctx := context.Background()
			const prefix = "x"
			want := map[string]string{"old.txt": "cargoship-test 2141 old\n"}
			src := writeSourceTree(t, want)
			var first []string
			switch {
			case tc.chunked && tc.sync:
				first = []string{"--shard-count", "4"} // a flag that shapes chunks packs it
			case tc.chunked:
				first = []string{"--direct-upload=false"}
			}
			if tc.layout == "split" {
				// interruptedSource's files over several shards: several chunks.
				src = interruptedSource(t)
				touchFile(t, src, "old.txt", want["old.txt"], time.Now().Add(-2*time.Hour))
				first = append(first, "--shard-count", "4")
			}
			store := func(on string, args ...string) (string, string) {
				t.Helper()
				known := uploadIDs(e.keys(t, prefix), prefix)
				var out string
				var err error
				if tc.sync {
					out, err = runOut(t, NewSyncCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix,
						"--region", testRegion}, args...)...)
				} else {
					if on != "" {
						args = append(args, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, on))
					}
					out, err = e.upload(t, src, prefix, args...)
				}
				require.NoError(t, err, out)
				return e.newUploadID(t, prefix, known...), out
			}
			v1, _ := store("", first...)
			m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
			require.NoError(t, err)
			require.Equal(t, tc.chunked, len(m1.Chunks) > 0, "the test needs a chunked version 1: %v", tc.chunked)
			dataset := m1.DatasetID
			if dataset == "" {
				dataset = v1
			}
			head, ordinal := v1, max(m1.VersionOrdinal, 1)
			older := []string{v1}
			if tc.older {
				want["mid.txt"] = "cargoship-test 2141 mid\n"
				touchFile(t, src, "mid.txt", want["mid.txt"], time.Now().Add(-90*time.Minute))
				head, _ = store(v1)
				older = append(older, head)
				ordinal++
			}
			switch tc.layout {
			case "split":
				e.splitUpload(t, prefix, v1)
			case "denied":
				e.unrootUpload(t, prefix, v1)
				rootedListDenyingEndpoint(t)
			default:
				e.rootUpload(t, prefix, v1)
			}
			want["new.txt"] = "cargoship-test 2141 new\n"
			touchFile(t, src, "new.txt", want["new.txt"], time.Now().Add(-time.Hour))

			v2, out := store(head)
			t.Log(out)
			// It says why: the version held rooted, where, and that this is
			// one re-upload that later versions build on.
			assert.Contains(t, out, v1, "it names the rooted version")
			if !tc.chunked || !tc.sync { // a sync's #1012 full version of a chunked one says #2132
				assert.Contains(t, out, "#2141")
			}
			assert.Contains(t, out, `records the prefix "/x"`)
			assert.Contains(t, out, "full version")
			assert.Contains(t, out, "later versions build on it")
			if tc.layout == "denied" {
				assert.Contains(t, out, "AccessDenied", "it names the listing that failed")
			} else {
				assert.Contains(t, out, "s3://"+e.bucket+"//x/uploads/"+v1+"/")
			}
			if !tc.sync {
				assert.NotContains(t, out, "uploaded again", "no chain fallback warning")
			}

			m2 := e.requireStandalone2141(t, prefix, v2, older...)
			assert.Equal(t, dataset, m2.DatasetID, "it continues the dataset")
			assert.Equal(t, ordinal+1, m2.VersionOrdinal, "numbered after the version it replaces as HEAD")
			// #2483 review, nit 5: upload's records the line it continues, and
			// that it keeps a file deleted from the source, as sync's does.
			assert.Equal(t, head, m2.ReplacesManifestID, "it continues the version it was built in place of")
			if assert.NotNil(t, m2.TrackDeletes, "it records whether it tracks deletes") {
				assert.False(t, *m2.TrackDeletes)
			}
			e.restoresAll2141(t, prefix, v2, want)

			// The next version builds on the full one, as on any other.
			want["next.txt"] = "cargoship-test 2141 next\n"
			touchFile(t, src, "next.txt", want["next.txt"], time.Now().Add(-30*time.Minute))
			v3, out := store(v2)
			assert.NotContains(t, out, "full version", "it builds on the full version:\n%s", out)
			m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v3)
			require.NoError(t, err)
			assert.Equal(t, v2, m3.PreviousManifestID)
			assert.Equal(t, manifest.SyncTypeIncremental, m3.SyncType)
			assert.Equal(t, dataset, m3.DatasetID)
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v3, dest, "--region", testRegion,
				"--all")
			require.NoError(t, err, "restore of the version after it:\n%s", out)
			for name, body := range want {
				got, err := os.ReadFile(findRestored(t, dest, name))
				require.NoError(t, err, name)
				assert.Equal(t, body, string(got), name)
			}
		})
	}
}

// TestRunOneSync_AChainWithARootedVersionGetsAFullVersion is
// TestBuildOn_AChainWithARootedVersionGetsAFullVersion for a ghostship cycle,
// which reads the version it builds on from S3 as sync does (#2141, option
// (c)): it stores a full version that continues the dataset, and its
// heartbeat says why.
func TestRunOneSync_AChainWithARootedVersionGetsAFullVersion(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	want := map[string]string{"old.txt": "cargoship-test 2141 old\n"}
	src := writeSourceTree(t, want)
	p := fleetCycleParams(t, e, src, e.s3)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, v1)
	require.NoError(t, err)
	require.Empty(t, m1.Chunks, "the test needs a direct version 1, which #1012's full version doesn't cover")
	dataset := m1.DatasetID
	if dataset == "" {
		dataset = v1
	}
	e.rootUpload(t, p.prefix, v1)
	want["new.txt"] = "cargoship-test 2141 new\n"
	touchFile(t, src, "new.txt", want["new.txt"], time.Now().Add(-time.Hour))

	res, err = runOneSync(ctx, p)
	require.NoError(t, err, "it stores a full version")
	t.Log(res.ParentWarning)
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Contains(t, res.ParentWarning, "previous version "+v1+" ")
	assert.Contains(t, res.ParentWarning, `records the prefix "/writers/w1"`)
	assert.Contains(t, res.ParentWarning, "#2141")
	assert.Contains(t, res.ParentWarning, "later versions build on it")
	m2 := e.requireStandalone2141(t, p.prefix, res.Result.UploadID, v1)
	assert.Equal(t, dataset, m2.DatasetID, "it continues the dataset")
	e.restoresAll2141(t, p.prefix, res.Result.UploadID, want)
}

// TestBuildOn_ARootedDirectUploadWhoseFilesPathJoinStoredApartGetsAFullVersion
// is TestBuildOn_AChainWithARootedVersionGetsAFullVersion for #2143's layout:
// a direct upload a release before v0.44.0 stored for s3://b//x//y, with its
// files under /x/y/uploads/<id>/, where path.Join put them, as a
// v0.44.0–v0.51.1 resume left it. `upload --incremental` on it stores a full
// version, naming that root.
func TestBuildOn_ARootedDirectUploadWhoseFilesPathJoinStoredApartGetsAFullVersion(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const prefix = "x//y"
	want := map[string]string{}
	for k, v := range files2143 {
		want[k] = v
	}
	src := writeSourceTree(t, want)
	v1 := e.uploadedIDWith(t, src, prefix, "--force-direct-upload")
	e.rootedCleaned2143(t, v1, true)
	want["new.txt"] = "cargoship-test 2141 new\n"
	touchFile(t, src, "new.txt", want["new.txt"], time.Now().Add(-time.Hour))

	known := uploadIDs(e.keys(t, prefix), prefix)
	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, "it stores a full version:\n%s", out)
	t.Log(out)
	assert.Contains(t, out, "s3://"+e.bucket+"//x/y/uploads/"+v1+"/", "it names the root the files are in")
	assert.Contains(t, out, "#2141")
	assert.Contains(t, out, "later versions build on it")
	v2 := e.newUploadID(t, prefix, known...)
	e.requireStandalone2141(t, prefix, v2, v1)
	e.restoresAll2141(t, prefix, v2, want)
}
