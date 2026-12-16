package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeStoreSettings pins #2313's rule: a resume keeps the --tag-chunks,
// --enable-dedup and per-file checksum settings its state records, and a
// passed flag that asks for another value exits 2. A state that records no
// settings takes the flags'.
func TestResumeStoreSettings(t *testing.T) {
	const restart = "or use --force-restart to start a new upload"
	on := &resume.UploadSettings{TagChunks: true, EnableDeduplication: true, FileChecksums: false}
	off := &resume.UploadSettings{FileChecksums: true}
	defaults := storeSettings{fileChecksums: true}
	passed := func(flags ...string) func(string) bool {
		return func(f string) bool {
			for _, p := range flags {
				if p == f {
					return true
				}
			}
			return false
		}
	}
	for _, tc := range []struct {
		name     string
		settings *resume.UploadSettings
		asked    storeSettings
		changed  func(string) bool
		want     storeSettings
		refusal  []string // what the refusal says; nil for none
	}{
		{name: "kept without the flags", settings: on, asked: defaults, changed: passed(),
			want: storeSettings{tagChunks: true, dedup: true}},
		{name: "kept without the flags, off", settings: off, asked: storeSettings{tagChunks: true, dedup: true},
			changed: passed(), want: defaults},
		{name: "the same values passed", settings: on, asked: storeSettings{tagChunks: true, dedup: true},
			changed: passed("tag-chunks", "enable-dedup", "no-file-checksums"), want: storeSettings{tagChunks: true, dedup: true}},
		{name: "no settings recorded", settings: nil, asked: storeSettings{tagChunks: true},
			changed: passed("tag-chunks"), want: storeSettings{tagChunks: true}},
		{name: "--tag-chunks=false", settings: on, asked: storeSettings{dedup: true}, changed: passed("tag-chunks"),
			refusal: []string{"was started with --tag-chunks, and --tag-chunks=false", "resume it without --tag-chunks=false, " + restart}},
		{name: "--tag-chunks", settings: off, asked: storeSettings{tagChunks: true, fileChecksums: true}, changed: passed("tag-chunks"),
			refusal: []string{"was started without --tag-chunks", "resume it without --tag-chunks, " + restart,
				"`cargoship lifecycle tag-existing` tags all of it"}},
		{name: "--enable-dedup=false", settings: on, asked: storeSettings{tagChunks: true}, changed: passed("enable-dedup"),
			refusal: []string{"was started with --enable-dedup", "resume it without --enable-dedup=false, " + restart}},
		{name: "--enable-dedup", settings: off, asked: storeSettings{dedup: true, fileChecksums: true}, changed: passed("enable-dedup"),
			refusal: []string{"was started without --enable-dedup", "resume it without --enable-dedup, " + restart}},
		{name: "--no-file-checksums=false", settings: on, asked: storeSettings{tagChunks: true, dedup: true, fileChecksums: true},
			changed: passed("no-file-checksums"),
			refusal: []string{"was started with --no-file-checksums", "resume it without --no-file-checksums=false, " + restart}},
		{name: "--no-file-checksums", settings: off, asked: storeSettings{}, changed: passed("no-file-checksums"),
			refusal: []string{"was started without --no-file-checksums", "`verify --deep` then can't confirm",
				"resume it without --no-file-checksums, " + restart}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &resume.UploadState{UploadID: "20261214-0000000000000001", Settings: tc.settings}
			got, err := resumeStoreSettings(state, tc.asked, tc.changed, restart)
			if tc.refusal == nil {
				require.NoError(t, err)
				assert.Equal(t, tc.want, got)
				return
			}
			require.ErrorIs(t, err, ErrUsage, "exit 2")
			assert.Contains(t, err.Error(), state.UploadID)
			for _, s := range tc.refusal {
				assert.Contains(t, err.Error(), s)
			}
		})
	}
}
