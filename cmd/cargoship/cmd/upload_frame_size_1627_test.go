package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_RefusesATinyFrameSize pins #1627's first defect: --frame-size
// bounded only the largest value, so `--frame-size 16`, meant as MiB, framed
// each chunk every 16 bytes: 4 MB of source became 256,684 frames, a
// compressed size 1.8 times the source and a 66 MB manifest. A frame size is
// now 0 (no frame index) or at least 64 KiB; anything between is a usage
// error, raised before any AWS call, that says what was likely meant.
func TestUpload_RefusesATinyFrameSize(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1627\n"), 0o600))
	for _, tc := range []struct{ value, want string }{
		{"16", "did you mean 16MiB?"},
		{"1KiB", "did you mean 1MiB?"},
		{"65535", "the default is 16MiB"},
		{"4 KB", "did you mean 4MiB?"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			configHome(t, "") // a fake S3 endpoint, so nothing reaches AWS
			out, err := runRootAll(t, "upload", src, "s3://b/p", "--ignore-budget", "--direct-upload=false", "--frame-size", tc.value)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.ErrorContains(t, err, "--frame-size")
			assert.ErrorContains(t, err, "64KiB")
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

// TestValidateFrameSize pins #1627's bounds: 0, or 64 KiB and up.
func TestValidateFrameSize(t *testing.T) {
	for _, tc := range []struct {
		s    string
		n    uint64
		want string // "" = accepted
	}{
		{"0", 0, ""},
		{"64KiB", 64 << 10, ""},
		{"16MiB", 16 << 20, ""},
		{"1GB", 1_000_000_000, ""},
		{"65535", 65535, "the default is 16MiB"},
		{"16", 16, "did you mean 16MiB?"},
		{"2.5 KiB", 2560, "did you mean 2.5MiB?"},
		{"2048", 2048, "the default is 16MiB"},
	} {
		t.Run(tc.s, func(t *testing.T) {
			err := validateFrameSize(tc.s, tc.n)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.ErrorContains(t, err, tc.want)
		})
	}
}
