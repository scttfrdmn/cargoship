package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRestoreJobsCheckOutcome: a failed check beats a pending job, and only
// every job ready is success (#1461).
func TestRestoreJobsCheckOutcome(t *testing.T) {
	tests := []struct {
		name                          string
		checked, failed, stillPending int
		want                          int
	}{
		{"all ready", 2, 0, 0, ExitOK},
		{"one pending", 2, 0, 1, ExitPending},
		{"one failed", 2, 1, 0, ExitError},
		{"failed and pending", 3, 1, 1, ExitError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := restoreJobsCheckOutcome(tt.checked, tt.failed, tt.stillPending)
			assert.Equal(t, tt.want, ExitCode(err), "%v", err)
			if tt.want == ExitPending {
				assert.True(t, IsSilent(err), "each job's status is already printed")
			}
		})
	}
}
