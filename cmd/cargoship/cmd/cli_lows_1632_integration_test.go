//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestGhostshipRun_FlagModeDeletionGuardOptIns pins #1632 item 3: a
// single-source agent, `ghostship run SOURCE_DIR S3_URL`, refused an empty
// source or a cycle deleting most files (#1450) and could only be told
// otherwise by moving to a config file, whose watch path sets
// allow_empty_source or max_delete_percent. Its refusal even named those
// config keys. It now takes --allow-empty-source and --max-delete-percent,
// and its refusals name them.
func TestGhostshipRun_FlagModeDeletionGuardOptIns(t *testing.T) {
	e := newUploadEmulator(t)
	cache := t.TempDir()
	const base = "flag-mode"
	prefix := pipeline.WriterPrefix(base, "w1")
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n",
		"c.txt": "cargoship-test c\n", "d.txt": "cargoship-test d\n",
	})
	run := func(extra ...string) (string, error) {
		t.Helper()
		args := []string{"run", src, "s3://" + e.bucket + "/" + base, "--writer-id", "w1", "--once", "--ignore-budget",
			"--region", testRegion, "--track-deletes", "--manifest-cache-dir", cache}
		return runGhostship(t, append(args, extra...)...)
	}

	out, err := run()
	require.NoError(t, err, out)
	require.Len(t, deletionTestVersions(t, e, prefix), 1)

	// 3 of 4 files deleted is over the default cap of 50%.
	for _, f := range []string{"b.txt", "c.txt", "d.txt"} {
		require.NoError(t, os.Remove(filepath.Join(src, f)))
	}
	out, err = run()
	require.Error(t, err, "a cycle deleting 75%% of the files must be refused:\n%s", out)
	assert.Contains(t, err.Error(), "--max-delete-percent", "the refusal names the flag that lifts the cap")
	assert.NotContains(t, err.Error(), "in the config", "there is no config in flag mode")
	require.Len(t, deletionTestVersions(t, e, prefix), 1, "a refused cycle records nothing")

	out, err = run("--max-delete-percent", "75")
	require.NoError(t, err, "--max-delete-percent 75 lets it through:\n%s", out)
	require.Len(t, deletionTestVersions(t, e, prefix), 2)

	// An empty source, as an unmounted share looks.
	emptyDir(t, src)
	out, err = run()
	require.Error(t, err, "an empty source must be refused:\n%s", out)
	assert.Contains(t, err.Error(), "holds no files")
	assert.Contains(t, err.Error(), "--allow-empty-source", "the refusal names the flag that allows it")
	assert.NotContains(t, err.Error(), "in the config", "there is no config in flag mode")

	out, err = run("--allow-empty-source")
	require.NoError(t, err, "--allow-empty-source lets it through:\n%s", out)
	versions := deletionTestVersions(t, e, prefix)
	require.Len(t, versions, 3)
	assert.Empty(t, effectivePaths(t, e, prefix, versions[2]))
}
