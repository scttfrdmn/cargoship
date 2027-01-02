package config

import (
	"strconv"
	"strings"
	"testing"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestReadFileSettings_MergedKeyInAnotherCase pins the #1769 review: a key a
// "<<" merge brings in, in another case than the mapping's own, wasn't
// refused. With base: &b {Region: us-west-2} and aws: {<<: *b, region:
// eu-west-1}, the writers read eu-west-1 (the merge's override), and viper,
// which sees two keys and keeps one, read us-west-2.
func TestReadFileSettings_MergedKeyInAnotherCase(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"an explicit key over a merged one", "base: &b\n  Region: us-west-2\naws:\n  <<: *b\n  region: eu-west-1\n",
			[]string{"aws.region is set twice", "Region (line 2)", "region (line 5)"}},
		{"two merged mappings", "a: &a\n  Region: us-west-2\nb: &b\n  region: eu-west-1\naws:\n  <<: [*a, *b]\n",
			[]string{"aws.region is set twice", "Region (line 2)", "region (line 4)"}},
		{"an inline merge", "aws:\n  <<: {Profile: p1}\n  profile: p2\n",
			[]string{"aws.profile is set twice", "Profile (line 2)", "profile (line 3)"}},
		// #3171 review: between read places, as docs/reference/configuration.md
		// shows it.
		{"a class's rates merged into another's", "cost_control:\n  pricing:\n    price_overrides:\n      GLACIER: &r\n" +
			"        Storage_Per_GB_Month: 0.003\n      DEEP_ARCHIVE:\n        <<: *r\n        storage_per_gb_month: 0.001\n",
			[]string{"storage_per_gb_month is set twice", "Storage_Per_GB_Month (line 5)", "storage_per_gb_month (line 8)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSettingsFile(t, tc.text)
			_, err := ReadFileSettings(p)
			if err == nil {
				t.Fatalf("ReadFileSettings accepted %q", tc.text)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q doesn't contain %q", err, want)
				}
			}
		})
	}

	// A merged key in the mapping's own case is YAML's override, and one in
	// another case with none of the mapping's own is read folded: both as
	// viper reads them. #3171 review: the merged mapping is a read one, a
	// class's rates merged into another class's, since an anchor under a name
	// nothing reads (base: &b) is refused.
	const rate = "cost_control.pricing.price_overrides.deep_archive.storage_per_gb_month"
	for _, tc := range []struct {
		name, text string
		want       float64
	}{
		{"an override in one case", "cost_control:\n  pricing:\n    price_overrides:\n      GLACIER: &r\n" +
			"        storage_per_gb_month: 0.003\n      DEEP_ARCHIVE:\n        <<: *r\n        storage_per_gb_month: 0.001\n", 0.001},
		{"a merged key alone", "cost_control:\n  pricing:\n    price_overrides:\n      GLACIER: &r\n" +
			"        Storage_Per_GB_Month: 0.003\n      DEEP_ARCHIVE:\n        <<: *r\n", 0.003},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(p)
			if err != nil {
				t.Fatalf("ReadFileSettings: %v", err)
			}
			if got := overrideStorage(s, awsconfig.StorageClassDeepArchive); got != tc.want {
				t.Errorf("DEEP_ARCHIVE's storage rate = %v, want %v", got, tc.want)
			}
			if got := viperString(t, p, rate); got != strconv.FormatFloat(tc.want, 'f', -1, 64) {
				t.Errorf("viper reads %s as %q, want %v", rate, got, tc.want)
			}
		})
	}
	// The same, under a name nothing reads: refused there.
	assertFileRefusesKeys(t, "base: &b\n  region: us-west-2\naws:\n  <<: *b\n  region: eu-west-1\n", "base.region")
}

// TestReadFileSettings_KeyInTwoCasesNothingReads pins the #1769 review: the
// refusal of a key set twice in two cases fired where nothing reads the key,
// and stopped every command with exit 2, where main reported both keys as
// unread. A key nothing reads is left as the file spells it, and, since
// #3171, refused as a key nothing reads: each is named.
func TestReadFileSettings_KeyInTwoCasesNothingReads(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"an unread section", "x-defaults:\n  Foo: 1\n  foo: 2\n", "x-defaults.Foo,x-defaults.foo"},
		// #3063: in aws, since storage refuses a key it doesn't know.
		{"an unread key in a read section", "aws:\n  Bogus: 1\n  bogus: 2\n  region: us-east-1\n", "aws.Bogus,aws.bogus"},
		{"an unread section, twice", "X-Defaults:\n  a: 1\nx-defaults:\n  b: 2\n", "X-Defaults.a,x-defaults.b"},
		// #3171: x-base is a template x-defaults merges; its keys are checked there.
		{"merged in", "x-base: &b\n  Foo: 1\nx-defaults:\n  <<: *b\n  foo: 2\n", "x-defaults.foo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readSettingsFromText(t, tc.text)
			assertRefusedKeys(t, err, strings.Split(tc.want, ",")...)
			if err != nil && strings.Contains(err.Error(), "twice") {
				t.Errorf("refused as a key set twice, which nothing reads: %v", err)
			}
		})
	}
}

// TestWriteConfigKeys_MatchesKeysAsTheyAreRead pins the #1769 review:
// WriteConfigKeys matched an existing key with strings.EqualFold, which takes
// the long s (ſ, U+017F) for an s, while viper and ReadFileSettings fold case
// with strings.ToLower, which doesn't. So setup wrote storage.kms_key_id into
// an ſtorage: section, and neither reader saw it. (Since #3171 ſtorage's
// key is refused, as one CargoShip doesn't read.)
func TestWriteConfigKeys_MatchesKeysAsTheyAreRead(t *testing.T) {
	p := writeSettingsFile(t, "ſtorage:\n  kms_key_id: alias/old\n")
	if _, err := WriteConfigKeys(p, map[string]string{"storage.kms_key_id": "alias/new"}, ""); err != nil {
		t.Fatal(err)
	}
	_, err := ReadFileSettings(p)
	assertRefusedKeys(t, err, "ſtorage.kms_key_id")
	if err != nil && strings.Contains(err.Error(), "storage.kms_key_id (line") &&
		!strings.Contains(err.Error(), "ſtorage.kms_key_id (line") {
		t.Errorf("the refusal names the storage.kms_key_id setup wrote: %v", err)
	}
	if got := viperString(t, p, "storage.kms_key_id"); got != "alias/new" {
		t.Errorf("viper reads storage.kms_key_id as %q, want alias/new", got)
	}
}

// TestReadFileSettings_NameKeyedAnchorAliasedWhereKeysAreRead pins the #1769
// review: a mapping reached first under storage.object_tagging or
// price_overrides kept its keys' case, at every alias of it. Aliased where
// its keys are read, ReadFileSettings read no Region where viper reads one.
func TestReadFileSettings_NameKeyedAnchorAliasedWhereKeysAreRead(t *testing.T) {
	_, err := readSettingsFromText(t, "storage:\n  object_tagging: &t\n    Region: us-west-2\naws: *t\n")
	want := "aws is the mapping storage.object_tagging is"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %v, want one containing %q", err, want)
	}
	// Keys in lower case read the same either way. Since #3171 object_tagging
	// is refused, as a key CargoShip doesn't read, not for its case.
	for _, text := range []string{
		"storage:\n  object_tagging: &t\n    region: us-west-2\naws: *t\n",
		"storage:\n  object_tagging: &t\n    Project: genome\nx-tags: *t\n",
	} {
		_, err := readSettingsFromText(t, text)
		assertRefusedKeys(t, err, "storage.object_tagging")
		if err != nil && strings.Contains(err.Error(), want) {
			t.Errorf("ReadFileSettings(%q) refused it for its case: %v", text, err)
		}
	}
}
