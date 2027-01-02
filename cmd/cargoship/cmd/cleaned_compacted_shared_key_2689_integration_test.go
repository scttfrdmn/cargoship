//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRestore_AKeyAMergedEntrySharesWithAnUncheckedOneIsReadAsTyped pins
// #2689 review round 8. A manifest planted under archives///dataset claims
// the fixture's root as its dataset's root and names the root's data.bin,
// the victim, twice: as a.bin, with 64 hex digits that aren't its SHA-256,
// which binds it to where its upload stored it, and as b.bin, with no
// checksum. The key resolved the same for both, so a restore of b.bin read
// the victim unchecked, with verification on or off: no reader checks a
// file with no checksum. The key is read under archives///dataset for both
// now, where nothing was stored, and the victim is never read.
func TestRestore_AKeyAMergedEntrySharesWithAnUncheckedOneIsReadAsTyped(t *testing.T) {
	e := newUploadEmulator(t)
	_, ids := e.replayCleanedCompacted2689(t)
	victim := "archives/dataset/uploads/" + ids[0] + "/files/data.bin"
	body := e.object(t, victim)

	const spelling = "archives///dataset"
	planted := fmt.Sprintf("20261224-%016x", time.Now().UnixNano())
	b, err := manifest.NewBuilder(planted, "/src", e.bucket, spelling, testRegion)
	require.NoError(t, err)
	b.SetShardCount(1) // as a direct upload records its shards
	now := time.Now()
	for _, f := range []struct{ rel, sum string }{{"a.bin", strings.Repeat("0", 64)}, {"b.bin", ""}} {
		p := "/src/" + f.rel
		b.AddFile(manifest.FileEntry{Path: p, Size: int64(len(body)), ModTime: now})
		b.RecordDirect(p, manifest.DirectFileRecord{S3Key: victim, Size: int64(len(body)), ModTime: now, Mode: 0o600,
			Checksum: f.sum, ETag: "e"})
	}
	m := b.Finalize()
	m.DatasetID, m.VersionOrdinal, m.SyncType = ids[0], 2, manifest.SyncTypeFull
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	url := "s3://" + e.bucket + "/" + spelling + "/uploads/" + planted

	gets := mergedGets2689(t, e.bucket, victim, false)
	for _, args := range [][]string{{"--file", "b.bin"}, {"--file", "b.bin", "--no-verify"}, {"--all"},
		{"--all", "--no-verify"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "dest")
			require.NoError(t, os.Mkdir(dest, 0o700))
			out, err := runOut(t, NewRestoreCmd(), append([]string{url, dest}, append(args, "--region", testRegion)...)...)
			require.Error(t, err, "the restore read the victim:\n%s", out)
			entries, rerr := os.ReadDir(dest)
			require.NoError(t, rerr)
			assert.Empty(t, entries, "the restore wrote a file")
			assert.NotContains(t, out, string(body[:64]))
			assert.Zero(t, gets.Load(), "the victim was read")
		})
	}
}
