//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_ANewChunkRecordsTheReleaseThatWroteIt pins #2725 through a
// real balance: the chunk `balance --execute` writes records the release
// that wrote it (written_by), as an upload's chunks do (#2716), so a
// restore, a verify --deep and a later balance bound its decode (#2701). It
// recorded none, and a moved file's chunk was never bounded. Its files
// restore and verify --deep passes, bounded.
func TestBalance_ANewChunkRecordsTheReleaseThatWroteIt(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-written-by-2725"
	want := map[string]string{}
	for _, name := range []string{"f000.dat", "f001.dat", "f002.dat", "f003.dat"} {
		want[name] = strings.Repeat("cargoship-test 2725 "+name+"\n", 512)
	}
	src := writeSourceTree(t, want)
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 1)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + vs[0].UploadID

	out, err := runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "Files moved:       3")

	m := e.manifestOf(t, prefix, vs[0].UploadID)
	var written int
	for _, c := range m.Chunks {
		assert.Equal(t, versionpkg.Version, c.WrittenBy, c.S3Key)
		if manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, c.S3Key) {
			written++
		}
	}
	require.NotZero(t, written, "the balance wrote a chunk: %+v", m.Chunks)

	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--all", "--region", testRegion)
	require.NoError(t, err, out)
}
