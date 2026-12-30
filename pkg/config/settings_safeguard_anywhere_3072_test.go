package config

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

// TestReadFileSettings_ASafeguardKeyInAnotherSectionIsRefused_3072 pins
// #3072: a safeguard key, one security or cost_control reads or storage's
// KMS key or sse_encryption, brought into or written in a section that
// isn't a safeguard section (aws, storage, upload, metrics, logging, cargohold) was
// only warned of when its own section doesn't set it, so the upload ran
// with no encryption requirement, or the budget gate enforced from the
// default store. It is refused, as #3048 refuses one brought into cost_control
// or security, an empty value in its own section counting as unset.
func TestReadFileSettings_ASafeguardKeyInAnotherSectionIsRefused_3072(t *testing.T) {
	const notInEffect = "doesn't set it, so it isn't in effect: set it under "
	for _, tc := range []struct{ name, text, want string }{
		{"require_encryption merged into aws", "defaults: &d\n  region: us-east-1\n  require_encryption: true\naws:\n  <<: *d\n",
			"aws.require_encryption (line 3, through the alias at line 5) is a key of security, not aws, and security " +
				notInEffect + "security, or remove it from the anchor"},
		{"a budget store merged into storage", "defaults: &d\n  budget_store_location: ~/b.json\nstorage:\n  <<: *d\n",
			"storage.budget_store_location (line 2, through the alias at line 4) is a key of cost_control, not storage, " +
				"and cost_control " + notInEffect + "cost_control, or remove it from the anchor"},
		{"a KMS key aliased into aws", "defaults: &d\n  region: us-east-1\n  kms_key_id: alias/k\naws: *d\n",
			"aws.kms_key_id (line 3, through the alias at line 4) is a key of storage, not aws, and storage " +
				notInEffect + "storage, or remove it from the anchor"},
		{"live pricing merged into metrics beside its enabled", "d: &d\n  enabled: true\n  require_live_pricing: true\n" +
			"metrics:\n  <<: *d\n",
			"metrics.require_live_pricing (line 3, through the alias at line 5) is a key of cost_control, not metrics, " +
				"and cost_control " + notInEffect + "cost_control, or remove it from the anchor"},
		{"require_encryption written in cargohold", "cargohold:\n  require_encryption: true\n",
			"cargohold.require_encryption (line 2) is a key of security, not cargohold, and security " + notInEffect +
				"security, or remove it"},
		{"a KMS key written in aws", "aws:\n  region: us-east-1\n  kms_key_id: alias/k\n",
			"aws.kms_key_id (line 3) is a key of storage, not aws, and storage " + notInEffect + "storage, or remove it"},
		{"pricing written in upload", "upload:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n",
			"upload.pricing (line 2) is a key of cost_control, not upload, and cost_control " + notInEffect +
				"cost_control, or remove it"},
		{"the upload history written in logging", "logging:\n  level: info\n  upload_history_location: true\n",
			"logging.upload_history_location (line 3) is a key of cost_control, not logging, and cost_control " +
				notInEffect + "cost_control, or remove it"},
		{"an empty budget store", "cost_control:\n  budget_store_location: ''\naws:\n  budget_store_location: ~/b.json\n",
			"aws.budget_store_location (line 4) is a key of cost_control, not aws, and cost_control " +
				notInEffect + "cost_control, or remove it"},
		{"a null KMS key", "storage:\n  kms_key_id: ~\naws:\n  kms_key_id: alias/k\n",
			"aws.kms_key_id (line 4) is a key of storage, not aws, and storage " + notInEffect + "storage, or remove it"},
		{"an empty pricing", "cost_control:\n  pricing: {}\nupload:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n",
			"upload.pricing (line 4) is a key of cost_control, not upload, and cost_control " + notInEffect +
				"cost_control, or remove it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err == nil {
				t.Fatalf("ReadFileSettings took a safeguard that isn't in effect (Unread %v, MergedIn %v):\n%s",
					s.Unread, s.MergedIn, tc.text)
			}
			if !strings.HasSuffix(err.Error(), tc.want) {
				t.Fatalf("ReadFileSettings = %v, want it to end %q", err, tc.want)
			}
			if err := CheckConfigFile(path); !errors.Is(err, ErrUnreadableConfig) {
				t.Fatalf("CheckConfigFile = %v, want ErrUnreadableConfig", err)
			}
		})
	}
}

// TestReadFileSettings_ASafeguardKeyInAnotherSectionIsWarnedOf_3072: one
// whose own section sets it, or that is the key of the section sharing the
// mapping it is written in, is in effect, and is warned of as before. A name
// more than one section knows, enabled (cost_control's old one, magika's,
// metrics'), isn't a safeguard key, and a key outside the sections is in an
// anchor, not a section: each is warned of, as in v0.56.0.
func TestReadFileSettings_ASafeguardKeyInAnotherSectionIsWarnedOf_3072(t *testing.T) {
	for _, tc := range []struct {
		name, text  string
		unread      []string
		note        map[string]string
		encryption  bool
		costControl []string
	}{
		{"security sets it, merged into aws", "security:\n  require_encryption: true\nd: &d\n  region: us-east-1\n" +
			"  require_encryption: true\naws:\n  <<: *d\n",
			[]string{"aws.require_encryption", "d.require_encryption"},
			map[string]string{"aws.require_encryption": "aws.require_encryption (line 5, through the alias at line 7) is " +
				"ignored here: it is a key of security. Merge into aws only its own keys to quiet this"}, true, nil},
		{"security sets it, written in aws", "security:\n  require_encryption: true\naws:\n  require_encryption: true\n",
			[]string{"aws.require_encryption"}, nil, true, nil},
		{"security shares aws's mapping", "aws: &a\n  region: us-east-1\n  require_encryption: true\nsecurity:\n  <<: *a\n",
			[]string{"aws.require_encryption", "security.region"},
			map[string]string{
				"aws.require_encryption": "aws.require_encryption (line 3) is ignored here: it is a key of security, " +
					"which shares aws's mapping. Give each section a mapping of its own keys to quiet this",
				"security.region": "security.region (line 2, through the alias at line 5) is ignored here: it is a key of " +
					"aws and metrics. Merge into security only its own keys to quiet this",
			}, true, nil},
		{"an enabled merged into aws", "d: &d\n  enabled: true\naws:\n  <<: *d\n",
			[]string{"aws.enabled", "d.enabled"},
			map[string]string{"aws.enabled": "aws.enabled (line 2, through the alias at line 4) is ignored here: it is a key " +
				"of cost_control, magika and metrics. Merge into aws only its own keys to quiet this"}, false, nil},
		{"an enabled written in logging", "logging:\n  enabled: true\n", []string{"logging.enabled"}, nil, false, nil},
		{"a safeguard key outside the sections", "defaults:\n  require_encryption: true\n",
			[]string{"defaults.require_encryption"}, nil, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want a key in effect, or no safeguard, warned of", err)
			}
			if err := CheckConfigFile(path); err != nil {
				t.Fatalf("CheckConfigFile = %v, want every command to run", err)
			}
			if !slices.Equal(s.Unread, tc.unread) {
				t.Errorf("Unread = %v, want %v", s.Unread, tc.unread)
			}
			if !maps.Equal(s.MergedIn, tc.note) {
				t.Errorf("MergedIn = %v, want %v", s.MergedIn, tc.note)
			}
			if s.RequireEncryption != tc.encryption {
				t.Errorf("RequireEncryption = %v, want %v", s.RequireEncryption, tc.encryption)
			}
			if !slices.Equal(s.CostControl, tc.costControl) {
				t.Errorf("CostControl = %v, want %v", s.CostControl, tc.costControl)
			}
		})
	}
}

// TestSafeguardKeys_AreKnownOnlyByTheirSection_3072 pins what #3072's rule
// stands on: a safeguard key is refused elsewhere only when its own section
// is the one section that knows it, so each is known by that section alone.
// A section that comes to know one too (upload.kms_key_id) would turn its
// refusal into a warning; this fails first. enabled, which three sections
// know, is pinned as not one.
func TestSafeguardKeys_AreKnownOnlyByTheirSection_3072(t *testing.T) {
	known := sectionKeys()
	sections := slices.Sorted(maps.Keys(known))
	home := map[string]string{}
	for _, g := range safeguardSections {
		for _, child := range g.safeguards {
			home[child] = g.name
		}
	}
	if len(home) != 7 {
		t.Errorf("the safeguard keys are %v, want cost_control's four read keys, require_encryption, "+
			"kms_key_id and sse_encryption", home)
	}
	for _, child := range slices.Sorted(maps.Keys(home)) {
		if got := knownElsewhere(known, sections, "", child); !slices.Equal(got, []string{home[child]}) {
			t.Errorf("%s is known by %v, want only %s", child, got, home[child])
		}
	}
	if got, want := knownElsewhere(known, sections, "", "enabled"), []string{costControlSection, "magika", "metrics"}; !slices.Equal(got, want) {
		t.Errorf("enabled is known by %v, want %v", got, want)
	}
}

// TestReadFileSettings_AMergedInOldDocsEnabledIsWarnedOf_3063 pins #3063's
// first item where it meets a name other sections share: cost_control's
// enabled, from the old docs, is refused by the writers, but one a defaults
// block brings in, a key magika's and metrics' too, is that block's, so it
// is warned of as ignored in cost_control, not refused. Written in place it
// is the old docs' key, and in CostControl with no note.
func TestReadFileSettings_AMergedInOldDocsEnabledIsWarnedOf_3063(t *testing.T) {
	for _, tc := range []struct {
		name, text  string
		costControl []string
		note        map[string]string
	}{
		{"merged in", "d: &d\n  enabled: true\nmetrics:\n  <<: *d\ncost_control:\n  <<: *d\n",
			[]string{"cost_control.enabled"},
			map[string]string{"cost_control.enabled": "cost_control.enabled (line 2, through the alias at line 6) is ignored " +
				"here: it is a key of metrics, which takes it from the same block, and no release read cost_control's. " +
				"Merge into cost_control only its own keys to quiet this"}},
		{"aliased", "metrics: &m\n  enabled: true\ncost_control: *m\n",
			[]string{"cost_control.enabled"},
			map[string]string{"cost_control.enabled": "cost_control.enabled (line 2, through the alias at line 3) is ignored " +
				"here: it is a key of metrics, which takes it from the same block, and no release read cost_control's. " +
				"Merge into cost_control only its own keys to quiet this"}},
		{"written in place", "cost_control:\n  enabled: true\n", []string{"cost_control.enabled"}, nil},
		{"written in a mapping metrics aliases", "cost_control: &c\n  enabled: true\nmetrics: *c\n",
			[]string{"cost_control.enabled"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want the key warned of", err)
			}
			if !slices.Equal(s.CostControl, tc.costControl) {
				t.Errorf("CostControl = %v, want %v", s.CostControl, tc.costControl)
			}
			if !maps.Equal(s.MergedIn, tc.note) {
				t.Errorf("MergedIn = %v, want %v", s.MergedIn, tc.note)
			}
		})
	}
}
