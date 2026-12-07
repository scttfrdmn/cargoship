package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSyncModeNotice pins what sync and ghostship run say of their transfer
// mode (#1798 review round 2): --encrypt-manifest on an incremental of a
// direct dataset packs it into chunks, and says so even with no chunk flag.
func TestSyncModeNotice(t *testing.T) {
	flags := []string{"--shard-count"}
	tests := []struct {
		name    string
		flags   []string
		parent  string
		encrypt bool
		want    string
	}{
		{"nothing set", nil, "", false, ""},
		{"a full version with a flag", flags, "", false, chunkFlagsNotice(flags)},
		{"a chunked parent with a flag", flags, resume.TransferModeChunked, false, chunkFlagsNotice(flags)},
		{"a direct parent with a flag", flags, resume.TransferModeDirect, false, chunkFlagsDeferredNotice(flags, " (x)")},
		{"a direct parent, encrypted", nil, resume.TransferModeDirect, true, encryptManifestModeNotice(" (x)")},
		{"a direct parent, encrypted, with a flag", flags, resume.TransferModeDirect, true, encryptManifestModeNotice(" (x)")},
		{"a chunked parent, encrypted", nil, resume.TransferModeChunked, true, ""},
		{"a full version, encrypted", nil, "", true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, syncModeNotice(tt.flags, tt.parent, tt.encrypt, " (x)"))
		})
	}
}
