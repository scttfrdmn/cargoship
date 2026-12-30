package config

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

// TestReadFileSettings_AMergedInEnabledIsExemptOnlyFromASharedBlock_3077
// pins #3077's second review, 1: an enabled that cost_control gets through a
// merge or an alias was taken for magika's or metrics' when either section
// merely knows the name, so `budget: &b {enabled: false}` merged into
// cost_control alone, the old docs' budget switch in an anchor, was warned
// of as another section's and not refused. It is exempt only when a section
// that knows enabled reaches the same block, and the note names that
// section.
func TestReadFileSettings_AMergedInEnabledIsExemptOnlyFromASharedBlock_3077(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		note       map[string]string
	}{
		{"a budget block cost_control alone merges", "budget: &b\n  enabled: false\ncost_control:\n  <<: *b\n", nil},
		{"a block metrics doesn't take, beside metrics' own", "b: &b\n  enabled: true\nmetrics:\n  enabled: true\n" +
			"cost_control:\n  <<: *b\n", nil},
		{"a block only magika shares", "d: &d\n  enabled: true\nmagika:\n  <<: *d\ncost_control:\n  <<: *d\n",
			map[string]string{"cost_control.enabled": "cost_control.enabled (line 2, through the alias at line 6) is ignored " +
				"here: it is a key of magika, which takes it from the same block, and no release read cost_control's. " +
				"Merge into cost_control only its own keys to quiet this"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatalf("ReadFileSettings = %v", err)
			}
			if !slices.Contains(s.CostControl, "cost_control.enabled") {
				t.Errorf("CostControl = %v, want cost_control.enabled in it", s.CostControl)
			}
			if !maps.Equal(s.MergedIn, tc.note) {
				t.Errorf("MergedIn = %v, want %v", s.MergedIn, tc.note)
			}
		})
	}
}

// TestReadFileSettings_TheUserGuidesStorageClassIsRefused_3077 pins #3077's
// second review, 2: storage.storage_class, which docs/USER_GUIDE.md showed
// from v0.3.1 to v0.13.2 and no release read, left every object in STANDARD
// where the user meant the class it names, as a misspelled
// default_storage_class does. It is refused, however it gets there, and the
// error says to rename it, with the value as default_storage_class takes it.
func TestReadFileSettings_TheUserGuidesStorageClassIsRefused_3077(t *testing.T) {
	const notRead = " is not a key CargoShip reads, so the writers store in STANDARD"
	for _, tc := range []struct{ name, text, want string }{
		{"the user guide's", "storage:\n  storage_class: deep-archive\n",
			"storage.storage_class (line 2)" + notRead + ", not deep-archive: rename it default_storage_class: DEEP_ARCHIVE"},
		{"merged in", "d: &d\n  storage_class: GLACIER_IR\nstorage:\n  <<: *d\n",
			"storage.storage_class (line 2, through the alias at line 4)" + notRead +
				", not GLACIER_IR: rename it default_storage_class: GLACIER_IR"},
		{"a class S3 doesn't have", "storage:\n  storage_class: glacierr\n",
			"storage.storage_class (line 2)" + notRead + ", not glacierr: rename it default_storage_class, " +
				"with a class S3 has"},
		{"beside default_storage_class", "storage:\n  storage_class: deep-archive\n  default_storage_class: GLACIER\n",
			"storage.storage_class (line 2) is not a key CargoShip reads: storage.default_storage_class (line 3), GLACIER, " +
				"is the class the writers use, so remove storage_class"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err == nil {
				t.Fatalf("ReadFileSettings took storage_class (Unread %v):\n%s", s.Unread, tc.text)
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

// TestReadFileSettings_AStraySafeguardOfAnotherValueIsRefused_3077 pins
// #3077's second review, 3: a safeguard key in another section was warned
// of whenever its own section set it, to any value, so
// security: {require_encryption: false} with aws: {require_encryption: true}
// passed, and the true had no effect. When the two differ, read as the
// reader reads them, the file is refused, naming both values and the one
// read, in place and brought in alike. When they are the same, or the
// stray one is in a block its own section takes too and writes over, it is
// warned of, as before.
func TestReadFileSettings_AStraySafeguardOfAnotherValueIsRefused_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"written in aws", "security:\n  require_encryption: false\naws:\n  require_encryption: true\n",
			"aws.require_encryption (line 4) is true, but security.require_encryption (line 2), the one read, is false: " +
				"set security.require_encryption as you mean it, and remove aws.require_encryption"},
		{"merged into aws", "security:\n  require_encryption: false\nd: &d\n  region: us-east-1\n  require_encryption: true\n" +
			"aws:\n  <<: *d\n",
			"aws.require_encryption (line 5, through the alias at line 7) is true, but security.require_encryption (line 2), " +
				"the one read, is false: set security.require_encryption as you mean it, and remove aws.require_encryption " +
				"from the anchor"},
		{"merged into security", "cost_control:\n  budget_store_location: ~/real.json\nd: &d\n" +
			"  budget_store_location: ~/shared.json\n  require_encryption: true\nsecurity:\n  <<: *d\n",
			"security.budget_store_location (line 4, through the alias at line 7) is ~/shared.json, but " +
				"cost_control.budget_store_location (line 2), the one read, is ~/real.json: set " +
				"cost_control.budget_store_location as you mean it, and remove security.budget_store_location from the anchor"},
		{"a KMS key in aws", "storage:\n  kms_key_id: alias/a\naws:\n  kms_key_id: alias/b\n",
			"aws.kms_key_id (line 4) is alias/b, but storage.kms_key_id (line 2), the one read, is alias/a: " +
				"set storage.kms_key_id as you mean it, and remove aws.kms_key_id"},
		{"another pricing", "cost_control:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\nupload:\n" +
			"  pricing:\n    discounts:\n      - {name: EDP, percent: 10}\n",
			"upload.pricing (line 6) differs from cost_control.pricing (line 2), the one read: " +
				"set cost_control.pricing as you mean it, and remove upload.pricing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err == nil {
				t.Fatalf("ReadFileSettings took a stray safeguard of another value (MergedIn %v):\n%s", s.MergedIn, tc.text)
			}
			if !strings.HasSuffix(err.Error(), tc.want) {
				t.Fatalf("ReadFileSettings = %v, want it to end %q", err, tc.want)
			}
			if err := CheckConfigFile(path); !errors.Is(err, ErrUnreadableConfig) {
				t.Fatalf("CheckConfigFile = %v, want ErrUnreadableConfig", err)
			}
		})
	}
	for _, tc := range []struct{ name, text string }{
		{"the same, spelled otherwise", "security:\n  require_encryption: yes\naws:\n  require_encryption: true\n"},
		{"the same KMS key, with spaces", "storage:\n  kms_key_id: alias/a\naws:\n  kms_key_id: ' alias/a '\n"},
		{"the same pricing", "cost_control:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\nupload:\n" +
			"  pricing:\n    discounts:\n      - name: EDP\n        percent: 5\n"},
		{"the same history, as a boolean", "cost_control:\n  upload_history_location: on\nlogging:\n  upload_history_location: true\n"},
		// A block security takes too, and writes over: a default, as round 4
		// has it, whichever section holds the anchor.
		{"in a mapping security merges, written over", "aws: &a\n  region: us-east-1\n  require_encryption: true\nsecurity:\n" +
			"  <<: *a\n  require_encryption: false\n"},
		{"a defaults block cost_control writes over", "common: &c\n  budget_store_location: /shared.json\n" +
			"  require_encryption: true\ncost_control:\n  <<: *c\n  budget_store_location: /real.json\nsecurity:\n  <<: *c\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			if _, err := ReadFileSettings(path); err != nil {
				t.Fatalf("ReadFileSettings = %v, want a stray safeguard of the same value warned of", err)
			}
		})
	}
}
