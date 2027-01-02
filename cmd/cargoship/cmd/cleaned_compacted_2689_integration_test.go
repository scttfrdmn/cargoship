//go:build integration

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// cleanedCompacted2689 is the v0.51.1 fixture of a direct dataset synced three
// times to s3://b/archives//dataset and then pruned by that release, which
// compacted the second version and merged the first's data.bin into it, at
// the key the first stored it at under archives/dataset (#2689).
const cleanedCompacted2689 = "../../../tests/e2e/testdata/archives/v0.51.1/cleaned-direct-compacted"

// cleanedCompactedHead2689 is the v0.51.1 fixture of the same three syncs
// pruned by that release to the newest alone, which compacted the head and
// merged the first's data.bin and the second's notes.txt into it, each at
// its own version's key under archives/dataset (#2689 review round 4).
const cleanedCompactedHead2689 = "../../../tests/e2e/testdata/archives/v0.51.1/cleaned-direct-compacted-head"

// replayCleanedCompacted2689 stores the fixture's objects in the emulator
// bucket as v0.51.1 stored them, and returns its prefix and its versions'
// upload IDs, oldest first.
func (e *uploadEmulator) replayCleanedCompacted2689(t *testing.T) (prefix string, ids []string) {
	t.Helper()
	return e.replayCleanedFixture2689(t, cleanedCompacted2689)
}

// replayCleanedFixture2689 is replayCleanedCompacted2689 of the fixture in
// dir.
func (e *uploadEmulator) replayCleanedFixture2689(t *testing.T, dir string) (prefix string, ids []string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	require.NoError(t, err)
	var fx struct {
		Prefix           string   `json:"prefix"`
		KeyPrefix        string   `json:"key_prefix"`
		CleanedKeyPrefix string   `json:"cleaned_key_prefix"`
		UploadIDs        []string `json:"upload_ids"`
	}
	require.NoError(t, json.Unmarshal(raw, &fx))
	for sub, keyPrefix := range map[string]string{"objects": fx.KeyPrefix, "objects-cleaned": fx.CleanedKeyPrefix} {
		root := filepath.Join(dir, sub)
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
			e.putObject(t, keyPrefix+filepath.ToSlash(rel), string(body))
			return nil
		}))
	}
	return fx.Prefix, fx.UploadIDs
}

// TestCleanedCompacted2689_TheV0511FixturesAreRefused pins #3166 for the
// v0.51.1 fixtures of #2689: a dataset synced to archives//dataset and
// pruned by that release, which compacted a version and merged older
// versions' files into it. Their manifests carry no format floor, so every
// reader of the head refuses it with the floor's one message and writes
// nothing, restore and verify --deep exit 1, and delete exits 1 and deletes
// nothing. The tests that read these fixtures through the merged-file
// machinery went with them; the machinery is #3168's to remove.
func TestCleanedCompacted2689_TheV0511FixturesAreRefused(t *testing.T) {
	for _, dir := range []string{cleanedCompacted2689, cleanedCompactedHead2689} {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, ids := e.replayCleanedFixture2689(t, dir)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2]
			before := e.keys(t, "archives")
			pl := mergedPlant2689{url: url, victim: "archives/dataset/uploads/" + ids[0] + "/files/data.bin"}
			pl.body = e.object(t, pl.victim)
			assertRefused2689(t, pl, readers2689(), func(string) []string { return []string{floor.Message} })

			for _, run := range []struct {
				name string
				cmd  func() *cobra.Command
				args []string
			}{
				{"restore", NewRestoreCmd, []string{url, t.TempDir(), "--all"}},
				{"verify --deep", NewVerifyCmd, []string{url, "--deep"}},
				{"delete", NewDeleteCmd, []string{url, "--yes"}},
			} {
				out, err := runOut(t, run.cmd(), append(run.args, "--region", testRegion)...)
				require.Error(t, err, "%s read a manifest v0.51.1 wrote:\n%s", run.name, out)
				assert.Equal(t, ExitError, ExitCode(err), "%s: %v", run.name, err)
				assert.ErrorContains(t, err, floor.Message, run.name)
			}
			assert.ElementsMatch(t, before, e.keys(t, "archives"), "a refused command deleted something")
		})
	}
}

// TestCompactedCleanedPrefix_APlantedManifestCantTakeAPrunedVersionsFiles pins
// the binding #2689 reads a compacted version's root's files by. The dataset
// at top/y prunes its root d1, which compacts d2 and leaves d1's f0.txt named
// by d2 alone, in a root that holds no manifest. A manifest planted under
// top//y, which path.Join cleans to top/y, claims to be a compacted version
// of a dataset whose root is d1, and names d1's file at its key. The dataset
// at top/y owns that key, so the planted manifest reads it under top//y, as
// every other key it records: restore finds nothing there, and delete takes
// nothing of top/y's.
func TestCompactedCleanedPrefix_APlantedManifestCantTakeAPrunedVersionsFiles(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	pl := e.plantedRoot2689(t)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), pl.url, dest, "--all", "--region", testRegion)
	require.Error(t, err, "the planted manifest restored the file of the dataset at top/y:\n%s", out)
	entries, readErr := os.ReadDir(dest)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "the restore wrote a file")

	out, err = runOut(t, NewDeleteCmd(), pl.url, "--region", testRegion, "--yes")
	t.Logf("delete of the planted manifest: %v\n%s", err, out)
	assert.ElementsMatch(t, pl.stored, e.keys(t, pl.top+"/y"), "delete removed the dataset at top/y's objects:\n%s", out)
	assert.Equal(t, snapshotTree(t, pl.src), restoredTree(t, e, pl.top+"/y", pl.d2), "d2 still restores the source")
	_, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, pl.top+"/y", pl.d2)
	require.NoError(t, err)
}

// plantedRoot2689 is the dataset at top/y, whose prune of its root d1
// compacted d2 and left d1's f0.txt, the victim, named by d2 alone in a root
// that holds no manifest, and a manifest planted under top//y, which
// path.Join cleans to top/y, that claims to be a compacted version of a
// dataset whose root is d1 and names the victim at its key, with its size,
// so a read of it there reads it whole.
type plantedRoot2689 struct {
	top, src, d2, victim string
	url                  string   // the planted manifest's
	stored               []string // the keys under top/y
}

// plantedRoot2689 stores a plantedRoot2689 in the emulator bucket.
func (e *uploadEmulator) plantedRoot2689(t *testing.T) plantedRoot2689 {
	t.Helper()
	pl := plantedRoot2689{top: fmt.Sprintf("planted-2689-%d", time.Now().UnixNano())}
	f0 := "cargoship-test 2689 f0\n"
	pl.src = writeSourceTree(t, map[string]string{"f0.txt": f0 + strings.Repeat("0", 4096-len(f0)), "f1.txt": "cargoship-test 2689 f1\n"})
	d1 := e.uploadedIDWith(t, pl.src, pl.top+"/y", "--force-direct-upload")
	touchFile(t, pl.src, "f1.txt", "cargoship-test 2689 f1, v2\n", time.Now().Add(time.Minute))
	out, err := e.upload(t, pl.src, pl.top+"/y", "--force-direct-upload", "--incremental", "--prev-manifest",
		e.prevManifestFile(t, pl.top+"/y", d1))
	require.NoError(t, err, out)
	pl.d2 = e.newUploadID(t, pl.top+"/y", d1)
	out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+pl.top+"/y", "--dataset-id", d1, "--keep-last", "1",
		"--force", "--region", testRegion)
	require.NoError(t, err, out)
	pl.victim = manifest.UploadKey(pl.top+"/y", d1, "files/f0.txt")
	pl.stored = e.keys(t, pl.top+"/y")
	require.Contains(t, pl.stored, pl.victim, "d2 names d1's f0.txt:\n%s", out)
	require.NotContains(t, pl.stored, manifest.UploadKey(pl.top+"/y", d1, manifest.ManifestFileNameGZ), "d1 is pruned")

	planted := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.planted2689(t, pl.top+"//y", planted, d1, map[string]string{"f0.txt": pl.victim})
	pl.url = "s3://" + e.bucket + "/" + pl.top + "//y/uploads/" + planted
	return pl
}

// planted2689 stores, under prefix, the manifest of a direct upload id that
// claims to be a compacted version of the dataset whose root is ds: a full
// version with no parent, whose files, at the paths of files under /src,
// are at the keys they map to, each with the SHA-256 of the object stored
// there, as a planter who can read it would record it. So only the listing
// decides where they are read (#2689 review round 5): an entry with no
// SHA-256 is never read where a merged upload stored its file.
func (e *uploadEmulator) planted2689(t *testing.T, prefix, id, ds string, files map[string]string) {
	t.Helper()
	e.plantedSums2689(t, prefix, id, ds, files, func(key string) string {
		sum := sha256.Sum256(e.object(t, key))
		return hex.EncodeToString(sum[:])
	})
}

// plantedSums2689 is planted2689 with the checksum sum gives each file's
// key, none for "".
func (e *uploadEmulator) plantedSums2689(t *testing.T, prefix, id, ds string, files map[string]string,
	sum func(key string) string) {
	t.Helper()
	b, err := manifest.NewBuilder(id, "/src", e.bucket, prefix, testRegion)
	require.NoError(t, err)
	b.SetShardCount(1) // as a direct upload records its shards, so verify validates it
	now := time.Now()
	for _, rel := range slices.Sorted(maps.Keys(files)) { // in order, as an uploader records them
		p, key := "/src/"+rel, files[rel]
		b.AddFile(manifest.FileEntry{Path: p, Size: 4096, ModTime: now})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: key, Size: 4096, ModTime: now, Mode: 0o600, Checksum: sum(key)})
	}
	m := b.Finalize()
	m.DatasetID, m.VersionOrdinal, m.SyncType = ds, 2, manifest.SyncTypeFull
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
}

// notFound2689 matches S3's answer to a missing object in an error, as the
// SDK says it: "StatusCode: 404", with "NoSuchKey" for a GET and "NotFound"
// for a HEAD. Not a bare 404 (#3190): the digits of a bucket name
// (newUploadEmulator's upload-cmd-<nanoseconds>) or of a random upload ID
// (20261231-6eae404ec65475fd) hold one at times.
var notFound2689 = regexp.MustCompile(`StatusCode: 404\b|\bNoSuchKey\b|\bNotFound\b`)

// TestNotFound2689_MatchesS3sNotFoundAndNotARandomID pins #3190.
// notFound2689 matched a bare 404 between non-digits, so a restore's error
// that named upload 20261231-6eae404ec65475fd (its e404e) read as a 404,
// and the tests that assert none failed at random. It matches what the SDK
// says of a missing object, a GET's and a HEAD's, as the emulator answers
// them, and not a random ID or a bucket name with 404 in it.
func TestNotFound2689_MatchesS3sNotFoundAndNotARandomID(t *testing.T) {
	e := newUploadEmulator(t)
	_, getErr := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String("cargoship-test-3190/none")})
	require.Error(t, getErr)
	_, headErr := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String("cargoship-test-3190/none")})
	require.Error(t, headErr)
	for _, s := range []string{getErr.Error(), headErr.Error()} {
		assert.Regexp(t, notFound2689, s, "S3's answer to a missing object")
	}
	for _, s := range []string{
		"restore s3://upload-cmd-1/archives/dataset/uploads/20261231-6eae404ec65475fd: list s3://upload-cmd-1/" +
			"archives/dataset/uploads/: AccessDenied",
		"verify s3://upload-cmd-1767404123456789/archives/dataset/uploads/20261231-0000000000000404: AccessDenied",
	} {
		assert.NotRegexp(t, notFound2689, s, "a random ID or bucket name isn't a 404")
	}
}

// reads2689 is a proxy in front of the emulator that denies each listing
// of a prefix that starts with deny, as S3 denies a role whose
// s3:ListBucket has an s3:prefix condition, and records each other request
// for an object of the bucket.
type reads2689 struct {
	mu   sync.Mutex
	reqs []string // "<method> <key>"
}

// readsProxy2689 points the CLI at a reads2689 in front of the emulator.
func readsProxy2689(t *testing.T, bucket, deny string) *reads2689 {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	r := &reads2689{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if q := req.URL.Query(); req.Method == http.MethodGet && q.Get("list-type") == "2" {
			if strings.HasPrefix(q.Get("prefix"), deny) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
				return
			}
		} else if key, ok := strings.CutPrefix(req.URL.Path, "/"+bucket+"/"); ok && key != "" {
			r.mu.Lock()
			r.reqs = append(r.reqs, req.Method+" "+key)
			r.mu.Unlock()
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return r
}

// under returns the requests recorded for an object under prefix.
func (r *reads2689) under(prefix string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var got []string
	for _, req := range r.reqs {
		if _, key, _ := strings.Cut(req, " "); strings.HasPrefix(key, prefix) {
			got = append(got, req)
		}
	}
	return got
}

// deniedRoot2689 is a plantedRoot2689 read by a role that is denied the
// listing of top/y/uploads/, which tells whether a dataset stored at top/y
// could own the root the planted manifest claims. It returns the plant, the
// proxy's record of its requests, and the permission the refusal names.
func deniedRoot2689(t *testing.T) (plantedRoot2689, *reads2689, string) {
	t.Helper()
	e := newUploadEmulator(t)
	pl := e.plantedRoot2689(t)
	r := readsProxy2689(t, e.bucket, pl.top+"/y/uploads/")
	return pl, r, "s3:ListBucket on s3://" + e.bucket + " for the prefixes " + pl.top + "/y/uploads/, " + pl.top +
		"/y//uploads/, /" + pl.top + "/y/uploads/ and /" + pl.top + "/y//uploads/"
}

// assertNothingRead2689 asserts that no object under top/y/uploads/, the
// dataset at top/y's, was read, and that nothing was written to dest.
func assertNothingRead2689(t *testing.T, pl plantedRoot2689, r *reads2689, dest string) {
	t.Helper()
	assert.Empty(t, r.under(pl.top+"/y/uploads/"), "reads of the dataset at top/y's objects, %s among them", pl.victim)
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.Empty(t, entries, "a file was written")
}

// TestDownload_RefusesARootFileItCantTellIsTheDatasets pins #2689 review
// round 2 for download. With the listing of top/y/uploads/ denied, the
// planted manifest's file was still read at the key it names, under top/y,
// so download read the dataset at top/y's f0.txt: only restore and verify
// asked whether the listing had failed. That file is read under top//y now,
// as each key the manifest records, and download refuses it first, naming
// the listing and the permission, as restore does.
func TestDownload_RefusesARootFileItCantTellIsTheDatasets(t *testing.T) {
	pl, r, perm := deniedRoot2689(t)
	dest := t.TempDir()
	out, err := runOut(t, NewDownloadCmd(), pl.url, dest, "--region", testRegion)
	assert.Error(t, err, out)
	assert.ErrorContains(t, err, "download refused")
	assert.ErrorContains(t, err, "AccessDenied")
	assert.ErrorContains(t, err, perm)
	assertNothingRead2689(t, pl, r, dest)
}

// TestRestoreJobsDownload_RefusesARootFileItCantTellIsTheDatasets pins
// #2689 review round 2 for restore jobs download, of a job for the planted
// manifest's file: it read the dataset at top/y's f0.txt. It refuses it now,
// and the job stays ready.
func TestRestoreJobsDownload_RefusesARootFileItCantTellIsTheDatasets(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	pl, r, perm := deniedRoot2689(t)
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	dest := t.TempDir()
	prefix, id, ok := strings.Cut(strings.TrimPrefix(pl.url, "s3://"), "/uploads/")
	require.True(t, ok)
	bucket, prefix, _ := strings.Cut(prefix, "/")
	job := &restore.Job{ID: "d6e5f4a3b2c1d0e9", Status: restore.JobStatusReady, S3URL: pl.url, OutputDir: dest,
		Prefix: prefix, UploadID: id, Region: testRegion, Bucket: bucket, Tier: "Standard", RestoreDays: 1,
		Selection: restore.SelectionCriteria{FilePaths: []string{"/src/f0.txt"}}, CreatedAt: time.Now()}
	require.NoError(t, store.Save(job))

	out, err := runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	assert.Error(t, err, out)
	assert.ErrorContains(t, err, "so the job stays ready") // review round 12, 2: the file alone fails
	assert.ErrorContains(t, err, "AccessDenied")
	assert.ErrorContains(t, err, perm)
	assertNothingRead2689(t, pl, r, dest)
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusReady, job.Status, "the job stays ready: %s", job.Error)
}

// TestShell_RefusesARootFileItCantTellIsTheDatasets pins #2689 review round
// 2 for shell's get and cat, which read the dataset at top/y's f0.txt.
func TestShell_RefusesARootFileItCantTellIsTheDatasets(t *testing.T) {
	pl, r, perm := deniedRoot2689(t)
	dest := t.TempDir()
	out, err := runShellWith(t, "get f0.txt "+shellArg(dest)+"\ncat f0.txt\nexit\n", pl.url)
	require.NoError(t, err, out)
	for _, cmd := range []string{"get", "cat"} {
		assert.Contains(t, out, cmd+": restore refused: ")
	}
	assert.Equal(t, 2, strings.Count(out, perm), "each refusal names the permission:\n%s", out)
	assert.NotContains(t, out, "cargoship-test 2689 f0", "cat printed the dataset at top/y's f0.txt")
	assertNothingRead2689(t, pl, r, dest)
}
