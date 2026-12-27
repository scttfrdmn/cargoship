//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_RefusesDirectTuningWhereDirectModeCannotApply pins #2895. upload
// refused a chunk flag in direct mode (#1461), but not the reverse: a
// direct-mode tuning flag was accepted and dropped where it can't apply.
// --direct-upload-workers 8 --direct-upload=false uploaded chunked, exit 0,
// with no word, and --direct-upload --direct-upload-threshold-mb 1 forced
// direct mode past the threshold. Each is now a usage error, refused before
// any request.
//
// A value of 0 asks for nothing these contradict: workers 0 is the default,
// and threshold 0 turns only the automatic choice off, which forced direct
// mode, --direct-upload=false, --encrypt-manifest and a chunk flag honour.
func TestUpload_RefusesDirectTuningWhereDirectModeCannotApply(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	key := e.newKey(t)
	encrypt := []string{"--kms-key-id", key, "--encrypt-manifest"}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--direct-upload-workers", "8", "--direct-upload=false"},
			"--direct-upload-workers 8 tunes direct mode, and --direct-upload=false packs every file into chunks"},
		{[]string{"--direct-upload-threshold-mb", "100", "--direct-upload=false"},
			"--direct-upload-threshold-mb 100 tunes direct mode, and --direct-upload=false packs every file into chunks"},
		{[]string{"--direct-upload-workers", "8", "--direct-upload-threshold-mb", "100", "--direct-upload=false"},
			"--direct-upload-workers 8, --direct-upload-threshold-mb 100 tune direct mode"},
		{append([]string{"--direct-upload-workers", "8"}, encrypt...),
			"--direct-upload-workers 8 tunes direct mode, and --encrypt-manifest packs every file into chunks"},
		{append([]string{"--direct-upload-threshold-mb", "100"}, encrypt...),
			"--direct-upload-threshold-mb 100 tunes direct mode, and --encrypt-manifest packs every file into chunks"},
		{[]string{"--direct-upload-workers", "8", "--shard-count", "4"},
			"--direct-upload-workers 8 tunes direct mode, and --shard-count shapes chunks, so every file is packed into chunks"},
		{[]string{"--direct-upload-threshold-mb", "100", "--frame-size", "1MiB", "--shard-count", "4"},
			"--shard-count, --frame-size shape chunks"},
		{[]string{"--direct-upload", "--direct-upload-threshold-mb", "1"},
			"--direct-upload-threshold-mb 1 is the largest tree direct mode is chosen for automatically, and --direct-upload chooses it outright"},
		{[]string{"--force-direct-upload", "--direct-upload-threshold-mb", "1"},
			"and --force-direct-upload chooses it outright"},
	} {
		t.Run(strings.ReplaceAll(strings.Join(tc.args, " "), key, "KEY"), func(t *testing.T) {
			out, err := e.upload(t, src, "tune-2895", tc.args...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, e.keys(t, "tune-2895"), "nothing may be uploaded")
		})
	}

	// Where the flag can apply, or asks for nothing, the upload runs.
	for i, tc := range []struct {
		args       []string
		wantDirect bool
	}{
		{[]string{"--direct-upload-workers", "8"}, true},                                // automatic: may go direct
		{[]string{"--direct-upload", "--direct-upload-workers", "8"}, true},             // forced: the workers are used
		{[]string{"--direct-upload-threshold-mb", "1"}, true},                           // automatic, under 1 MB
		{[]string{"--direct-upload=false", "--direct-upload-workers", "0"}, false},      // the default
		{[]string{"--direct-upload=false", "--direct-upload-threshold-mb", "0"}, false}, // no automatic choice
		{[]string{"--shard-count", "4", "--direct-upload-threshold-mb", "0"}, false},
		{[]string{"--direct-upload-workers", "8", "--compression-level", "0"}, true}, // level 0 is the default (#1798)
	} {
		t.Run("ok "+strings.Join(tc.args, " "), func(t *testing.T) {
			prefix := "tune-2895-ok-" + string(rune('a'+i))
			assert.Equal(t, tc.wantDirect, e.uploadMode(t, src, prefix, tc.args...))
		})
	}
}
