package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/migration"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestNewMigrateInterruptedError_ManifestMayLand pins #3160 in unit: a
// signal that stopped the write of a migration's final manifest, which S3
// may yet store, said to `cargoship delete` the upload, which removed what
// the manifest then names, and without --keep-temp removed its resume
// state. The way on is `cargoship resume`, which deletes nothing, then the
// removal of the extracted files, and the state is kept.
func TestNewMigrateInterruptedError_ManifestMayLand(t *testing.T) {
	const id = "20261231-3160"
	stopped := &migration.InterruptedUploadError{UploadID: id, Cause: context.Canceled,
		Manifest: &pipeline.ManifestWriteInterruptedError{Bucket: "b", Key: "p/uploads/" + id + "/manifest.json.gz",
			Err: context.Canceled}}
	for _, c := range []struct {
		name   string
		err    error
		remove string // what the error says to remove
	}{
		{"the files kept", &migration.KeptFilesError{Dir: "/x/cargoship-migrate-3160",
			Err: fmt.Errorf("upload failed: %w", stopped)}, "Then remove /x/cargoship-migrate-3160."},
		{"no directory named", fmt.Errorf("upload failed: %w", stopped), "Then remove the extracted files."},
	} {
		t.Run(c.name, func(t *testing.T) {
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, Bucket: "b", Prefix: "p",
				Settings: &resume.UploadSettings{}}))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

			err := newMigrateInterruptedError(syscall.SIGINT, c.err)
			var interrupted *InterruptedError
			require.True(t, errors.As(err, &interrupted), "%v", err)
			assert.Equal(t, id, interrupted.UploadID)
			assert.Equal(t, ExitInterrupted, ExitCode(err))
			assert.ErrorContains(t, err, "migration interrupted by SIGINT as it wrote the final manifest of upload "+id+
				", which S3 may yet store")
			assert.ErrorContains(t, err, "Run `cargoship resume "+id+"`: it writes the manifest from the kept files")
			assert.ErrorContains(t, err, c.remove)
			assert.ErrorContains(t, err, "Don't delete the upload")
			assert.NotContains(t, err.Error(), "`cargoship delete`")
			assert.NotContains(t, err.Error(), "--keep-temp kept")
			assert.NotContains(t, err.Error(), "can't be resumed")
			assert.NotContains(t, err.Error(), "--resume", "migrate has no --resume flag")
			assert.True(t, resume.StateExists(id), "the resume state is kept, for `cargoship resume`")
		})
	}
}
