//go:build integration

package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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
// as if each were about to write. Each refuses before it prints anything:
// the refusal, the error the command returns, is all it says. Since #3171
// the refusal is every command's, a dry run's too, at the start of the run.
func TestBudgetCheckedCommands_RefuseConfigBudgetsBeforeAnyOutput(t *testing.T) {
	path := unparseableConfigHome(t, "cost_control:\n  max_monthly_budget: 500\n")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test file budgets 2217\n", "b/c.txt": "cargoship-test 2217\n"})
	legacy := fmt.Sprintf("legacy/file-budget-2217-%d.tar.gz", time.Now().UnixNano())
	putLegacyArchive(t, e, legacy, migrateSource("file-budget-2217"))
	dest := func(prefix string) string { return "s3://" + e.bucket + "/" + prefix }

	for _, tc := range []struct {
		name string
		args func(t *testing.T, prefix string) []string
	}{
		{"upload", func(_ *testing.T, prefix string) []string {
			return []string{"upload", src, dest(prefix), "--region", testRegion}
		}},
		{"sync", func(_ *testing.T, prefix string) []string {
			return []string{"sync", src, dest(prefix), "--region", testRegion}
		}},
		{"sync --dry-run", func(_ *testing.T, prefix string) []string {
			return []string{"sync", src, dest(prefix), "--region", testRegion, "--dry-run"}
		}},
		{"resume", func(t *testing.T, prefix string) []string {
			id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
			abs, err := filepath.Abs(src)
			require.NoError(t, err)
			require.NoError(t, resume.SaveState(&resume.UploadState{
				UploadID: id, StartTime: time.Now().Add(-time.Hour), LastSave: time.Now(),
				SourceDir: abs, Bucket: e.bucket, Prefix: manifest.NormalizePrefix(prefix), Region: testRegion,
				StorageClass: "STANDARD", TotalFiles: 2, TotalBytes: 52, CompletedFiles: 1, CompletedBytes: 33,
				Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: resume.TransferModeDirect},
			}))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })
			return []string{"resume", id}
		}},
		{"create upload", func(_ *testing.T, prefix string) []string {
			return []string{"create", "upload", src, "--prefix", prefix, "--bucket", e.bucket, "--region", testRegion,
				"--progress-format", "text", "--workers", "2"}
		}},
		{"migrate", func(t *testing.T, prefix string) []string {
			return []string{"migrate", dest(legacy), dest(prefix), "--region", testRegion, "--temp-dir", t.TempDir(),
				"--shard-count", "2"}
		}},
		{"ghostship run", func(_ *testing.T, prefix string) []string {
			return []string{"ghostship", "run", src, dest(prefix), "--writer-id", "file-budget-2217", "--once",
				"--region", testRegion}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("file-budget-2217-%d", time.Now().UnixNano())
			var buf bytes.Buffer
			out, err := allOutput(t, NewRootCmd(&buf), tc.args(t, prefix)...)
			out += buf.String()
			require.Error(t, err, "%s must refuse while the config file sets a budget it doesn't read", tc.name)
			assert.True(t, errors.Is(err, ErrUsage), "a usage error, exit 2: %v", err)
			assert.Contains(t, err.Error(), "cost_control.max_monthly_budget (line 2)")
			said := strings.TrimSpace(withoutConfigNotice(out, path))
			assert.Empty(t, said, "the refusal is all %s says: it printed\n%s", tc.name, said)
			assert.Empty(t, e.keys(t, prefix), "nothing may be written")
		})
	}
}

// withoutConfigNotice is out without the lines every command's start prints
// of the config file at path (initConfig): that it is used, and any warning
// of it.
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
