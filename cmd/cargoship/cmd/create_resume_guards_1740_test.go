package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestIncrementalWay_NamesTheResumingCommand pins what the chain judgment's
// refusals say for each command that resumes an incremental upload (#1740).
// `cargoship resume` and `create upload --resume` take no --prev-manifest,
// --force-restart or --trust-plaintext-manifest, so a refusal that named them
// as the resume's own flags would lead nowhere.
func TestIncrementalWay_NamesTheResumingCommand(t *testing.T) {
	for _, tc := range []struct {
		name               string
		way                incrementalWay
		chain, full, trust string
	}{
		{"upload --incremental", incrementalWay{}, "(--prev-manifest)", "upload without --incremental", "pass --trust-plaintext-manifest"},
		{"upload --resume", incrementalWay{resumed: "U"}, "(--prev-manifest)", "use --force-restart without --incremental",
			"pass --trust-plaintext-manifest"},
		{"cargoship resume", incrementalWay{resumed: "U", by: resumeByCommand}, "the version upload U builds on",
			"`cargoship upload --force-restart`, without --incremental", "resume upload U with `cargoship upload SOURCE s3://BUCKET/PREFIX --resume --incremental --trust-plaintext-manifest`"},
		{"create upload --resume", incrementalWay{resumed: "U", by: resumeByCreate}, "the version upload U builds on",
			"run the same command without --resume", "resume upload U with `cargoship upload SOURCE s3://BUCKET/PREFIX --resume --incremental --trust-plaintext-manifest`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, tc.way.chain().name, tc.chain)
			assert.True(t, tc.way.chain().skipUnread, "a role that can't read the chain goes on, told so")
			assert.Contains(t, tc.way.full(), tc.full)
			assert.Contains(t, tc.way.trust(), tc.trust)
			if tc.way.by != "" {
				assert.NotContains(t, tc.way.chain().name, "--prev-manifest")
				assert.NotContains(t, tc.way.full(), "use --force-restart")
				assert.NotContains(t, tc.way.trust(), "pass --trust-plaintext-manifest")
			}
		})
	}
}
