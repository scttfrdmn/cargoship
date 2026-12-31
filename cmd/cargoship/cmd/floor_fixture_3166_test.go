package cmd

import (
	"strings"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// floored is text, a config file or a fleet config as a test writes it,
// with the line every config for v0.58.0 and later carries, the format
// floor's (config.FloorLine, #3166): without it, every reader refuses the
// file as one a release before v0.58.0 read. The line is appended, so the
// lines a message names in text don't move, and a test of a file as it
// was written before v0.58.0 writes text alone.
func floored(text string) string {
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text + config.FloorLine + "\n"
}
