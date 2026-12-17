//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// chunked2482 uploads files under prefix with create upload, in chunks of
// 5 MB, which puts each file of over 5 MB in a chunk of its own, and returns
// its URL and each file's chunk key.
func (e *uploadEmulator) chunked2482(t *testing.T, prefix string, files map[string][]byte) (string, map[string]string) {
	t.Helper()
	src := t.TempDir()
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), body, 0o600))
	}
	out, err := e.createUpload(t, src, "--prefix", prefix, "--chunk-size-mb", "5")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]
	require.Len(t, m.Chunks, len(files), "a chunk for each file: %+v", m.Chunks)
	listed := chunkKeysOf(e.keys(t, prefix+"/uploads/"+m.UploadID))
	chunks := map[string]string{}
	for _, f := range m.Files {
		for _, c := range m.Chunks {
			if c.ID != f.ChunkID {
				continue
			}
			for _, k := range listed {
				if k == c.S3Key || strings.HasSuffix(k, "/"+c.S3Key) {
					chunks[filepath.Base(f.Path)] = k
				}
			}
		}
	}
	require.Len(t, chunks, len(files), "each file's chunk: %v", chunks)
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + m.UploadID, chunks
}

// TestRestoreJobsDownload_AKeptFilesChunkIsntReadUnpriced pins #2482, from
// #2465's review (N5): f0.dat's chunk held only f0.dat, which --skip-existing
// kept, so the download didn't HEAD the chunk, and f0.dat was removed while
// the HEADs ran, so BatchRestore read the chunk, moved since the restore into
// GLACIER_IR. The restore had no --max-restore-cost, and of a chunk whose
// read it didn't price, the download says what S3 bills for the read; of
// this one it said nothing, and read it. f0.dat fails, unread, now, and the
// job stays ready. Run again, the chunk is judged by its HEAD, its price
// said, and read.
func TestRestoreJobsDownload_AKeptFilesChunkIsntReadUnpriced(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	body := func(name string) []byte {
		line := "cargoship-test 2482 " + name + " "
		return []byte(strings.Repeat(line, (6<<20)/len(line)+1)[:6<<20])
	}
	f0 := body("f0, kept, then removed during the HEADs, its chunk in GLACIER_IR by then")
	src, chunks := e.chunked2482(t, "kept-chunk-2482", map[string][]byte{"f0.dat": f0,
		"f1.dat": body("f1, in GLACIER")})
	a, b := chunks["f0.dat"], chunks["f1.dat"]
	thaw := e.freeze(t, b)
	glacier := newGlacierProxy(t)
	p := newHeadHookProxy2475(t, glacier.url, e.bucket)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), src, dest, "--region", testRegion, "--all")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	store, job := onlyJob(t)
	require.Zero(t, job.MaxRestoreCost, "the restore had no cap")
	require.ElementsMatch(t, []string{a, b}, job.ChunkKeys)

	kept := filepath.Join(dest, "f0.dat")
	require.NoError(t, os.WriteFile(kept, []byte("a local copy of f0.dat\n"), 0o600))
	e.inClass(t, s3types.StorageClassGlacierIr, a) // as a lifecycle rule moves it
	thaw()
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	removed := p.removeOnHead(b, kept)
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--skip-existing")
	require.NoError(t, removed(), "the hook ran, and removed f0.dat during the HEADs")
	assert.Error(t, err, out)
	assert.Zero(t, p.getsOf(a), "GETs of f0.dat's chunk, which no HEAD judged, nor its price said")
	assert.NotContains(t, out, "didn't price")
	assert.ErrorContains(t, err, "f0.dat: "+manifest.ErrKeptGone.Error())
	assert.NoFileExists(t, kept)
	assert.FileExists(t, filepath.Join(dest, "f1.dat"))
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusReady, job.Status, "the download can be run again")

	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--skip-existing")
	require.NoError(t, err, out)
	assert.Contains(t, out, "The restore didn't price the reads of 1 object(s) S3 bills each GB read of, and had no "+
		"--max-restore-cost: this download reads them, which S3 bills about $", "the chunk is judged by its HEAD")
	assert.Contains(t, out, ":\n     "+a+"\n")
	assert.Positive(t, p.getsOf(a), "and read")
	got, err := os.ReadFile(kept)
	require.NoError(t, err)
	assert.Equal(t, f0, got)
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusComplete, job.Status)
}
