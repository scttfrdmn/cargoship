//go:build integration

package cmd

import (
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_SaysWhichTuningFlagTheKeptModeDrops pins #2937. #2895 refuses a
// direct-mode tuning flag where the command line alone says it can't apply,
// but where the mode is found only at run time, it was still accepted and
// dropped without a word: an --incremental keeps the transfer mode of the
// dataset it builds on, and a resume the mode of the upload it continues,
// so --direct-upload-threshold-mb, which chooses the mode, isn't used, and,
// where the mode kept is chunked, neither is --direct-upload-workers, which
// sizes direct mode. upload now says so on stderr, under --quiet too, naming
// each flag and the mode kept. A flag not given, or given as 0, which asks
// for nothing, isn't named, nor where a mode flag chose the mode outright.
func TestUpload_SaysWhichTuningFlagTheKeptModeDrops(t *testing.T) {
	e := newUploadEmulator(t)
	dest := func(prefix string) string { return "s3://" + e.bucket + "/" + prefix }
	tuning := []string{"--direct-upload-threshold-mb", "100", "--direct-upload-workers", "8"}
	const (
		chunkedDataset = modeMixWarningPrefix + "--direct-upload-threshold-mb 100 and --direct-upload-workers 8 aren't used: " +
			"the dataset this version builds on packs its files into chunks, and an incremental keeps its dataset's transfer mode\n"
		directDataset = modeMixWarningPrefix + "--direct-upload-threshold-mb 100 isn't used: the dataset this version builds " +
			"on stores each file as its own object, and an incremental keeps its dataset's transfer mode\n"
	)

	// incremental uploads v1 of a dataset at prefix with v1Args, then an
	// incremental of it with v2Args, and returns what that wrote to stderr.
	incremental := func(t *testing.T, prefix string, v1Args, v2Args []string) string {
		t.Helper()
		src := mixTree1854(t)
		_, err := e.upload(t, src, prefix, v1Args...)
		require.NoError(t, err)
		ms := e.versionsUnder(t, prefix, 1)
		mixChange1854(t, src)
		stdout, stderr, err := runStreams1854(t, NewUploadCmd(), append([]string{src, dest(prefix), "--region", testRegion,
			"--ignore-budget", "--quiet", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, ms[0].UploadID)},
			v2Args...)...)
		require.NoError(t, err, stdout+stderr)
		assert.NotContains(t, stdout, " used: ", "on stderr, not stdout")
		return stderr
	}

	t.Run("an incremental of a chunked dataset", func(t *testing.T) {
		assert.Contains(t, incremental(t, "tune2937-chunked", []string{"--shard-count", "4"}, tuning), chunkedDataset)
	})
	t.Run("an incremental of a direct dataset", func(t *testing.T) {
		assert.Contains(t, incremental(t, "tune2937-direct", nil, tuning), directDataset)
	})
	for _, tc := range []struct {
		name, prefix string
		v1, v2       []string
	}{
		{"no tuning flag", "tune2937-none", []string{"--shard-count", "4"}, nil},
		{"tuning flags at 0", "tune2937-zero", []string{"--shard-count", "4"},
			[]string{"--direct-upload-threshold-mb", "0", "--direct-upload-workers", "0"}},
		{"the workers on a direct dataset", "tune2937-workers", nil, []string{"--direct-upload-workers", "8"}},
		{"a mode flag chooses the mode", "tune2937-chosen", []string{"--shard-count", "4"},
			[]string{"--direct-upload", "--direct-upload-workers", "8"}},
	} {
		t.Run("quiet: "+tc.name, func(t *testing.T) {
			assert.NotContains(t, incremental(t, tc.prefix, tc.v1, tc.v2), " used: ")
		})
	}

	// A resume of an upload whose state records its mode.
	for _, tc := range []struct {
		mode, id, want string
	}{
		{resume.TransferModeChunked, "20261227-tune37ch", modeMixWarningPrefix + "--direct-upload-threshold-mb 100 and " +
			"--direct-upload-workers 8 aren't used: upload 20261227-tune37ch, which this run resumes, packs its files into " +
			"chunks, and a resume keeps that\n"},
		{resume.TransferModeDirect, "20261227-tune37di", modeMixWarningPrefix + "--direct-upload-threshold-mb 100 isn't " +
			"used: upload 20261227-tune37di, which this run resumes, stores each file as its own object, and a resume " +
			"keeps that\n"},
	} {
		t.Run("a resume of a "+tc.mode+" upload", func(t *testing.T) {
			prefix := "tune2937-resume-" + tc.mode
			src := mixTree1854(t)
			abs, err := filepath.Abs(src)
			require.NoError(t, err)
			require.NoError(t, resume.SaveState(&resume.UploadState{
				UploadID: tc.id, StartTime: time.Now(), LastSave: time.Now(),
				SourceDir: abs, Bucket: e.bucket, Prefix: manifest.NormalizePrefix(prefix), Region: testRegion,
				ShardCount: 4, TotalFiles: 2,
				Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: tc.mode},
			}))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(tc.id, io.Discard) })

			stdout, stderr, err := runStreams1854(t, NewUploadCmd(), append([]string{src, dest(prefix), "--region", testRegion,
				"--ignore-budget", "--quiet", "--resume"}, tuning...)...)
			require.NoError(t, err, stdout+stderr)
			assert.Contains(t, stderr, tc.want)
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			assert.Equal(t, tc.id, ms[0].UploadID, "the run resumed the upload")
			assert.Equal(t, tc.mode == resume.TransferModeDirect, ms[0].IsDirectUpload(), "in the mode it recorded")
		})
	}
}
