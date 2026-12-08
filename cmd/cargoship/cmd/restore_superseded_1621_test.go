package cmd

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrintSuperseded_GivesTheRefusalsReason pins #2069's review (a44ff's
// L1). The summary of the older names --newest-name-wins kept out said each
// differed from a newer version's name only in case or Unicode
// normalization. On Windows a name that differs only in trailing dots and
// spaces is kept out too (#1621 item 1), so the summary has to say so, as
// the refusal without the flag does. Elsewhere it doesn't name them: only
// Windows ignores them.
func TestPrintSuperseded_GivesTheRefusalsReason(t *testing.T) {
	out := captureStdout(t, func() {
		printSuperseded(&manifest.RestoreStats{Superseded: 1,
			SupersededPaths: []string{"/src/report.txt. (by /src/report.txt)"}})
	})
	assert.Contains(t, out, "Older names kept out: 1")
	assert.Contains(t, out, "only in case")
	if runtime.GOOS == "windows" {
		assert.Contains(t, out, "trailing dots and spaces", "the reason a trailing-dot rename was kept out: %s", out)
		return
	}
	assert.NotContains(t, out, "trailing dots", "only Windows ignores them: %s", out)
}
