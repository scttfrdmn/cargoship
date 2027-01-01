package cmd

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// TestOnlyUnchecked pins #2465 review, round 3's N2: a job's download stays
// ready only when each file it failed is one of the files of objects it
// couldn't check first, whose reads it withheld. A file failed for any other
// reason, or more files failed than those, past the reasons the stats keep,
// fails the job.
//
// Round 4's N1: n counted files of those objects that the restore neither
// failed nor restored, as a newer name superseded them or a copy was left
// out (#1972), so one failure past the 20 reasons kept fit in their slack,
// and the job stayed ready. #3185 round 4: n counts only the files the
// download writes (downloadReads), so those files are in neither n nor
// Failed, and Failed is compared with n alone. Adding them to Failed, past
// the reasons kept, saved failed a job whose only failures were unchecked
// reads.
func TestOnlyUnchecked(t *testing.T) {
	unchecked := `S3 GetObject "k": ` + uncheckedRead + `: HeadObject "k": 403`
	tests := []struct {
		name  string
		stats manifest.RestoreStats
		n     int64
		want  bool
	}{
		{"only unchecked", manifest.RestoreStats{Failed: 2, Errors: []string{unchecked, unchecked}}, 2, true},
		{"fewer than read from them", manifest.RestoreStats{Failed: 1, Errors: []string{unchecked}}, 3, true},
		{"one unpriced", manifest.RestoreStats{Failed: 2, Errors: []string{unchecked,
			`S3 GetObject "e": e is in GLACIER_IR, which S3 bills each GB read of`}}, 2, false},
		{"one missing", manifest.RestoreStats{Failed: 2, Errors: []string{unchecked,
			`S3 GetObject "m": not sent, as the object is missing: NotFound; retrying won't help`}}, 2, false},
		{"more than read from them, past the reasons kept", manifest.RestoreStats{Failed: 3, Errors: []string{unchecked}}, 2, false},
		{"none read from them", manifest.RestoreStats{Failed: 1}, 0, false},
		{"one past the reasons kept, beside files left out", manifest.RestoreStats{Failed: 21,
			Errors: slices.Repeat([]string{unchecked}, 20), Superseded: 2}, 20, false},
		{"one past the reasons kept, beside copies left out", manifest.RestoreStats{Failed: 21,
			Errors: slices.Repeat([]string{unchecked}, 20), CopiesLeftOut: 1}, 20, false},
		{"all past the reasons kept unchecked, beside files left out", manifest.RestoreStats{Failed: 21,
			Errors: slices.Repeat([]string{unchecked}, 20), Superseded: 1}, 21, true},
		{"all past the reasons kept unchecked, beside copies left out", manifest.RestoreStats{Failed: 21,
			Errors: slices.Repeat([]string{unchecked}, 20), CopiesLeftOut: 2}, 21, true},
		{"files left out, the reasons all kept", manifest.RestoreStats{Failed: 2,
			Errors: []string{unchecked, unchecked}, Superseded: 5}, 2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, onlyUnchecked(&tt.stats, tt.n))
		})
	}
}

// TestDownloadRetry pins #2465 review, round 3's N3: a download refuses a
// file already there by default, so a retry of one that restored files, or
// kept them by its --skip-existing, is to be run with --skip-existing, unless
// the job records it. The job's ID is quoted for the shell (#2046).
func TestDownloadRetry(t *testing.T) {
	const plain = "run `cargoship restore jobs download j1` again to retry"
	tests := []struct {
		name  string
		job   restore.Job
		stats manifest.RestoreStats
		want  string
	}{
		{"nothing there", restore.Job{ID: "j1"}, manifest.RestoreStats{Failed: 2}, plain},
		{"restored", restore.Job{ID: "j1"}, manifest.RestoreStats{Restored: 2, Failed: 1},
			"run `cargoship restore jobs download j1 --skip-existing` to retry, which keeps the 2 file(s) already there"},
		{"kept", restore.Job{ID: "j1"}, manifest.RestoreStats{Restored: 1, Skipped: 2, Failed: 1},
			"run `cargoship restore jobs download j1 --skip-existing` to retry, which keeps the 3 file(s) already there"},
		{"recorded", restore.Job{ID: "j1", SkipExisting: true}, manifest.RestoreStats{Restored: 2, Failed: 1}, plain},
		{"overwrite recorded", restore.Job{ID: "j1", Overwrite: true}, manifest.RestoreStats{Restored: 2, Failed: 1},
			"run `cargoship restore jobs download j1 --skip-existing` to retry, which keeps the 2 file(s) already there"},
		{"an ID to quote", restore.Job{ID: "j 1"}, manifest.RestoreStats{Failed: 1},
			"run `cargoship restore jobs download 'j 1'` again to retry"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, downloadRetry(&tt.job, &tt.stats))
		})
	}
}
