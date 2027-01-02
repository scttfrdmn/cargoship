package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRemovedFlags_3169AreUnknown pins #3169. balance --repair, and the
// --accept-unresolved of balance, delete and dataset prune, detected or
// repaired what a balance from v0.31.0 to v0.51.1 did to a compacted
// version (#1940). The format floor (#3166) refuses every manifest a release
// before v0.58.0 wrote, so no manifest this release reads can hold that
// damage, and the flags are gone: each is cobra's unknown flag, a usage
// error (exit 2), refused before anything is read.
func TestRemovedFlags_3169AreUnknown(t *testing.T) {
	ignoredFlagsEnv(t)
	upload := "s3://b/p/uploads/u1"
	for _, tt := range []struct {
		name string
		args []string
		flag string
	}{
		{"balance --repair", []string{"balance", upload, "--repair"}, "--repair"},
		{"balance --repair --execute", []string{"balance", upload, "--repair", "--execute"}, "--repair"},
		{"balance --execute --accept-unresolved", []string{"balance", upload, "--execute", "--yes",
			"--accept-unresolved"}, "--accept-unresolved"},
		{"balance --dry-run --accept-unresolved", []string{"balance", upload, "--dry-run", "--accept-unresolved"},
			"--accept-unresolved"},
		{"delete --accept-unresolved", []string{"delete", upload, "--yes", "--accept-unresolved"}, "--accept-unresolved"},
		{"dataset prune --accept-unresolved", []string{"dataset", "prune", "s3://b/p", "--dataset-id", "d",
			"--keep-last", "1", "--accept-unresolved"}, "--accept-unresolved"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runRootAll(t, tt.args...)
			require.Error(t, err, "accepted:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "exit code for %v\n%s", err, out)
			assert.Contains(t, err.Error(), "unknown flag: "+tt.flag)
		})
	}
}
