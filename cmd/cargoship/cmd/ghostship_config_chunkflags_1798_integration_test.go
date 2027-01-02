//go:build integration

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipRun_ConfigModeChunkFlagsPackIntoChunks pins the #1798 review
// round 2's N3: a config-mode `ghostship run` builds its sources from the
// run's defaults (runDefaults), and a mutant that left the chunk-only flags
// out of them failed no test. The flag mode's sources are built apart, so
// only a run with a config shows it: a small tree, which goes direct with no
// flag, packs into chunks with --shard-count.
func TestGhostshipRun_ConfigModeChunkFlagsPackIntoChunks(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	run := func(t *testing.T, writer string, args ...string) (prefix, out string) {
		t.Helper()
		cfgPath := filepath.Join(t.TempDir(), "box.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(floored(fmt.Sprintf(`id: box
writer_id: %s
version: 1
s3_config:
  bucket: %s
watch_paths:
  - path: %s
`, writer, e.bucket, abs))), 0o600))
		var buf bytes.Buffer
		c := NewGhostshipCmd()
		c.SetArgs(append([]string{"run", "--config", cfgPath, "--once", "--ignore-budget", "--region", testRegion,
			"--manifest-cache-dir", t.TempDir()}, args...))
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		require.NoError(t, c.Execute(), buf.String())
		return "writers/" + writer, buf.String()
	}

	prefix, out := run(t, "w-noflag")
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	require.Zero(t, ms[0].TotalChunks, "with no flag, the tree must go direct:\n%s", out)

	prefix, out = run(t, "w-flag", "--shard-count", "4")
	ms = e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	assert.Positive(t, ms[0].TotalChunks, "--shard-count must pack a config run's tree into chunks:\n%s", out)
	assert.Contains(t, out, "--shard-count shapes "+chunkFlagNotice)
}

// TestWriters_EncryptManifestOnADirectDatasetSaysItMixes pins the #1798
// review round 2's N1 for sync and ghostship run: --encrypt-manifest on an
// incremental of a direct dataset must pack it into chunks (#1037), the one
// way, with a file over 5 GiB, an incremental leaves its dataset's mode. It
// did so silently; it says so now. A ghostship run's cycle logs it (#1844,
// mutant R7: the cycle's note was built without --encrypt-manifest, and no
// test saw it). #1845 review, I1: it said a full version would help prune,
// which refuses a dataset with an encrypted-manifest version whatever it
// keeps; it says that now, and a prune after a full version shows it.
func TestWriters_EncryptManifestOnADirectDatasetSaysItMixes(t *testing.T) {
	e := newUploadEmulator(t)
	key := e.newKey(t)
	for _, tt := range []struct {
		writer, dataset string
	}{
		{"sync", "sync-enc-mix"},
		{"ghostship run", "ghostship-enc-mix"},
	} {
		t.Run(tt.writer, func(t *testing.T) {
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1798 enc a\n", "b.txt": "cargoship-test 1798 enc b\n"})
			prefix, _ := e.writeOnce(t, tt.writer, src, tt.dataset)
			ms := e.versionsUnder(t, prefix, 1)
			require.Zero(t, ms[0].TotalChunks, "v1 must go direct")
			require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1798 enc a, changed\n"), 0o600))

			_, out := e.writeOnce(t, tt.writer, src, tt.dataset, "--kms-key-id", key, "--encrypt-manifest")
			v2ID := e.newUploadID(t, prefix, ms[0].UploadID)
			var chunks int
			for _, k := range e.keysUnder(t, prefix, v2ID) {
				if strings.Contains(k, "/shard-") {
					chunks++
				}
			}
			assert.Positive(t, chunks, "--encrypt-manifest packs into chunks (#1037)")
			assert.Contains(t, out, encryptManifestModeNoticeText)
			assert.Contains(t, out, "from this version on this dataset can't be pruned")
			if tt.writer == "sync" {
				// #1845 review, I1: no full version makes it prunable.
				_, _ = e.writeOnce(t, tt.writer, src, tt.dataset, "--force", "--kms-key-id", key, "--encrypt-manifest")
				pruneRefusesEncrypted1845(t, e, prefix, ms[0].DatasetID, "1")
			}
		})
	}
}
