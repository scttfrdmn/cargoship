//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_ACaseVariantRootSaysItStartsANewDataset pins #1973 end to
// end, for a writer that reads its manifests and for one that can't. On a
// volume that compares names without case, a cycle of <dir>/data, on a
// dataset a cycle of <dir>/Data stored, starts a new dataset of the same
// directory: its heartbeat says so and names the spelling to give, which a
// reading writer's didn't at all. The next cycle of <dir>/data continues the
// new dataset, and says nothing of it.
func TestRunOneSync_ACaseVariantRootSaysItStartsANewDataset(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows root's case names no other directory (#1826)")
	}
	for _, tc := range []struct {
		name   string
		client func(e *uploadEmulator) *s3.Client
		what   string
	}{
		{"a writer that reads its manifests", func(e *uploadEmulator) *s3.Client { return e.s3 },
			"the newest version of a dataset under s3://"},
		{"a write-only writer", func(e *uploadEmulator) *s3.Client { return fleetRoleS3(e.s3, "writers/w1", nil) },
			"this writer's manifest cache holds an entry of the dataset of "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			if !caseFolded(t, base) {
				t.Skip("this volume compares names with case: Data and data are two directories")
			}
			e := newUploadEmulator(t)
			ctx := context.Background()
			recorded := filepath.Join(base, "Data")
			require.NoError(t, os.WriteFile(filepath.Join(recorded, "a.txt"), []byte("cargoship-test 1973 a\n"), 0o600))
			p := fleetCycleParams(t, e, recorded, tc.client(e))
			first, err := runOneSync(ctx, p)
			require.NoError(t, err)
			touchFile(t, recorded, "a.txt", "cargoship-test 1973 a, v2\n", time.Now().Add(-time.Hour))

			q := p
			q.sourcePath = filepath.Join(base, "data")
			res, err := runOneSync(ctx, q)
			require.NoError(t, err)
			t.Logf("parent warning: %s", res.ParentWarning)
			assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
			assert.Contains(t, res.ParentWarning, tc.what)
			assert.Contains(t, res.ParentWarning, "and this cycle backs up "+q.sourcePath+". On this machine the two "+
				"are one directory")
			assert.Contains(t, res.ParentWarning, "Give the source as "+recordedRoot(recorded)+" (the SOURCE_DIR")
			vs := deletionTestVersions(t, e, p.prefix)
			require.Len(t, vs, 2)
			assert.NotEqual(t, first.Result.UploadID, vs[1].DatasetID, "a new dataset of the same directory")

			touchFile(t, recorded, "a.txt", "cargoship-test 1973 a, v3\n", time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, q)
			require.NoError(t, err)
			t.Logf("parent warning: %s", res.ParentWarning)
			assert.Equal(t, manifest.SyncTypeIncremental, res.SyncType, "the next cycle continues the new dataset")
			assert.NotContains(t, res.ParentWarning, "#1973")
		})
	}
}

// syncStreams1973 runs `sync` with args and returns what it wrote to stdout
// and to stderr, apart.
func syncStreams1973(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	c := NewSyncCmd()
	c.SetArgs(args)
	c.SilenceUsage = true
	stderr = captureStderr(t, func() { stdout = captureStdout(t, func() { err = c.Execute() }) })
	return stdout, stderr, err
}

// TestSync_ACaseVariantRootSaysItStartsANewDataset is #1973 for `sync`: a
// sync of <dir>/data, on a dataset a sync of <dir>/Data stored, on a volume
// that compares names without case, starts a new dataset of the same
// directory, and now says so, which it didn't, and names the spelling to
// give. It says so on stderr, not stdout, even under --quiet (#2034 review
// L2). The next sync of <dir>/data continues the new dataset, and says
// nothing of it.
func TestSync_ACaseVariantRootSaysItStartsANewDataset(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows root's case names no other directory (#1826)")
	}
	for _, flags := range [][]string{nil, {"--quiet"}} {
		t.Run(strings.Join(append([]string{"sync"}, flags...), " "), func(t *testing.T) {
			base := t.TempDir()
			if !caseFolded(t, base) {
				t.Skip("this volume compares names with case: Data and data are two directories")
			}
			e := newUploadEmulator(t)
			const prefix = "case-1973"
			run := func(src string) (stdout, stderr string) {
				t.Helper()
				args := append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion}, flags...)
				stdout, stderr, err := syncStreams1973(t, args...)
				require.NoError(t, err, stdout+stderr)
				t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
				return stdout, stderr
			}
			recorded, given := filepath.Join(base, "Data"), filepath.Join(base, "data")
			require.NoError(t, os.WriteFile(filepath.Join(recorded, "a.txt"), []byte("cargoship-test 1973 a\n"), 0o600))
			run(recorded)
			touchFile(t, recorded, "a.txt", "cargoship-test 1973 a, v2\n", time.Now().Add(-time.Hour))

			stdout, stderr := run(given)
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			assert.Contains(t, stderr, "⚠️  upload "+vs[0].UploadID+", the newest version of a dataset under s3://"+
				e.bucket+"/"+prefix+", records its source root as "+recordedRoot(recorded)+", and this sync backs up "+
				recordedRoot(given)+". On this machine the two are one directory")
			assert.Contains(t, stderr, "So this sync uploads every file again as a new dataset of "+recordedRoot(given))
			assert.Contains(t, stderr, "Give the source as "+recordedRoot(recorded)+" (the SOURCE_DIR")
			assert.NotContains(t, stdout, "#1973", "the note is on stderr")
			assert.NotEqual(t, vs[0].DatasetID, vs[1].DatasetID, "a new dataset of the same directory")

			touchFile(t, recorded, "a.txt", "cargoship-test 1973 a, v3\n", time.Now().Add(-time.Hour))
			stdout, stderr = run(given)
			vs = deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 3)
			assert.Equal(t, manifest.SyncTypeIncremental, vs[2].SyncType, "the next sync continues the new dataset")
			assert.NotContains(t, stdout+stderr, "#1973")
		})
	}
}
