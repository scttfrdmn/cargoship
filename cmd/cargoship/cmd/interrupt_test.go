package cmd

import (
	"fmt"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestInterruptedError_ExitCode: an interrupted upload exits 128 plus the
// signal number, and its message names --resume (#1244).
func TestInterruptedError_ExitCode(t *testing.T) {
	for _, tc := range []struct {
		sig  os.Signal
		want int
		name string
	}{
		{syscall.SIGINT, ExitInterrupted, "SIGINT"},
		{os.Interrupt, ExitInterrupted, "SIGINT"},
		{syscall.SIGTERM, ExitTerminated, "SIGTERM"},
	} {
		err := fmt.Errorf("wrapped: %w", &InterruptedError{Signal: tc.sig, UploadID: "20261201-abcd1234"})
		assert.Equal(t, tc.want, ExitCode(err), "%v", tc.sig)
		assert.Contains(t, err.Error(), "upload 20261201-abcd1234 interrupted by "+tc.name)
		assert.Contains(t, err.Error(), "--resume")
	}
	assert.Equal(t, 130, ExitInterrupted)
	assert.Equal(t, 143, ExitTerminated)
}
