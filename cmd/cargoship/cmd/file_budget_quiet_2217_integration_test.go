//go:build integration

package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestBudgetCheckedCommands_RefuseConfigBudgetsBeforeAnyOutput pins #2217
// item 3: a budget in the config file refuses each budget-checked command,
// exit 2 (#1694), but upload printed its whole configuration and shard
// analysis first, sync its scan and delta, and resume the upload's state,
// as if each were about to write. Each now refuses before it prints
// anything: the refusal, the error the command returns, is all it says.
func TestBudgetCheckedCommands_RefuseConfigBudgetsBeforeAnyOutput(t *testing.T) {
	path := unparseableConfigHome(t, "cost_control:\n  max_monthly_budget: 500\n")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test file budgets 2217\n", "b/c.txt": "cargoship-test 2217\n"})
	legacy := fmt.Sprintf("legacy/file-budget-2217-%d.tar.gz", time.Now().UnixNano())
	putLegacyArchive(t, e, legacy, migrateSource("file-budget-2217"))

	for _, tc := range []struct {
		name   string
		action string
		run    func(t *testing.T, prefix string) (string, error)
	}{
		{"upload", "upload", func(t *testing.T, prefix string) (string, error) {
			return allOutput(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
		}},
		{"sync", "sync", func(t *testing.T, prefix string) (string, error) {
			return allOutput(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
		}},
		{"resume", "resume", func(t *testing.T, prefix string) (string, error) {
			id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
			abs, err := filepath.Abs(src)
			require.NoError(t, err)
			require.NoError(t, resume.SaveState(&resume.UploadState{
				UploadID: id, StartTime: time.Now().Add(-time.Hour), LastSave: time.Now(),
				SourceDir: abs, Bucket: e.bucket, Prefix: manifest.NormalizePrefix(prefix), Region: testRegion,
				StorageClass: "STANDARD", TotalFiles: 2, TotalBytes: 52, CompletedFiles: 1, CompletedBytes: 33,
				Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: resume.TransferModeDirect},
			}))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id) })
			root := &cobra.Command{Use: "cargoship"}
			root.AddCommand(NewResumeCmd())
			return allOutput(t, root, "resume", id)
		}},
		{"create upload", "upload", func(t *testing.T, prefix string) (string, error) {
			return allOutput(t, NewCreatePipelineCmd(), src, "--prefix", prefix, "--bucket", e.bucket, "--region", testRegion,
				"--progress-format", "text", "--workers", "2")
		}},
		{"migrate", "migrate", func(t *testing.T, prefix string) (string, error) {
			return allOutput(t, NewMigrateCmd(), "s3://"+e.bucket+"/"+legacy, "s3://"+e.bucket+"/"+prefix,
				"--region", testRegion, "--temp-dir", t.TempDir(), "--shard-count", "2")
		}},
		{"ghostship run", "run", func(t *testing.T, prefix string) (string, error) {
			return allOutput(t, NewGhostshipCmd(), "run", src, "s3://"+e.bucket+"/"+prefix,
				"--writer-id", "file-budget-2217", "--once", "--region", testRegion)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("file-budget-2217-%d", time.Now().UnixNano())
			out, err := tc.run(t, prefix)
			require.Error(t, err, "%s must refuse while the config file sets a budget it doesn't read", tc.name)
			assert.True(t, errors.Is(err, ErrUsage), "a usage error, exit 2: %v", err)
			assert.Contains(t, err.Error(), "refusing to "+tc.action)
			said := strings.TrimSpace(withoutConfigNotice(out, path))
			assert.Empty(t, said, "the refusal is all %s says: it printed\n%s", tc.name, said)
			assert.Empty(t, e.keys(t, prefix), "nothing may be written")
		})
	}

	// A dry run writes nothing, so it was never gated, and still isn't
	// refused: what it prints is what it is for.
	prefix := fmt.Sprintf("file-budget-2217-dry-%d", time.Now().UnixNano())
	out, err := allOutput(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--dry-run")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Dry run")
	assert.Empty(t, e.keys(t, prefix))
}

// withoutConfigNotice is out without the lines every command's start prints
// of the config file at path (initConfig): that it is used, and the warnings
// of the keys in it that nothing reads, cost_control's among them.
func withoutConfigNotice(out, path string) string {
	var kept []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Using config file: ") || strings.HasPrefix(line, "Warning: "+path) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// allOutput runs c with args and returns everything it wrote: to its own
// out and err, and to os.Stdout and os.Stderr, where the commands print most
// of what they say. The error it returns isn't printed (SilenceErrors), so
// the output is what the command said besides it.
func allOutput(t *testing.T, c *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c.SetArgs(args)
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage, c.SilenceErrors = true, true
	var err error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { err = c.Execute() })
	})
	return out.String() + stdout + stderr, err
}
