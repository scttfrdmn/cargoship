package launch

import (
	"testing"

	"github.com/stretchr/testify/assert"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestKeyMoveIssues: a move of s3_config.kms_key_id with encrypt_manifest
// that no trust_manifest_keys entry covers is a warning (#2612), and one from
// or to an alias, which the configs can't resolve, is a note.
func TestKeyMoveIssues(t *testing.T) {
	const (
		k1 = "arn:aws:kms:us-west-2:123456789012:key/11111111-1111-1111-1111-111111111111"
		k2 = "arn:aws:kms:us-west-2:123456789012:key/22222222-2222-2222-2222-222222222222"
	)
	cfg := func(kms string, sealed bool, trust ...string) *GhostShipConfig {
		return &GhostShipConfig{EncryptManifest: sealed, TrustManifestKeys: trust,
			S3Config: cargoshipconfig.S3Config{KMSKeyID: kms}}
	}
	for _, tc := range []struct {
		name       string
		prev, next *GhostShipConfig
		warn, note bool
	}{
		{"moved, untrusted", cfg(k1, true), cfg(k2, true), true, false},
		{"moved over plaintext, untrusted", cfg(k1, false), cfg(k2, true), true, false},
		{"moved, trusted", cfg(k1, true), cfg(k2, true, k1), false, false},
		{"moved, trusted by key ID", cfg(k1, true), cfg(k2, true, "11111111-1111-1111-1111-111111111111"), false, false},
		{"same key", cfg(k1, true), cfg(k1, true), false, false},
		{"not sealed", cfg(k1, true), cfg(k2, false), false, false},
		{"no key before", cfg("", false), cfg(k2, true), false, false},
		{"no key after", cfg(k1, true), cfg("", true), false, false},
		{"from an alias", cfg("alias/fleet", true), cfg(k2, true), false, true},
		{"to an alias", cfg(k1, true), cfg("alias/fleet", true), false, true},
		{"the same alias", cfg("alias/fleet", true), cfg("alias/fleet", true), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issues, notes := KeyMoveIssues(tc.prev, tc.next)
			if !tc.warn {
				assert.Empty(t, issues)
			} else if assert.Len(t, issues, 1) {
				assert.Equal(t, SeverityWarn, issues[0].Severity)
				assert.Equal(t, "s3_config.kms_key_id", issues[0].Field)
				assert.Contains(t, issues[0].Message, "List \""+k1+"\" in trust_manifest_keys")
			}
			if !tc.note {
				assert.Empty(t, notes)
			} else if assert.Len(t, notes, 1) {
				assert.Contains(t, notes[0], "can't tell whether they are one key")
			}
		})
	}
}
