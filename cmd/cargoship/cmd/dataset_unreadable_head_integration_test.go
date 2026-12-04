//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// twoVersionsNewestUnreadable syncs two versions of a dataset under prefix,
// then corrupts the newest one's manifest. It returns the dataset ID and the
// two versions, oldest first.
func (e *uploadEmulator) twoVersionsNewestUnreadable(t *testing.T, prefix string) (string, *manifest.Manifest, *manifest.Manifest) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1428 v1\n"})
	require.NoError(t, e.sync(t, src, prefix))
	// A later mtime, so the sync sees the change.
	p := filepath.Join(src, "a.txt")
	require.NoError(t, os.WriteFile(p, []byte("cargoship-test 1428 v2, longer\n"), 0o600))
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(p, later, later))
	require.NoError(t, e.sync(t, src, prefix))

	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	sort.Slice(ms, func(i, j int) bool { return ms[i].VersionOrdinal < ms[j].VersionOrdinal })
	v1, v2 := ms[0], ms[1]
	require.Equal(t, 2, v2.VersionOrdinal)
	ds, err := manifest.DatasetIDOf(context.Background(), v2, inMemoryFetch(ms))
	require.NoError(t, err)

	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(prefix + "/uploads/" + v2.UploadID + "/" + manifest.ManifestFileNameGZ), Body: strings.NewReader("not gzip at all")})
	require.NoError(t, err)
	return ds, v1, v2
}

// TestDatasetID_UnreadableNewestVersionIsRefused pins #1428: restore
// --dataset-id read the dataset's manifests skipping any it couldn't read, so
// with the newest version's manifest corrupt it said "restoring v1", restored
// v1's content and exited 0. A manifest that can't be read could be the
// newest version (sync already refuses for that reason, #992), so resolving
// the newest version (HEAD or --as-of) is now refused, naming it; --version
// naming a version that can be read goes ahead with a warning.
func TestDatasetID_UnreadableNewestVersionIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "ds1428"
	ds, v1, v2 := e.twoVersionsNewestUnreadable(t, prefix)
	base := "s3://" + e.bucket + "/" + prefix

	for _, c := range []struct {
		name string
		args []string
	}{
		{"HEAD", nil},
		{"--as-of", []string{"--as-of", time.Now().Add(48 * time.Hour).Format("2006-01-02")}},
	} {
		t.Run("restore "+c.name, func(t *testing.T) {
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), append([]string{base, dest, "--dataset-id", ds, "--all", "--region", testRegion}, c.args...)...)
			require.Error(t, err, "restore resolved the dataset without its unreadable newest version:\n%s", out)
			assert.Equal(t, 1, ExitCode(err))
			assert.Contains(t, err.Error(), v2.UploadID, "the unreadable manifest must be named")
			entries, _ := os.ReadDir(dest)
			assert.Empty(t, entries, "nothing may be restored")
		})
	}

	t.Run("restore --version names a readable version", func(t *testing.T) {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), base, dest, "--dataset-id", ds, "--version", "1", "--all", "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, v2.UploadID, "the warning must name the unreadable manifest")
		assert.Contains(t, out, "could not be read")
		got, err := os.ReadFile(filepath.Join(dest, "a.txt"))
		require.NoError(t, err, out)
		assert.Equal(t, "cargoship-test 1428 v1\n", string(got))
	})

	t.Run("restore --version names the unreadable version", func(t *testing.T) {
		out, err := runOut(t, NewRestoreCmd(), base, t.TempDir(), "--dataset-id", ds, "--version", "2", "--all", "--region", testRegion)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), v2.UploadID)
	})

	// browse resolves the version through the same helper before its TUI.
	t.Run("browse", func(t *testing.T) {
		s3c, kmsc, err := datasetClients(context.Background(), testRegion, e.bucket)
		require.NoError(t, err)
		_, err = resolveDatasetVersion(context.Background(), os.Stderr, s3c, kmsc, e.bucket, prefix, ds, 0, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), v2.UploadID)
	})

	t.Run("dataset list", func(t *testing.T) {
		out, err := runOut(t, NewDatasetCmd(), "list", base, "--region", testRegion)
		require.Error(t, err, "dataset list showed v1 as the dataset's head:\n%s", out)
		assert.Contains(t, err.Error(), v2.UploadID)
	})

	t.Run("dataset diff to HEAD", func(t *testing.T) {
		out, err := runOut(t, NewDatasetCmd(), "diff", base, "--dataset-id", ds, "--from", "1", "--region", testRegion)
		require.Error(t, err, "dataset diff took v1 as HEAD:\n%s", out)
		assert.Contains(t, err.Error(), v2.UploadID)
	})

	t.Run("dataset versions", func(t *testing.T) {
		out, err := runOut(t, NewDatasetCmd(), "versions", base, "--dataset-id", ds, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, v1.UploadID)
		assert.Contains(t, out, v2.UploadID, "the listing must say a manifest it couldn't read is missing from it")
	})
}
