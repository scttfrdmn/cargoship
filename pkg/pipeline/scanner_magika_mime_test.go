package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/config"
	"github.com/scttfrdmn/cargoship/pkg/detection"
)

// fakeMagikaJSON stands in for `magika --json -- PATH...`: one python result,
// with a MIME type, for each path.
const fakeMagikaJSON = `#!/bin/sh
shift 2
printf '['
sep=''
for p in "$@"; do
  printf '%s{"path":"%s","result":{"status":"ok","value":{"output":{"label":"python","mime_type":"text/x-python","score":0.99}}}}' "$sep" "$p"
  sep=','
done
printf ']\n'
`

// TestEnrichWithMagika_UseMimeType pins #1322: magika.use_mime_type was
// validated and then ignored, and the MIME type was recorded whenever Magika
// returned one. It is now recorded only when use_mime_type is true. The fake
// magika is a shell script, so no real magika is needed (and the test runs
// under -short); it is skipped on Windows.
func TestEnrichWithMagika_UseMimeType(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake magika is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "magika")
	require.NoError(t, os.WriteFile(bin, []byte(fakeMagikaJSON), 0o755)) //nolint:gosec // an executable test fixture
	// No extension, so the scanner asks Magika.
	blob := filepath.Join(dir, "blob")
	require.NoError(t, os.WriteFile(blob, []byte("cargoship-test print('x')\n"), 0o600))

	for _, useMime := range []bool{false, true} {
		mc := config.MagikaConfig{Enabled: true, BinaryPath: bin, BatchSize: 100, Timeout: "30s", UseMimeType: useMime}
		det, err := detection.NewMagikaDetector(mc)
		require.NoError(t, err)
		s := &ScannerStage{config: &ScannerConfig{MagikaConfig: &mc}, magikaDetector: det}

		files := s.enrichWithMagika(context.Background(), []chunking.File{{Path: blob}})
		require.Len(t, files, 1)
		assert.Equal(t, "python", files[0].Metadata["magika_type"], "use_mime_type=%v: the content label is always recorded", useMime)
		mime, ok := files[0].Metadata["magika_mime"]
		if useMime {
			assert.Equal(t, "text/x-python", mime, "use_mime_type: true records the MIME type")
		} else {
			assert.False(t, ok, "use_mime_type: false must not record the MIME type, got %q", mime)
		}
	}
}
