package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestCreateUploadProgressFor pins the --progress-format choice. #1461: text
// was accepted and printed nothing; it now reports a plain line, with no
// cursor control, every textProgressInterval. tui reports on a terminal only,
// json never, and --quiet silences both.
func TestCreateUploadProgressFor(t *testing.T) {
	tests := []struct {
		format       string
		quiet, tty   bool
		wantCallback bool
		wantInterval time.Duration
	}{
		{"text", false, false, true, textProgressInterval},
		{"text", false, true, true, textProgressInterval},
		{"text", true, false, false, 100 * time.Millisecond},
		{"tui", false, true, true, 100 * time.Millisecond},
		{"tui", false, false, false, 100 * time.Millisecond},
		{"tui", true, true, false, 100 * time.Millisecond},
		{"json", false, true, false, 100 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.format, func(t *testing.T) {
			interval, cb := createUploadProgressFor(NewCreatePipelineCmd(), &bytes.Buffer{}, tt.format, tt.quiet, tt.tty)
			assert.Equal(t, tt.wantCallback, cb != nil, "quiet=%v tty=%v", tt.quiet, tt.tty)
			assert.Equal(t, tt.wantInterval, interval)
		})
	}
}

// TestCreateUploadTextProgress: a --progress-format text report is one plain
// line, newline-terminated, with no cursor control (#1461).
func TestCreateUploadTextProgress(t *testing.T) {
	var out bytes.Buffer
	cb := createUploadTextProgress(&out)
	cb(pipeline.Progress{FilesProcessed: 3, BytesProcessed: 2 << 30, ChunksCompleted: 1,
		BytesPerSecond: 4 << 20, ElapsedTime: 61500 * time.Millisecond})
	cb(pipeline.Progress{FilesProcessed: 5})
	assert.Equal(t, "Uploading: 3 files, 2.00 GB, 1 chunks, 4.0 MB/s, 1m2s elapsed\n"+
		"Uploading: 5 files, 0.00 GB, 0 chunks, 0.0 MB/s, 0s elapsed\n", out.String())
	assert.False(t, strings.Contains(out.String(), "\033"), "text progress must not move the cursor")
}
