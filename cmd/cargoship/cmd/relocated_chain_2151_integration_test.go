//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// writers2151 are the two ways a version is written onto a relocated copy:
// a sync of the source to the copy's prefix, which finds the copy as its
// previous version, and an incremental upload naming it.
var writers2151 = []struct {
	name  string
	write func(t *testing.T, e *uploadEmulator, src, prefix, parent string) error
}{
	{name: "sync", write: func(t *testing.T, e *uploadEmulator, src, prefix, _ string) error {
		return e.sync(t, src, prefix)
	}},
	{name: "upload --incremental", write: func(t *testing.T, e *uploadEmulator, src, prefix, parent string) error {
		out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, parent))
		if err != nil {
			return fmt.Errorf("%w\n%s", err, out)
		}
		return nil
	}},
}

// TestRelocatedChain_AVersionBuiltOnACopyRestoresTheParentsFiles pins #2151.
// V1 is uploaded to x, recording each direct file's key under x
// (x/uploads/V1/files/old.txt), and copied to y, where its manifest still
// records x. A sync of the source to y, or an incremental upload naming V1,
// writes V2 there on it. The merged view of V2's chain took V2's prefix, y,
// and dropped the one V1's entries were recorded under, so it resolved
// old.txt's key under y, at y/x/uploads/V1/files/old.txt, which was never
// written: V2's restore --all and verify --deep failed, and the writer said
// nothing. Each entry is now read by the prefix its own version recorded,
// re-rooted at y, as V1 read on its own is. With the original deleted
// after the copy, the restore can only have read the copy. A chunked copy,
// whose chunk keys are relative, was never affected, and a chain at one
// prefix is read as it was.
func TestRelocatedChain_AVersionBuiltOnACopyRestoresTheParentsFiles(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           string // the upload flag V1 is stored with
		relocated      bool   // V1 is copied from x to y, and V2 written at y
		deleteOriginal bool
	}{
		{name: "a direct copy", mode: "--force-direct-upload", relocated: true},
		{name: "a direct copy whose original is deleted", mode: "--force-direct-upload", relocated: true, deleteOriginal: true},
		{name: "a chunked copy whose original is deleted", mode: "--direct-upload=false", relocated: true, deleteOriginal: true},
		{name: "a direct chain at one prefix", mode: "--force-direct-upload"},
	} {
		for _, w := range writers2151 {
			t.Run(tc.name+", "+w.name, func(t *testing.T) {
				e := newUploadEmulator(t)
				top := fmt.Sprintf("reloc-2151-%d", time.Now().UnixNano())
				x, y := top+"/x", top+"/y"
				if !tc.relocated {
					x = y
				}
				v1, v2 := relocatedChain2151(t, e, x, y, tc.mode, tc.relocated, tc.deleteOriginal, w.write)
				if tc.mode == "--direct-upload=false" {
					m1 := e.manifest2151(t, y, v1)
					require.NotEmpty(t, m1.Chunks, "V1 is chunked")
				}
				e.assertRestores2151(t, y, v2)
			})
		}
	}
}

// relocatedChain2151 stores V1 of a source holding old.txt under x with mode,
// copies it to y when relocated, deleting the original when asked, adds
// new.txt to the source, and writes V2 on V1 at y with write. It returns
// both upload IDs.
func relocatedChain2151(t *testing.T, e *uploadEmulator, x, y, mode string, relocated, deleteOriginal bool,
	write func(t *testing.T, e *uploadEmulator, src, prefix, parent string) error) (v1, v2 string) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2151 old\n"})
	v1 = e.uploadedIDWith(t, src, x, mode)
	if relocated {
		e.copyUploadToPrefix(t, x, v1, y)
	}
	if deleteOriginal {
		e.deleteKeys(t, e.keys(t, x)...)
		require.Empty(t, e.keys(t, x), "the original is gone")
	}
	require.NoError(t, os.WriteFile(filepath.Join(src, "new.txt"), []byte("cargoship-test 2151 new\n"), 0o600))
	require.NoError(t, write(t, e, src, y, v1))
	return v1, e.newUploadID(t, y, v1)
}

// manifest2151 is upload id's manifest under prefix.
func (e *uploadEmulator) manifest2151(t *testing.T, prefix, id string) *manifest.Manifest {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	return m
}

// assertRestores2151 checks that upload v2 under prefix restores old.txt and
// new.txt with their bodies, and passes verify --deep.
func (e *uploadEmulator) assertRestores2151(t *testing.T, prefix, v2 string) {
	t.Helper()
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
	assert.NoError(t, err, "restore --all of V2:\n%s", out)
	assert.Equal(t, map[string]string{"old.txt": "cargoship-test 2151 old\n", "new.txt": "cargoship-test 2151 new\n"},
		snapshotTree(t, dest), "V2 restores V1's file and its own:\n%s", out)
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	assert.NoError(t, err, "verify --deep of V2:\n%s", out)
}
