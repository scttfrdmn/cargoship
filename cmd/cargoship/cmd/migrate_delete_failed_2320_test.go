package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/migration"
)

// TestMigrateFailure_AFailedDeleteOfTheOriginalExits1 pins #2320's review:
// `migrate --delete-original` whose delete of the original failed exited 0.
// It exits 1 now, and says the migration itself is stored and only the delete
// failed.
func TestMigrateFailure_AFailedDeleteOfTheOriginalExits1(t *testing.T) {
	err := migrateFailure(&migration.MigrateResult{
		UploadID: "20261214-2320", OriginalDeleteFailed: "failed to delete original archive: AccessDenied",
	}, "s3://b/legacy/a.tar.gz", "s3://b/migrated")
	require.Error(t, err)
	assert.Equal(t, ExitError, ExitCode(err))
	for _, want := range []string{
		"migration stored s3://b/legacy/a.tar.gz as upload 20261214-2320 under s3://b/migrated",
		"the original archive wasn't deleted: failed to delete original archive: AccessDenied",
		"The migration itself is complete",
	} {
		assert.Contains(t, err.Error(), want)
	}

	assert.NoError(t, migrateFailure(&migration.MigrateResult{Success: true}, "s3://b/a", "s3://b/m"))
}
