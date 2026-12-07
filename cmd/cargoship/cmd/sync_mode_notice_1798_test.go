package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSyncModeNotice pins what sync and ghostship run say of their transfer
// mode (#1798 review round 2): --encrypt-manifest on an incremental of a
// direct dataset packs it into chunks, and says so even with no chunk flag.
// #1854: that line, and only that one, is a warning that the version mixes
// the dataset, which --quiet doesn't hide.
func TestSyncModeNotice(t *testing.T) {
	flags := []string{"--shard-count"}
	tests := []struct {
		name    string
		flags   []string
		parent  string
		encrypt bool
		want    string
		mixes   bool
	}{
		{"nothing set", nil, "", false, "", false},
		{"a full version with a flag", flags, "", false, chunkFlagsNotice(flags), false},
		{"a chunked parent with a flag", flags, resume.TransferModeChunked, false, chunkFlagsNotice(flags), false},
		{"a direct parent with a flag", flags, resume.TransferModeDirect, false, chunkFlagsDeferredNotice(flags, " (x)"), false},
		{"a direct parent, encrypted", nil, resume.TransferModeDirect, true, encryptManifestModeNotice(), true},
		{"a direct parent, encrypted, with a flag", flags, resume.TransferModeDirect, true, encryptManifestModeNotice(), true},
		{"a chunked parent, encrypted", nil, resume.TransferModeChunked, true, "", false},
		{"a full version, encrypted", nil, "", true, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line, mixes := syncModeNotice(tt.flags, tt.parent, tt.encrypt, " (x)")
			assert.Equal(t, tt.want, line)
			assert.Equal(t, tt.mixes, mixes)
			if mixes {
				assert.True(t, strings.HasPrefix(line, "⚠️  "), "a warning: %q", line)
			}
		})
	}
}
