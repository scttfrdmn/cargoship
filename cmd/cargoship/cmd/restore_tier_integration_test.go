//go:build integration

package cmd

import (
	"bytes"
	"strings"
	"testing"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestoreCmd_TierIsHonouredAndChecked pins #998's --tier defects:
//   - The documented lowercase tiers (expedited, bulk) didn't match the
//     RestoreTier constants (Expedited, Bulk), so every retrieval was sent, and
//     priced, as Standard. A typo was sent as Standard too.
//   - --tier expedited on a DEEP_ARCHIVE chunk was sent, and S3 rejects that
//     per object. It's now refused before any retrieval is requested.
func TestRestoreCmd_TierIsHonouredAndChecked(t *testing.T) {
	if substrateURL == "" {
		t.Skip("needs the in-process emulator (RestoreObject is answered by a proxy in front of it)")
	}
	tests := []struct {
		name      string
		class     s3types.StorageClass
		tier      string
		wantErr   string
		wantUsage bool
		wantTiers []string
	}{
		{name: "bulk is sent as Bulk", class: s3types.StorageClassGlacier, tier: "bulk",
			wantErr: "restore pending", wantTiers: []string{"Bulk"}},
		{name: "expedited is sent as Expedited", class: s3types.StorageClassGlacier, tier: "expedited",
			wantErr: "restore pending", wantTiers: []string{"Expedited"}},
		{name: "any case is accepted", class: s3types.StorageClassGlacier, tier: "Standard",
			wantErr: "restore pending", wantTiers: []string{"Standard"}},
		{name: "expedited on DEEP_ARCHIVE is refused up front", class: s3types.StorageClassDeepArchive, tier: "expedited",
			wantErr: "DEEP_ARCHIVE", wantUsage: true},
		{name: "a dry run says so too", class: s3types.StorageClassDeepArchive, tier: "expedited",
			wantErr: "DEEP_ARCHIVE", wantUsage: true},
		{name: "bulk on DEEP_ARCHIVE is fine", class: s3types.StorageClassDeepArchive, tier: "bulk",
			wantErr: "restore pending", wantTiers: []string{"Bulk"}},
		{name: "an unknown tier is a usage error", class: s3types.StorageClassGlacier, tier: "fastest",
			wantErr: "--tier", wantUsage: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s3URL, filePath := seedFrozenArchiveIn(t, tt.class)
			proxy := newGlacierProxy(t)
			t.Setenv("AWS_ENDPOINT_URL", proxy.url)
			t.Setenv("AWS_ACCESS_KEY_ID", "test")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

			args := []string{s3URL, t.TempDir(), "--region", testRegion, "--file", filePath, "--tier", tt.tier}
			if strings.HasPrefix(tt.name, "a dry run") {
				args = append(args, "--dry-run")
			}
			cmd := NewRestoreCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(args)
			err := cmd.Execute()

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			if tt.wantUsage {
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			}
			assert.Equal(t, tt.wantTiers, proxy.sentTiers(), "the tier of each RestoreObject sent (each is a billed retrieval)")
		})
	}
}
