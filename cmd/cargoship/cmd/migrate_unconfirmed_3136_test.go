package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/migration"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestUnconfirmedMigration pins the #3136 review's third finding, in unit:
// a migration whose upload's final manifest may or may not be stored says to
// `cargoship resume` the upload, which deletes nothing, then to remove the
// directory that keeps the extracted files, and not to delete the upload. It
// said to `cargoship delete` it if `cargoship verify` didn't find it stored,
// which removed what a manifest S3 stored after the read then named. Any
// other failure isn't one.
func TestUnconfirmedMigration(t *testing.T) {
	unconfirmed := &migration.UnconfirmedUploadError{UploadID: "20261231-3136", Err: &pipeline.ManifestUnconfirmedError{
		Bucket: "b", Key: "p/uploads/20261231-3136/manifest.json.gz", WriteErr: errors.New("cargoship-test 3136: write")}}
	for _, c := range []struct {
		name   string
		err    error
		remove string // what the error says to remove
	}{
		{"the files kept", &migration.KeptFilesError{Dir: "/x/cargoship-migrate-3136",
			Err: fmt.Errorf("upload failed: %w", unconfirmed)}, "Then remove /x/cargoship-migrate-3136."},
		{"no directory named", fmt.Errorf("upload failed: %w", unconfirmed), "Then remove the extracted files."},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := unconfirmedMigration(c.err)
			require.Error(t, err)
			assert.ErrorIs(t, err, c.err)
			assert.ErrorContains(t, err, "may yet appear")
			assert.ErrorContains(t, err, "Run `cargoship resume 20261231-3136`: it writes the manifest from the kept files")
			assert.ErrorContains(t, err, c.remove)
			assert.ErrorContains(t, err, "Don't delete the upload")
			assert.ErrorContains(t, err, "a second upload")
			assert.NotContains(t, err.Error(), "`cargoship delete`")
			assert.NotContains(t, err.Error(), "cargoship verify")
		})
	}
	assert.NoError(t, unconfirmedMigration(errors.New("cargoship-test 3136: extraction failed")))
	assert.NoError(t, unconfirmedMigration(nil))
}
