package migration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestExtractedFiles_Kept pins the #3136 review's third finding: a
// migration whose upload's final manifest may or may not be stored keeps
// its extracted files, KeepTemp or not, so `cargoship resume` can finish
// the upload, and names their directory (KeptFilesError), as a failure with
// KeepTemp does (#2314 review). Any other failure without KeepTemp is its
// own, and the files are removed.
func TestExtractedFiles_Kept(t *testing.T) {
	unconfirmed := fmt.Errorf("upload failed: %w", &UnconfirmedUploadError{UploadID: "u-3136",
		Err: &pipeline.ManifestUnconfirmedError{Bucket: "b", Key: "p/uploads/u-3136/manifest.json.gz",
			WriteErr: errors.New("cargoship-test 3136: write")}})
	other := errors.New("cargoship-test 3136: upload failed")
	// #3160: a cancel that stopped the write of the final manifest, which
	// S3 may yet store, and one that stopped the upload elsewhere.
	atTheManifest := fmt.Errorf("upload failed: %w", &InterruptedUploadError{UploadID: "u-3160", Cause: context.Canceled,
		Manifest: &pipeline.ManifestWriteInterruptedError{Bucket: "b", Key: "p/uploads/u-3160/manifest.json.gz",
			Err: context.Canceled}})
	stopped := fmt.Errorf("upload failed: %w", &InterruptedUploadError{UploadID: "u-3160", Cause: context.Canceled})
	for _, c := range []struct {
		name     string
		keepTemp bool
		err      error
		wantKept bool
	}{
		{"KeepTemp, a failure of its own", true, other, true},
		{"KeepTemp, an unconfirmed manifest", true, unconfirmed, true},
		{"an unconfirmed manifest", false, unconfirmed, true},
		{"a failure of its own", false, other, false},
		{"interrupted as it wrote the final manifest", false, atTheManifest, true},
		{"interrupted elsewhere", false, stopped, false},
		{"KeepTemp, interrupted elsewhere", true, stopped, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &extractedFiles{dir: "/x/cargoship-migrate-3136", keep: c.keepTemp}
			err := f.kept(c.err)
			assert.ErrorIs(t, err, c.err)
			assert.Equal(t, c.wantKept, f.keep, "the files are kept, and remove leaves them")
			var kept *KeptFilesError
			if assert.Equal(t, c.wantKept, errors.As(err, &kept)) && c.wantKept {
				assert.Equal(t, f.dir, kept.Dir)
			}
		})
	}
}

// TestExtractedFiles_Remove: the extracted files are removed unless they
// are kept, and a removal that failed is recorded in the result.
func TestExtractedFiles_Remove(t *testing.T) {
	extract := func(t *testing.T, parent string) string {
		t.Helper()
		dir := filepath.Join(parent, "cargoship-migrate-3136")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "a.txt"), []byte("cargoship-test 3136\n"), 0o600))
		return dir
	}
	t.Run("removed", func(t *testing.T) {
		dir := extract(t, t.TempDir())
		result := &MigrateResult{}
		(&extractedFiles{dir: dir}).remove(result)
		assert.NoDirExists(t, dir)
		assert.Empty(t, result.Errors)
	})
	t.Run("kept", func(t *testing.T) {
		dir := extract(t, t.TempDir())
		result := &MigrateResult{}
		(&extractedFiles{dir: dir, keep: true}).remove(result)
		assert.FileExists(t, filepath.Join(dir, "sub", "a.txt"))
		assert.Empty(t, result.Errors)
	})
	t.Run("the removal fails", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a directory whose entries can't be removed: a read-only one on Unix, not as root")
		}
		parent := t.TempDir()
		dir := extract(t, parent)
		require.NoError(t, os.Chmod(parent, 0o500))
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
		result := &MigrateResult{}
		(&extractedFiles{dir: dir}).remove(result)
		require.Len(t, result.Errors, 1)
		assert.ErrorContains(t, result.Errors[0], "cleanup: ")
	})
}
