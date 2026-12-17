package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestKeptGoneRetry pins #2512's hint: a restore's error gains how to restore
// the files --skip-existing kept and that were gone by the time they would be
// read, and nothing else is changed.
func TestKeptGoneRetry(t *testing.T) {
	failed := errors.New("restore incomplete: 2 of 3 file(s) failed")
	for _, tc := range []struct {
		name     string
		err      error
		keptGone int64
		want     string // "" is err as it was
	}{
		{"no error", nil, 1, ""},
		{"none gone", failed, 0, ""},
		{"two gone", failed, 2, "2 file(s) --skip-existing kept when the chunks this restore reads were checked were gone " +
			"by the time they would be read, so their chunks weren't read: run the restore again to restore them"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := keptGoneRetry(tc.err, &manifest.RestoreStats{KeptGone: tc.keptGone}, "run the restore again")
			if tc.want == "" {
				assert.Equal(t, tc.err, got)
				return
			}
			assert.ErrorIs(t, got, failed, "the restore's error is kept")
			assert.ErrorContains(t, got, tc.want)
		})
	}
}
