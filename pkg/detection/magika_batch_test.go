package detection

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// fakeMagikaScript is a stand-in for `magika --json -- PATH...`: it appends one
// line per run (the number of paths it got) to $FAKE_MAGIKA_LOG and prints a
// result for each path.
const fakeMagikaScript = `#!/bin/sh
shift 2
echo "$#" >> "$FAKE_MAGIKA_LOG"
printf '['
sep=''
for p in "$@"; do
  printf '%s{"path":"%s","result":{"status":"ok","value":{"output":{"label":"python","mime_type":"text/x-python","score":0.99}}}}' "$sep" "$p"
  sep=','
done
printf ']\n'
`

// fakeMagika writes the fake magika to a temp dir and returns its path and the
// log of its runs. It needs a POSIX shell, so the test is skipped on Windows.
// No real magika is run, so the test runs under -short.
func fakeMagika(t *testing.T) (bin, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake magika is a shell script")
	}
	dir := t.TempDir()
	bin = filepath.Join(dir, "magika")
	require.NoError(t, os.WriteFile(bin, []byte(fakeMagikaScript), 0o755)) //nolint:gosec // an executable test fixture
	log = filepath.Join(dir, "runs.log")
	t.Setenv("FAKE_MAGIKA_LOG", log)
	return bin, log
}

// TestMagikaDetector_BatchSize pins #1322: magika.batch_size was validated and
// then ignored, so Magika ran once on every path it was given (the scanner's
// batches of up to 1,000 files). It now runs on at most batch_size at a time.
func TestMagikaDetector_BatchSize(t *testing.T) {
	bin, log := fakeMagika(t)
	dir := t.TempDir()
	var paths []string
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test "+name), 0o600))
		paths = append(paths, p)
	}

	for _, tc := range []struct {
		name      string
		batchSize int
		runs      []string
	}{
		{"batch_size 2", 2, []string{"2", "2", "1"}},
		{"batch_size above the count", 100, []string{"5"}},
		{"batch_size unset uses the default", 0, []string{"5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.RemoveAll(log))
			d, err := NewMagikaDetector(config.MagikaConfig{Enabled: true, BinaryPath: bin, BatchSize: tc.batchSize, Timeout: "30s"})
			require.NoError(t, err)

			results, err := d.DetectBatch(context.Background(), paths)
			require.NoError(t, err)
			assert.Len(t, results, len(paths), "every path gets a result")

			data, err := os.ReadFile(log) //nolint:gosec // test-owned temp path
			require.NoError(t, err)
			assert.Equal(t, tc.runs, strings.Fields(string(data)), "paths per magika run")
		})
	}
}
