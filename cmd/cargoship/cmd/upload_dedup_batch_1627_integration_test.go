//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUpload_DedupABatchOfDuplicates pins #1627's second item. The scan
// hands files to the chunker 1000 at a time, and --enable-dedup takes a
// file whose content an earlier one has out of its batch. A batch of
// duplicates alone left nothing to chunk, and the upload failed with
// "failed to group files into chunks: no files to chunk". It is recorded
// now, each file as a duplicate of the first, and restores.
func TestUpload_DedupABatchOfDuplicates(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "dedup-batch-1627"
	const n = 1200 // a first batch of 1000, then one of 200 duplicates
	src := t.TempDir()
	const body = "cargoship-test 1627: the same content in every file\n"
	for i := 0; i < n; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%04d.txt", i)), []byte(body), 0o600))
	}
	out, err := e.upload(t, src, prefix, "--enable-dedup", "--direct-upload=false")
	require.NoError(t, err, "a batch of duplicates is no failure:\n%s", out)

	id := e.newUploadID(t, prefix)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	assert.Len(t, m.Files, n, "every file is recorded")
	dups := 0
	for _, f := range m.Files {
		if f.IsDuplicate {
			dups++
		}
	}
	assert.Equal(t, n-1, dups, "all but the first are duplicates")

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, dest, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	for _, name := range []string{"f0000.txt", "f0999.txt", "f1000.txt", fmt.Sprintf("f%04d.txt", n-1)} {
		got, rerr := os.ReadFile(filepath.Join(dest, name))
		if assert.NoError(t, rerr, "%s restores", name) {
			assert.Equal(t, body, string(got), name)
		}
	}

	// #1834: `verify --deep` checks every file at the location its entry
	// records, the duplicates' included, which PatchDuplicateLocations fills
	// in from the first file's. A restore by S3 key doesn't need their chunk
	// IDs; the verify does.
	out, err = runOut(t, NewVerifyCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--deep")
	require.NoError(t, err, out)
}
