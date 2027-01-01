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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

// TestRestore_AVersionAnOldPruneCompactedUnderACleanedPrefix pins #2689
// through the commands: the head of the fixture's chain, built on the
// version v0.51.1's prune compacted, restores every file, the root's data.bin
// among them, which only the compacted version names, at the root's key
// under archives/dataset. It failed the pre-flight HEAD of
// archives//dataset/archives/dataset/uploads/<root>/files/data.bin.
func TestRestore_AVersionAnOldPruneCompactedUnderACleanedPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	for _, id := range ids[1:] {
		got := restoredTree(t, e, prefix, id)
		require.Contains(t, got, "data.bin", "version %s restores the root's file", id)
		assert.Len(t, got["data.bin"], 4096)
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

// TestDelete_KeepsTheRootsFilesOfAVersionAnOldPruneCompacted pins what
// delete does with the fixture's dataset, its head and then the version the
// prune compacted (#2689 review, 3): the root's data.bin, which only the
// compacted version names, is kept, and the delete says so. A manifest
// planted under archives//dataset can claim that root and name the file
// (TestDelete_APlantedManifestLeavesTheFilesOfTheRootItClaims), so delete,
// prune and lifecycle never act on it; #2663's --allow-outside-objects is
// what takes it. The root's notes.txt, which the second sync replaced, no
// manifest names: v0.51.1's prune read it under archives//dataset, and left
// it there.
func TestDelete_KeepsTheRootsFilesOfAVersionAnOldPruneCompacted(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	root := "archives/dataset/uploads/" + ids[0] + "/files/data.bin"
	var out string
	for _, id := range []string{ids[2], ids[1]} {
		var err error
		out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		t.Logf("delete of %s:\n%s", id, out)
	}
	assert.Contains(t, e.keys(t, "archives"), root, "the root's data.bin was deleted")
	assert.Contains(t, out, "Kept:")
	assert.Contains(t, out, root, "the delete says it keeps it")
}

// TestRestore_AVersionAnOldPruneCompactedToTheHead pins #2689 review round
// 4: a prune before v0.52.0 that kept the newest of three syncs compacted it,
// and merged into it the root's data.bin and the second sync's notes.txt,
// each at its own version's key under archives/dataset. Only the root's was
// read there: restore failed the pre-flight HEAD of
// archives//dataset/archives/dataset/uploads/<second>/files/notes.txt. It
// restores every file now, each with its own version's bytes.
func TestRestore_AVersionAnOldPruneCompactedToTheHead(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedFixture2689(t, cleanedCompactedHead2689)
	got := restoredTree(t, e, prefix, ids[2])
	assert.Equal(t, map[string]int{"data.bin": 4096, "notes.txt": 64, "more.txt": 47},
		map[string]int{"data.bin": len(got["data.bin"]), "notes.txt": len(got["notes.txt"]), "more.txt": len(got["more.txt"])})
	assert.Equal(t, "cross-version fixture: plain text, rewritten by the second sync\n", got["notes.txt"], "the second sync's")
}

// TestDelete_KeepsTheFilesOfEveryVersionAnOldPruneMerged pins #2689 review
// round 4 for delete. The head of the fixture pruned to it names the root's
// data.bin and the second sync's notes.txt, which a manifest planted under
// archives//dataset can name too, whatever dataset it claims: a delete of
// one keeps both, and says what they are, and the head still restores them.
// The delete of the head keeps them too, and takes its own more.txt.
func TestDelete_KeepsTheFilesOfEveryVersionAnOldPruneMerged(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedFixture2689(t, cleanedCompactedHead2689)
	merged := []string{"archives/dataset/uploads/" + ids[0] + "/files/data.bin",
		"archives/dataset/uploads/" + ids[1] + "/files/notes.txt"}
	kept := "Kept:             2 files of uploads " + ids[0] + ", " + ids[1] + ", which a prune before v0.52.0 merged"

	planted := fmt.Sprintf("20261222-%016x", time.Now().UnixNano())
	e.planted2689(t, prefix, planted, "20261222-0000000000000009", map[string]string{"data.bin": merged[0], "notes.txt": merged[1]})
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+planted, "--region", testRegion, "--yes",
		"--allow-dependents")
	require.NoError(t, err, out)
	assert.Subset(t, e.keys(t, "archives"), merged, "the planted manifest's delete took a merged version's file:\n%s", out)
	assert.Contains(t, out, kept)
	got := restoredTree(t, e, prefix, ids[2])
	assert.Len(t, got["notes.txt"], 64, "the head still restores the second sync's file")

	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	t.Logf("delete of the head:\n%s", out)
	assert.Subset(t, e.keys(t, "archives"), merged, "the head's delete took a merged version's file")
	assert.NotContains(t, e.keys(t, "archives"), "archives/dataset/uploads/"+ids[2]+"/files/more.txt", "its own file")
	assert.Contains(t, out, kept)
	for _, k := range merged {
		assert.Contains(t, out, "s3://"+e.bucket+"/"+k, "the delete names what it keeps")
	}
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

// TestDelete_APlantedManifestLeavesTheFilesOfTheRootItClaims pins #2689
// review, 3. No dataset is stored at archives/dataset, where the fixture's
// root stored its files, so the binding reads a compacted version's files
// of its root there. A manifest planted under archives//dataset, by a
// writer that may write nowhere else, claims that root, as a compacted
// version would, and names its data.bin. Delete refuses it, as the real
// version references the file too, but --allow-dependents took the file,
// which the real compacted version still reads. It keeps it now, and says
// so; the real version still restores it.
func TestDelete_APlantedManifestLeavesTheFilesOfTheRootItClaims(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	root := "archives/dataset/uploads/" + ids[0] + "/files/data.bin"
	planted := fmt.Sprintf("20261221-%016x", time.Now().UnixNano())
	e.planted2689(t, prefix, planted, ids[0], map[string]string{"data.bin": root})

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+planted, "--region", testRegion, "--yes",
		"--allow-dependents")
	require.NoError(t, err, out)
	assert.Contains(t, e.keys(t, "archives"), root, "the planted manifest's delete took the root's file:\n%s", out)
	assert.Contains(t, out, "Kept:")
	got := restoredTree(t, e, prefix, ids[2])
	assert.Len(t, got["data.bin"], 4096, "the real version still restores it")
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

// TestRestoreAndVerify_NameTheListingS3Denies pins #2689 review, 2. A role
// whose s3:ListBucket has an s3:prefix condition on archives//dataset is
// denied the listing of archives/dataset/uploads/ that tells whether a
// dataset is stored there, which could own the root's files. The read
// dropped the error, and read the file under archives//dataset: restore and
// verify got a 404. They refuse now, naming the listing, S3's refusal and
// the permission, before they read anything. Delete refuses too, as it
// can't list the files root of the version there, and nothing is deleted.
func TestRestoreAndVerify_NameTheListingS3Denies(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	listingProxy2126(t, "archives/dataset/uploads/")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2]
	wants := []string{"list s3://" + e.bucket + "/archives/dataset/uploads/", "AccessDenied",
		"s3:ListBucket on s3://" + e.bucket + " for the prefixes archives/dataset/uploads/, archives/dataset//uploads/, " +
			"/archives/dataset/uploads/ and /archives/dataset//uploads/"}

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.Error(t, err, out)
	for _, want := range wants {
		assert.Contains(t, err.Error(), want)
	}
	assert.NotRegexp(t, notFound2689, err.Error(), "a 404 in place of S3's refusal")
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "the restore wrote a file")

	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, out)
	for _, want := range wants {
		assert.Contains(t, err.Error(), want, "verify --deep")
	}
	// #2689 review round 10, 1: verify without --deep reads no data, so it
	// checks the manifest as it did before the listing, and says what the
	// readers of the data refuse, and why. It failed on the listing.
	for _, args := range [][]string{{url}, {url, "--quick"}} {
		out, err = runOut(t, NewVerifyCmd(), append(args, "--region", testRegion)...)
		require.NoError(t, err, "verify %v reads no data:\n%s", args[1:], out)
		assert.Contains(t, out, "Manifest is consistent")
		assert.Contains(t, out, "verify --deep, restore, browse, download and shell refuse")
		for _, want := range wants {
			assert.Contains(t, out, want, "verify %v", args[1:])
		}
	}

	before := e.keys(t, "archives")
	out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "nothing was deleted")
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.ElementsMatch(t, before, e.keys(t, "archives"), "the delete deleted something")
}

// TestCommands_ListTheCleanedUploadsTreeNotEachRoot pins #2689 review, 1,
// through the commands: a restore, verify, verify --deep and delete
// --dry-run of the fixture's head, with the files of 60 more roots under
// archives/dataset/uploads/, list that tree, the one before #1012, and
// /archives/dataset/uploads/ and /archives/dataset//uploads/, where a
// release before v0.44.0 stored a dataset at s3://b//archives/dataset
// (review round 3), a page at a time, once for each read of the compacted
// version, not each root in it. They listed each root, on each read.
func TestCommands_ListTheCleanedUploadsTreeNotEachRoot(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	for i := range 60 {
		e.putObject(t, fmt.Sprintf("archives/dataset/uploads/20261101-%016x/files/x.txt", i), "cargoship-test 2689\n")
	}
	l := listingProxy2126(t, "")
	lists := func(what string) int {
		t.Helper()
		l.mu.Lock()
		defer l.mu.Unlock()
		n := 0
		for p, c := range l.full {
			if strings.HasPrefix(strings.TrimPrefix(p, "/"), "archives/dataset/") {
				n += c
				t.Logf("%s: %d LIST(s) of %s", what, c, p)
				delete(l.full, p)
			}
		}
		return n
	}
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2]
	got := restoredTree(t, e, prefix, ids[2])
	assert.Len(t, got["data.bin"], 4096)
	assert.Equal(t, 4, lists("restore"), "a LIST of each of 63 roots")
	for _, args := range [][]string{{url}, {url, "--deep"}} {
		out, err := runOut(t, NewVerifyCmd(), append(args, "--region", testRegion)...)
		require.NoError(t, err, out)
		assert.LessOrEqual(t, lists(fmt.Sprintf("verify %v", args[1:])), 4, "a LIST of each of 63 roots")
	}
	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
	require.NoError(t, err, out)
	// #2782 review, round 3: and one of the upload's root under the prefix
	// cleaned, which delete lists on every path.
	assert.LessOrEqual(t, lists("delete --dry-run"), 8, "a LIST of each of 63 roots")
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

// TestRestore_ACompactedVersionBesideADatasetAtTheCleanedPrefix pins #2689
// review round 10, 2, with two datasets: one at s3://b/archives/dataset,
// and the fixture's at archives//dataset, which v0.51.1's prune compacted.
// The compacted version's merged data.bin is under archives/dataset, which
// the dataset stored there may own, so it isn't read there. It was left to
// be read under archives//dataset, where nothing is stored, without a
// word, and restore failed with a bare 404. Restore and verify --deep
// refuse it now, before they read anything, naming the manifest that shows
// the dataset there; verify without --deep warns of it.
func TestRestore_ACompactedVersionBesideADatasetAtTheCleanedPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	src := writeSourceTree(t, map[string]string{"other.txt": "cargoship-test 2689 the dataset at archives/dataset\n"})
	other := e.uploadedIDWith(t, src, "archives/dataset", "--force-direct-upload")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2]
	wants := []string{
		"the files of upload " + ids[0] + " that version ",
		"under s3://" + e.bucket + "/archives/dataset/uploads/" + ids[0] + "/",
		"an upload's manifest is stored at s3://" + e.bucket + "/archives/dataset/uploads/" + other + "/manifest",
		"a dataset stored at the prefix archives/dataset may own them",
	}

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.Error(t, err, out)
	for _, want := range wants {
		assert.Contains(t, err.Error(), want)
	}
	assert.NotRegexp(t, notFound2689, err.Error(), "a bare 404")
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "the restore wrote a file")

	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, out)
	for _, want := range wants {
		assert.Contains(t, err.Error(), want, "verify --deep")
	}
	out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, wants[2], "verify warns of it")
}

// TestRestoreJobsDownload_DownloadsTheFilesBesideARefusedMergedFile pins
// #2689 review round 12, 2. A job for the fixture's head, whose merged
// data.bin is refused, as the listing of archives/dataset/uploads/ that
// tells whether it is the dataset's is denied, refused the whole download,
// and was set back to ready: its targets are fixed, so each run refused it
// again, and the retrieval paid for the job's other files expired unused.
// The other files are downloaded now; data.bin alone fails, unread, named
// with why, the command exits non-zero, and the job stays ready for it.
func TestRestoreJobsDownload_DownloadsTheFilesBesideARefusedMergedFile(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	raw, err := os.ReadFile(filepath.Join(cleanedCompacted2689, "fixture.json"))
	require.NoError(t, err)
	var fx struct {
		Files []struct {
			ManifestPath string `json:"manifest_path"`
		} `json:"files"`
	}
	require.NoError(t, json.Unmarshal(raw, &fx))
	var paths []string
	for _, f := range fx.Files {
		paths = append(paths, f.ManifestPath)
	}
	require.Len(t, paths, 3)
	listingProxy2126(t, "archives/dataset/uploads/")
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	dest := t.TempDir()
	job := &restore.Job{ID: "e7f6a5b4c3d2e1f0", Status: restore.JobStatusReady,
		S3URL: "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2], OutputDir: dest, Prefix: prefix,
		UploadID: ids[2], Region: testRegion, Bucket: e.bucket, Tier: "Standard", RestoreDays: 1,
		Selection: restore.SelectionCriteria{FilePaths: paths}, CreatedAt: time.Now()}
	require.NoError(t, store.Save(job))

	out, err := runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	for _, want := range []string{"data.bin: can't read the files of upload " + ids[0], "AccessDenied",
		"1 file(s) a prune before v0.52.0 merged into the version were refused", "so the job stays ready"} {
		assert.ErrorContains(t, err, want)
	}
	assert.Contains(t, out, "1 file(s) a prune before v0.52.0 merged into the version can't be read, as the read "+
		"of the manifest couldn't tell each is the dataset's: each one this download writes fails, and nothing is "+
		"requested or fetched for any of them:\n     ")
	assert.Contains(t, out, "data.bin: can't read the files of upload "+ids[0])
	for _, name := range []string{"more.txt", "notes.txt"} {
		assert.FileExists(t, filepath.Join(dest, name), "the job's other files weren't downloaded:\n%s", out)
	}
	assert.NoFileExists(t, filepath.Join(dest, "data.bin"))
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusReady, job.Status, "the job doesn't stay ready for data.bin: %s", job.Error)

	// #3185 round 7: the download names data.bin before it writes, in
	// words true of it whether or not it writes it. Here --skip-existing
	// keeps it, so it doesn't fail, and the download, which writes nothing
	// else, completes. Round 6 named only the merged files it expected to
	// write, and missed any it would refuse after all: one kept when it
	// judged its reads and gone by the write, or one the write, asking the
	// destination again, writes.
	require.NoError(t, os.WriteFile(filepath.Join(dest, "data.bin"), []byte("cargoship-test 3185"), 0o600))
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--skip-existing")
	require.NoError(t, err, out)
	assert.Contains(t, out, "1 file(s) a prune before v0.52.0 merged into the version can't be read", "data.bin is named")
	assert.Contains(t, out, "data.bin: can't read the files of upload "+ids[0])
	assert.NotContains(t, out, "will fail")
	assert.Contains(t, out, "✅ Restore complete!")
}
