//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// strayPrefixGuide is the guide section a refusal of a rooted upload names
// for removing its objects by hand (#2132, #2134).
const strayPrefixGuide = "https://cargoship.app/guides/resuming#removing-what-a-stopped-run-stored-under-a-stray-prefix"

// newVersionedUploadEmulator is newUploadEmulator with S3 Versioning on. The
// emulator stores "/k" and "k" as one body in an unversioned bucket (#2142),
// so a test that needs "k" absent while "/k" is stored runs in a versioned one.
func newVersionedUploadEmulator(t *testing.T) *uploadEmulator {
	t.Helper()
	e := newUploadEmulator(t)
	_, err := e.s3.PutBucketVersioning(context.Background(), &s3.PutBucketVersioningInput{Bucket: aws.String(e.bucket),
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}})
	require.NoError(t, err)
	return e
}

// rootUpload makes upload id, which this build stored under prefix, one whose
// manifest at prefix/uploads/<id>/ records the prefix "/"+prefix, with its
// data objects under /prefix/uploads/<id>/ (#2132). That is what a
// v0.44.0–v0.51.1 `cargoship resume` of a state a release before v0.44.0
// saved for s3://b//prefix leaves, and a v0.44.x `create upload --prefix
// /prefix`. Each data object is read, deleted, and then stored at its rooted
// key, so the bucket never holds both spellings of a key (#2142). It returns
// the rooted keys.
func (e *uploadEmulator) rootUpload(t *testing.T, prefix, id string) []string {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	own := prefix + "/uploads/" + id + "/"
	var rooted []string
	for _, k := range e.keys(t, prefix) {
		if !strings.HasPrefix(k, own) || isFinalManifestName(path.Base(k)) {
			continue
		}
		body := e.objectBody(t, k)
		e.deleteKeys(t, k)
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String("/" + k),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
		_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.Error(t, err, "the emulator serves %s from /%s (#2142), so this test can't tell them apart", k, k)
		rooted = append(rooted, "/"+k)
	}
	require.NotEmpty(t, rooted, "upload %s stored no data objects", id)
	root := func(k string) string {
		if strings.HasPrefix(k, own) {
			return "/" + k
		}
		return k
	}
	for i := range m.Files {
		m.Files[i].S3Key = root(m.Files[i].S3Key)
	}
	for i := range m.Chunks {
		m.Chunks[i].S3Key = root(m.Chunks[i].S3Key)
	}
	for i := range m.Shards {
		for j := range m.Shards[i].ChunkKeys {
			m.Shards[i].ChunkKeys[j] = root(m.Shards[i].ChunkKeys[j])
		}
	}
	m.Prefix = "/" + prefix
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	var left []string
	for _, k := range e.keys(t, prefix) {
		if strings.HasPrefix(k, own) {
			left = append(left, k)
		}
	}
	require.Equal(t, []string{own + manifest.ManifestFileNameGZ}, left, "only the manifest is at the current location")
	stored, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Equal(t, "/"+prefix, stored.Prefix)
	return rooted
}

// bucketState is every key under prefix and under "/"+prefix, sorted by the
// listing, for a check that a refused command wrote and deleted nothing.
func (e *uploadEmulator) bucketState(t *testing.T, prefix string) []string {
	t.Helper()
	return append(e.keys(t, prefix), e.keys(t, "/"+prefix)...)
}

// TestRestore_AnUploadWhoseManifestRecordsARootedPrefix pins the reads of
// #2132 for a manifest at the current location that records "/x", as a
// v0.44.0–v0.51.1 resume of a state saved for s3://b//x left it, or a v0.44.x
// `create upload --prefix /x`: its chunks and files are under
// /x/uploads/<id>/. restore and verify --deep read them there, by either
// spelling of the URL, and write nothing.
func TestRestore_AnUploadWhoseManifestRecordsARootedPrefix(t *testing.T) {
	for _, mode := range []string{"chunked", "direct"} {
		t.Run(mode, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			want := map[string]string{"a.txt": "cargoship-test 2132 a\n", "b/c.txt": "cargoship-test 2132 c\n"}
			src := writeSourceTree(t, want)
			_, err := e.upload(t, src, prefix, "--direct-upload="+map[string]string{"chunked": "false", "direct": "true"}[mode])
			require.NoError(t, err)
			id := e.newUploadID(t, prefix)
			t.Logf("rooted %v", e.rootUpload(t, prefix, id))
			before := e.bucketState(t, prefix)

			for _, url := range []string{"s3://" + e.bucket + "/x/uploads/" + id, "s3://" + e.bucket + "//x/uploads/" + id} {
				out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
				require.NoError(t, err, "verify --deep %s:\n%s", url, out)
				dest := t.TempDir()
				out, err = runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
				require.NoError(t, err, "restore %s:\n%s", url, out)
				for rel, body := range want {
					got, err := os.ReadFile(findRestored(t, dest, path.Base(rel)))
					require.NoError(t, err, url)
					assert.Equal(t, body, string(got), "%s: %s", url, rel)
				}
			}
			assert.Equal(t, before, e.bucketState(t, prefix), "the readers wrote nothing")
		})
	}
}

// TestBuildOn_AChainWithARootedVersionIsRefused pins H1 of the #2139 review.
// Once the readers resolved the keys of a manifest that records "/x" under
// /x/uploads/<id>/ (#2132), a sync onto such a version exited 0, and the
// version it wrote couldn't restore the parent's files: the chain is merged
// under the newest version's prefix, so they resolved under x/uploads/<id>/,
// and #1638's check of the parent's data skips keys outside its listed roots.
// Before #2139 that check refused it. sync and `upload --incremental` now
// refuse to build on a chain in which any version records such a prefix,
// naming the version and #2141, before writing anything.
func TestBuildOn_AChainWithARootedVersionIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sync  bool
		older bool // the rooted version is the one before the version built on
	}{
		{name: "sync on a version that records /x", sync: true},
		{name: "sync on a version built on one that records /x", sync: true, older: true},
		{name: "upload --incremental on a version that records /x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2132 old\n"})
			store := func() string {
				t.Helper()
				known := uploadIDs(e.keys(t, prefix), prefix)
				if tc.sync {
					require.NoError(t, runSyncCmd(t, e, src, prefix))
				} else {
					_, err := e.upload(t, src, prefix)
					require.NoError(t, err)
				}
				return e.newUploadID(t, prefix, known...)
			}
			v1 := store()
			head := v1
			if tc.older {
				touchFile(t, src, "mid.txt", "cargoship-test 2132 mid\n", time.Now().Add(-time.Hour))
				head = store()
			}
			e.rootUpload(t, prefix, v1)
			touchFile(t, src, "new.txt", "cargoship-test 2132 new\n", time.Now().Add(-time.Hour))
			before := e.bucketState(t, prefix)

			var out string
			var err error
			if tc.sync {
				out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
			} else {
				prev := e.prevManifestFile(t, prefix, head)
				out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev)
			}
			require.Error(t, err, "a version built on a chain with a rooted version wouldn't restore its files:\n%s", out)
			t.Log(err)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, err.Error(), "upload "+v1+",", "it names the rooted version")
			assert.Contains(t, err.Error(), `records the prefix "/x"`)
			assert.Contains(t, err.Error(), "/x/uploads/"+v1+"/")
			assert.Contains(t, err.Error(), "#2141")
			if tc.sync {
				assert.Contains(t, err.Error(), "--force", "it names the full version")
			} else {
				assert.Contains(t, err.Error(), "without --incremental", "it names the full version")
			}
			assert.Equal(t, before, e.bucketState(t, prefix), "nothing was written")

			// The full version it names doesn't build on the chain, and
			// restores every file.
			known := uploadIDs(e.keys(t, prefix), prefix)
			if tc.sync {
				require.NoError(t, runSyncCmd(t, e, src, prefix, "--force"))
			} else {
				_, err = e.upload(t, src, prefix)
				require.NoError(t, err)
			}
			full := e.newUploadID(t, prefix, known...)
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+full, dest, "--region", testRegion, "--all")
			require.NoError(t, err, "restore of the full version:\n%s", out)
			_, err = os.Stat(findRestored(t, dest, "old.txt"))
			assert.NoError(t, err)
		})
	}
}

// TestRunOneSync_AChainWithARootedVersionIsRefused is
// TestBuildOn_AChainWithARootedVersionIsRefused for a ghostship cycle, which
// reads the version it builds on from S3 as sync does (#2139 review H1). It
// is refused the same way, and names the agent's own full version, which
// keeps the source's excludes and encryption.
func TestRunOneSync_AChainWithARootedVersionIsRefused(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2132 old\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v1 := res.Result.UploadID
	e.rootUpload(t, p.prefix, v1)
	touchFile(t, src, "new.txt", "cargoship-test 2132 new\n", time.Now().Add(-time.Hour))
	before := e.bucketState(t, p.prefix)

	_, err = runOneSync(ctx, p)
	require.Error(t, err, "a cycle must not build on a chain with a rooted version")
	t.Log(err)
	assert.Contains(t, err.Error(), "refusing to back up on top of the previous version")
	assert.Contains(t, err.Error(), "upload "+v1+",")
	assert.Contains(t, err.Error(), `records the prefix "/writers/w1"`)
	assert.Contains(t, err.Error(), "#2141")
	assert.Contains(t, err.Error(), composeExec, "it names the agent's full version")
	assert.Equal(t, before, e.bucketState(t, p.prefix), "nothing was written")
}

// TestDelete_AManifestThatRecordsARootedPrefixIsRefused pins M1 and L1 of the
// #2139 review. Once the readers resolved the keys of a manifest that records
// "/x" under /x/uploads/<id>/ (#2132), a delete of one at the current location
// deleted the objects it names there, but left the rest of
// /x/uploads/<id>/ (a partial manifest, chunks no manifest recorded) unseen,
// and exited 0. A delete of a same-ID copy at x/uploads/<id>/ deleted the
// original's data. delete now refuses such a manifest, naming both roots,
// #2141, and the guide to removing the objects by hand, and deletes nothing.
func TestDelete_AManifestThatRecordsARootedPrefixIsRefused(t *testing.T) {
	for _, mode := range []string{"chunked", "direct"} {
		t.Run(mode, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2132 a\n", "b.txt": "cargoship-test 2132 b\n"})
			_, err := e.upload(t, src, prefix, "--direct-upload="+map[string]string{"chunked": "false", "direct": "true"}[mode])
			require.NoError(t, err)
			id := e.newUploadID(t, prefix)
			e.rootUpload(t, prefix, id)
			before := e.bucketState(t, prefix)

			for _, url := range []string{"s3://" + e.bucket + "/x/uploads/" + id, "s3://" + e.bucket + "//x/uploads/" + id} {
				out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
				require.Error(t, err, "delete %s:\n%s", url, out)
				t.Log(err)
				assert.Equal(t, ExitError, ExitCode(err), url)
				assert.Contains(t, err.Error(), "refusing to delete upload "+id, url)
				assert.Contains(t, err.Error(), `records the prefix "/x"`, url)
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"//x/uploads/"+id+"/", url)
				assert.Contains(t, err.Error(), "s3://"+e.bucket+"/x/uploads/"+id+"/", url)
				assert.Contains(t, err.Error(), "#2141", url)
				assert.Contains(t, err.Error(), "Nothing was deleted", url)
				assert.Contains(t, err.Error(), strayPrefixGuide, url)
				assert.Equal(t, before, e.bucketState(t, prefix), "delete %s deleted nothing", url)
			}
		})
	}
}
