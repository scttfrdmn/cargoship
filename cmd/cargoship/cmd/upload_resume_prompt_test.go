package cmd

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"golang.org/x/term"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestPromptForResume_NonInteractiveNamesResume pins the message half of
// #1244. Without a terminal the prompt is skipped and a fresh upload starts,
// and the message named only --force-restart, not --resume, the flag a cron
// job needs to continue the interrupted upload.
func TestPromptForResume_NonInteractiveNamesResume(t *testing.T) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		t.Skip("stdin is a terminal, so the non-interactive branch isn't taken")
	}
	state := &resume.UploadState{UploadID: "20261201-abcd1234", SourceDir: "/src", Bucket: "b", Prefix: "p",
		StartTime: time.Now().Add(-time.Minute)}
	var resumed bool
	out := captureStdout(t, func() { resumed = promptForResume(state) })
	assert.False(t, resumed, "without a terminal the upload is not resumed unasked")
	assert.Contains(t, out, "--resume")
	assert.Contains(t, out, "--force-restart")
}
