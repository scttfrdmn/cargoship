//go:build integration

package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// readsProxy2465 sits in front of another endpoint. It counts the GETs of
// each object of bucket, and answers a HEAD of each object in failing with
// 403, as S3 does for a caller it denies.
type readsProxy2465 struct {
	bucket string

	mu      sync.Mutex
	gets    map[string]int
	failing map[string]bool
}

// newReadsProxy2465 points the CLI at a readsProxy2465 in front of next.
func newReadsProxy2465(t *testing.T, next, bucket string) *readsProxy2465 {
	t.Helper()
	target, err := url.Parse(next)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	p := &readsProxy2465{bucket: bucket, gets: map[string]int{}, failing: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.URL.Path, "/"+bucket+"/")
		p.mu.Lock()
		fail := ok && r.Method == http.MethodHead && p.failing[key]
		if ok && r.Method == http.MethodGet {
			p.gets[key]++
		}
		p.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	return p
}

// failHeads sets the objects whose HEADs are denied: keys, and no others.
func (p *readsProxy2465) failHeads(keys ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failing = map[string]bool{}
	for _, k := range keys {
		p.failing[k] = true
	}
}

// getsOf is how many GETs of key were sent, or of any other place it may be
// (AlternateObjectKeys), as its legacy-slashed key "p//uploads/…": each key
// that ends in key's last element (#2465 review, round 3's N1).
func (p *readsProxy2465) getsOf(key string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for k, gets := range p.gets {
		if k == key || strings.HasSuffix(k, "/"+path.Base(key)) {
			n += gets
		}
	}
	return n
}

// TestRestoreJobsDownload_JudgesEachChunkByItsClassNow pins #2465 review,
// round 1's N3: a job's download judged again only the objects its restore
// left out. c.txt's object, under the KMS key, was in STANDARD when the
// restore ran, so it was neither judged nor priced, and was moved to
// GLACIER_IR before the download, as a lifecycle rule moves one. The
// download sent a GET for it, then refused it, and one given the flag read
// it, unpriced. The download judges each object it reads by its HEAD now,
// before any GET. A read the restore priced, of d.txt's object in
// GLACIER_IR outside KMS, is read as before.
//
// Round 2, N3: e.txt's object, in STANDARD_IA when the restore priced its
// read, at $0.01 a GB, was moved to GLACIER_IR, $0.03, and read, as its
// class was one S3 bills reads of. A read is priced now when the restore
// priced it at its price now, or more.
//
// Round 2, N1: the restore had a --max-restore-cost, so the reads it
// didn't price aren't made. Had it none, they are, and the download says
// what S3 bills for them. A job saved before v0.54.0, with no classes,
// reads as before.
func TestRestoreJobsDownload_JudgesEachChunkByItsClassNow(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	const bodyC = "cargoship-test 2465 c, STANDARD under the key, then GLACIER_IR\n"
	d := e.newDowngraded2148(t, "job-class-now-2465", map[string]string{
		"b.txt": "cargoship-test 2465 b, in GLACIER outside KMS\n",
		"c.txt": bodyC,
		"d.txt": "cargoship-test 2465 d, in GLACIER_IR outside KMS\n",
		"e.txt": "cargoship-test 2465 e, in STANDARD_IA outside KMS, then GLACIER_IR\n",
	})
	b, c, dd, ee := d.objects["b.txt"], d.objects["c.txt"], d.objects["d.txt"], d.objects["e.txt"]
	thaw := e.freeze(t, b) // rewritten outside KMS
	e.inClass(t, s3types.StorageClassGlacierIr, dd)
	e.inClass(t, s3types.StorageClassStandardIa, ee)
	glacier := newGlacierProxy(t)
	p := newReadsProxy2465(t, glacier.url, e.bucket)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all", "--max-restore-cost", "100")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	store, job := onlyJob(t)
	require.ElementsMatch(t, []string{b, c, dd, ee}, job.ChunkKeys, "c's read isn't billed, so it isn't judged, and d's and e's are read")
	assert.InDelta(t, 100.0, job.MaxRestoreCost, 1e-12, "the job records the restore's cap")

	e.inClassUnderKey(t, d.key, s3types.StorageClassGlacierIr, c)
	e.inClass(t, s3types.StorageClassGlacierIr, ee)
	thaw()
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "restore refused: ")
	assert.Zero(t, p.getsOf(c), "GETs of c, refused by its class now")
	assert.Zero(t, p.getsOf(ee), "GETs of e, priced at STANDARD_IA's price and read at GLACIER_IR's")
	assert.Contains(t, out, "The restore didn't price the reads of 1 object(s) S3 bills each GB read of", "it says so")
	assert.Contains(t, out, ":\n     "+ee+"\n", "naming each on a line of its own")
	assert.FileExists(t, filepath.Join(dest, "b.txt"))
	assert.FileExists(t, filepath.Join(dest, "d.txt"), "a read the restore priced is read")
	assert.NoFileExists(t, filepath.Join(dest, "c.txt"))
	assert.NoFileExists(t, filepath.Join(dest, "e.txt"))

	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--trust-plaintext-manifest", "--skip-existing")
	assert.Error(t, err, out)
	assert.Zero(t, p.getsOf(c), "nor read, given the flag: the restore priced it in STANDARD")
	assert.Zero(t, p.getsOf(ee))
	assert.NoFileExists(t, filepath.Join(dest, "c.txt"))
	assert.Contains(t, out, "The restore didn't price the reads of 2 object(s) S3 bills each GB read of")
	assert.Contains(t, out, "\n     "+c+"\n")

	_, job = onlyJob(t)
	job.MaxRestoreCost, job.Status = 0, restore.JobStatusReady // as a restore given no cap saves it
	require.NoError(t, store.Save(job))
	uncapped := t.TempDir()
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--trust-plaintext-manifest", "--output", uncapped)
	require.NoError(t, err, out)
	assert.Contains(t, out, "The restore didn't price the reads of 2 object(s) S3 bills each GB read of, and had no "+
		"--max-restore-cost: this download reads them, which S3 bills about $", "it says what they cost")
	got, err := os.ReadFile(filepath.Join(uncapped, "c.txt"))
	require.NoError(t, err)
	assert.Equal(t, bodyC, string(got), "a restore given no cap reads what it didn't price")
	assert.FileExists(t, filepath.Join(uncapped, "e.txt"))

	_, job = onlyJob(t)
	job.ReadClasses, job.MaxRestoreCost, job.Status = nil, 100, restore.JobStatusReady // as a job saved before v0.54.0
	require.NoError(t, store.Save(job))
	legacy := t.TempDir()
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--trust-plaintext-manifest", "--output", legacy)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "didn't price", "a job that records no classes reads as before")
	assert.FileExists(t, filepath.Join(legacy, "c.txt"))
	assert.FileExists(t, filepath.Join(legacy, "e.txt"))
}

// TestRestoreJobsDownload_AFailedHEADLeavesTheJobReady pins #2465 review,
// round 2's N2: an object whose HEAD failed was withheld, so nothing is read
// unjudged, but the job was then marked failed for good, and its restore had
// to be run again. Its refusal, for an object the restore left out, was
// lost, and the file's error named a GET that wasn't sent. The job stays
// ready now, the download says to run it again, names the HEAD, and keeps
// what the restore refused. Run again once the HEADs pass, the download
// refuses that object and reads the other.
//
// Round 3's N1: the withheld read's error wrapped the HEAD's 403, so the
// extractor took it for a miss and sent a GET of each other place the
// object may be. Nothing is sent for it now. N3: b.txt was written, so the
// retry is to be run with --skip-existing, which the download says.
func TestRestoreJobsDownload_AFailedHEADLeavesTheJobReady(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	d := e.newDowngraded2148(t, "job-head-fails-2465", map[string]string{
		"a.txt": "cargoship-test 2465 a, in GLACIER_IR under the key\n",
		"b.txt": "cargoship-test 2465 b, in GLACIER outside KMS\n",
		"c.txt": "cargoship-test 2465 c, in GLACIER_IR outside KMS\n",
	})
	a, b, c := d.objects["a.txt"], d.objects["b.txt"], d.objects["c.txt"]
	e.inClassUnderKey(t, d.key, s3types.StorageClassGlacierIr, a)
	thaw := e.freeze(t, b) // rewritten outside KMS
	e.inClass(t, s3types.StorageClassGlacierIr, c)
	glacier := newGlacierProxy(t)
	p := newReadsProxy2465(t, glacier.url, e.bucket)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all", "--max-restore-cost", "100")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	store, job := onlyJob(t)
	require.Equal(t, []string{a}, job.RefusedChunkKeys)

	thaw()
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	p.failHeads(a, c)
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.Error(t, err, out)
	assert.Zero(t, p.getsOf(a), "nothing is read that wasn't judged")
	assert.Zero(t, p.getsOf(c))
	assert.FileExists(t, filepath.Join(dest, "b.txt"))
	assert.Contains(t, out, "Couldn't check 2 of the 3 object(s) this download reads, so it doesn't read them")
	assert.Contains(t, out, "\n     "+c+"\n", "naming each")
	assert.Contains(t, out, "1 of them the restore left out, as a read of each would be refused", "keeping what the restore refused")
	assert.Contains(t, out, "--trust-plaintext-manifest", "and the way past it")
	assert.ErrorContains(t, err, "not sent, as this download couldn't check the object first: HeadObject", "naming the HEAD")
	assert.ErrorContains(t, err, "so the job stays ready: run `cargoship restore jobs download "+job.ID+
		" --skip-existing` to retry, which keeps the 1 file(s) already there")
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusReady, job.Status, "the job can be downloaded again")

	p.failHeads()
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--skip-existing")
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "restore refused: ", "the object the restore left out is refused")
	assert.Zero(t, p.getsOf(a))
	assert.Positive(t, p.getsOf(c), "and the other read")
	assert.FileExists(t, filepath.Join(dest, "c.txt"))
}

// TestRestoreJobsDownload_AFailureNotARetryFailsTheJob pins #2465 review,
// round 3's N2: once an object's HEAD failed, a download that failed any
// file left the job ready, its error cleared, and said to run it again. e.txt
// was moved into GLACIER_IR after a restore given a cap priced its read in
// STANDARD, so its file fails until the restore is run again, and m.txt's
// object was deleted, so its HEAD's NotFound, at its key and at the other
// places it may be, fails its file however often the download is run. The
// job stays ready only when each file that failed is one of those whose
// objects couldn't be checked, as c.txt's, whose HEAD is denied. A missing
// object is named as missing, and isn't read.
func TestRestoreJobsDownload_AFailureNotARetryFailsTheJob(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	d := e.newDowngraded2148(t, "job-not-a-retry-2465", map[string]string{
		"b.txt": "cargoship-test 2465 b, in GLACIER outside KMS\n",
		"c.txt": "cargoship-test 2465 c, in STANDARD outside KMS, its HEAD denied\n",
		"e.txt": "cargoship-test 2465 e, in STANDARD outside KMS, then GLACIER_IR\n",
		"m.txt": "cargoship-test 2465 m, in STANDARD outside KMS, then deleted\n",
	})
	b, c, ee, m := d.objects["b.txt"], d.objects["c.txt"], d.objects["e.txt"], d.objects["m.txt"]
	e.inClass(t, s3types.StorageClassStandard, c, ee, m)
	thaw := e.freeze(t, b) // rewritten outside KMS
	glacier := newGlacierProxy(t)
	p := newReadsProxy2465(t, glacier.url, e.bucket)

	out, err := runOut(t, NewRestoreCmd(), d.url, t.TempDir(), "--region", testRegion, "--all", "--max-restore-cost", "100")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	store, job := onlyJob(t)
	require.Empty(t, job.RefusedChunkKeys)

	thaw()
	e.inClass(t, s3types.StorageClassGlacierIr, ee)
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	p.failHeads(c)
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--output", t.TempDir())
	require.Error(t, err, out)
	assert.Zero(t, p.getsOf(c))
	assert.Zero(t, p.getsOf(ee))
	assert.NotContains(t, err.Error(), "stays ready", "e.txt fails until the restore is run again")
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusFailed, job.Status)
	assert.Contains(t, job.Error, "didn't price its read", "the job keeps why")

	e.inClass(t, s3types.StorageClassStandard, ee)
	_, derr := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(m)})
	require.NoError(t, derr)
	job.Status, job.Error = restore.JobStatusReady, ""
	require.NoError(t, store.Save(job))
	readM := p.getsOf(m) // by the first download
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--output", t.TempDir())
	require.Error(t, err, out)
	assert.Equal(t, readM, p.getsOf(m), "nor is a GET sent for one that is missing")
	assert.Zero(t, p.getsOf(c))
	assert.Contains(t, out, "1 of the 4 object(s) this download reads are missing", "it says so")
	assert.Contains(t, out, "\n     "+m+"\n", "naming it")
	assert.ErrorContains(t, err, "retrying won't help")
	assert.NotContains(t, err.Error(), "stays ready", "m.txt fails however often the download is run")
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusFailed, job.Status)
	assert.Contains(t, job.Error, "missing")
}
