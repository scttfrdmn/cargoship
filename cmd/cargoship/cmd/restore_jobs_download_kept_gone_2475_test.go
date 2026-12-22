package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestOnlyUnchecked_KeptGone pins #2475: a file --skip-existing kept when
// a download judged the objects it reads, and gone by the time it would be
// read, fails unread (manifest.ErrKeptGone). A retry judges its object, and
// reads it, so the job stays ready when each file that failed is one, or a
// file of an object the download couldn't check (#2465 review, round 2's
// N2), and fails otherwise.
func TestOnlyUnchecked_KeptGone(t *testing.T) {
	unchecked := `S3 GetObject "k": ` + uncheckedRead + `: HeadObject "k": 403`
	gone := "/src/a.txt: " + manifest.ErrKeptGone.Error()
	tests := []struct {
		name  string
		stats manifest.RestoreStats
		n     int64
		want  bool
	}{
		{"only gone", manifest.RestoreStats{Failed: 1, KeptGone: 1, Errors: []string{gone}}, 1, true},
		{"gone and unchecked", manifest.RestoreStats{Failed: 2, KeptGone: 1, Errors: []string{gone, unchecked}}, 2, true},
		{"gone and one unpriced", manifest.RestoreStats{Failed: 2, KeptGone: 1, Errors: []string{gone,
			`S3 GetObject "e": e is in GLACIER_IR, which S3 bills each GB read of`}}, 1, false},
		{"more than gone, past the reasons kept", manifest.RestoreStats{Failed: 2, KeptGone: 1}, 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, onlyUnchecked(&tt.stats, tt.n, nil))
		})
	}
}

// TestReadyWhy pins why a download's job stays ready (#2475): for the
// objects it couldn't check, as before, for the files --skip-existing kept
// that were gone by the time they would be read, or for both.
func TestReadyWhy(t *testing.T) {
	tests := []struct {
		name      string
		unchecked int
		gone      int64
		want      string
	}{
		{"unchecked", 2, 0, "2 object(s) couldn't be checked, and only their files failed"},
		{"gone", 0, 1, "1 file(s) --skip-existing kept were gone by the time they would be read, and only they failed"},
		{"both", 2, 1, "2 object(s) couldn't be checked, and 1 file(s) --skip-existing kept were gone by the time " +
			"they would be read, and only those files failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, readyWhy(tt.unchecked, tt.gone))
		})
	}
}
