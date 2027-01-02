package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipValidateConfigHelp_SourceDeletionIsNoWidening pins #2883:
// validate-config's help said turning on source deletion
// (delete_after_archive) is a widening that needs allow_scope_expansion.
// Since #2699 it isn't, as no agent reads the key, and --baseline --strict
// passes such a config. The help no longer says otherwise.
func TestGhostshipValidateConfigHelp_SourceDeletionIsNoWidening(t *testing.T) {
	help := helpOf(findCmd(t, NewRootCmd(&bytes.Buffer{}), "ghostship validate-config"))
	assert.NotContains(t, help, "source deletion", "the help lists source deletion as a widening")
	assert.NotContains(t, help, "reads or deletes", "the help says a widening is of what a writer deletes")

	box := func(version int, deleteAfter bool) string {
		return fmt.Sprintf("id: nas-1\nversion: %d\ns3_config:\n  bucket: my-bucket\nwatch_paths:\n  - path: /data\n"+
			"archival_rules:\n  - name: r1\n    file_pattern: \"*.log\"\n    delete_after_archive: %t\n", version, deleteAfter)
	}
	dir := t.TempDir()
	base, next := filepath.Join(dir, "base.yaml"), filepath.Join(dir, "next.yaml")
	require.NoError(t, os.WriteFile(base, []byte(floored(box(1, false))), 0o600))
	require.NoError(t, os.WriteFile(next, []byte(floored(box(2, true))), 0o600))
	out, err := runGhostship(t, "validate-config", next, "--baseline", base, "--strict")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "WIDENS-SCOPE")
}
