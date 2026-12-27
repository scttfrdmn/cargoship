package launch

import (
	"strings"
	"testing"
)

// TestWatchScopeWidenings_MoveToTheAWSManagedKey pins #2884: a config that
// moved s3_config.kms_key_id from a customer managed key to the AWS managed
// key aws/s3, by its alias or an alias ARN, was taken as a rotation, so a
// pulled config that did so was adopted with no allow_scope_expansion, and
// validate-config --baseline --strict passed it. Every principal in the
// account may use aws/s3 through S3, so data stored under it is readable
// with s3:GetObject alone. It is a widening now, as removing the key is.
func TestWatchScopeWidenings_MoveToTheAWSManagedKey(t *testing.T) {
	const (
		cmk      = "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
		aliasARN = "arn:aws:kms:us-west-2:111122223333:alias/aws/s3"
	)
	enc := func(k string) *GhostShipConfig {
		c := validConfig()
		c.S3Config.KMSKeyID = k
		return c
	}
	for _, tc := range []struct {
		name       string
		prev, next string
		widens     bool
	}{
		{"a customer key to the alias", cmk, "alias/aws/s3", true},
		{"a customer key to the alias ARN", cmk, aliasARN, true},
		{"a customer key's alias to the alias", "alias/fleet", "alias/aws/s3", true},
		{"a customer key's key ID to the alias", "1234abcd-12ab-34cd-56ef-1234567890ab", "alias/aws/s3", true},
		{"padded with spaces", cmk, " alias/aws/s3 ", true},
		{"the alias to its alias ARN", "alias/aws/s3", aliasARN, false},
		{"the alias kept", "alias/aws/s3", "alias/aws/s3", false},
		{"the alias to a customer key", "alias/aws/s3", cmk, false},
		{"a key added over none", "", "alias/aws/s3", false},
		{"another customer key (rotation)", cmk, "alias/fleet", false},
		{"a look-alike customer alias", cmk, "alias/aws/s3-archive", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := WatchScopeWidenings(enc(tc.prev), enc(tc.next))
			if !tc.widens {
				if len(w) != 0 {
					t.Fatalf("widenings = %v, want none", w)
				}
				return
			}
			if len(w) != 1 {
				t.Fatalf("widenings = %v, want one: the move to the AWS managed key", w)
			}
			for _, want := range []string{"s3_config.kms_key_id", "AWS managed key", "s3:GetObject",
				strings.TrimSpace(tc.prev), strings.TrimSpace(tc.next)} {
				if !strings.Contains(w[0], want) {
					t.Errorf("widening %q doesn't say %q", w[0], want)
				}
			}
		})
	}
}

// TestWatchScopeWidenings_KeyOfSpacesIsNoKey pins #2910 review round 1: the
// removal check compared s3_config.kms_key_id untrimmed, but runEncryption
// trims it, so a config whose key was only spaces stored under the bucket's
// default encryption while a move to it from a key was no removal, and a
// move from one to no key was a false one.
func TestWatchScopeWidenings_KeyOfSpacesIsNoKey(t *testing.T) {
	const cmk = "arn:aws:kms:us-west-2:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	enc := func(k string) *GhostShipConfig {
		c := validConfig()
		c.S3Config.KMSKeyID = k
		return c
	}
	for _, tc := range []struct {
		name, prev, next string
		removed          bool
	}{
		{"a key to spaces", cmk, "   ", true},
		{"a padded key to spaces", " " + cmk + " ", "\t", true},
		{"spaces to no key", "  ", "", false},
		{"no key to spaces", "", "  ", false},
		{"a key kept, padded", cmk, " " + cmk, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := WatchScopeWidenings(enc(tc.prev), enc(tc.next))
			if !tc.removed {
				if len(w) != 0 {
					t.Fatalf("widenings = %q, want none", w)
				}
				return
			}
			want := "s3_config.kms_key_id removed (was \"" + cmk + "\")"
			if len(w) != 1 || !strings.Contains(w[0], want) {
				t.Fatalf("widenings = %q, want one saying %q", w, want)
			}
		})
	}
}
