package config

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// TestReadFileSettings_AnUnknownStorageKeyIsRefused_3063 pins #3063's second
// item: a key under storage that no section knows was only warned of. A
// misspelled kms_key_id, with security.require_encryption off, left new
// objects on S3's default encryption rather than the KMS key, and a
// misspelled default_storage_class stored in STANDARD. storage now takes
// #3048's rules, as cost_control and security do: a key no section knows is
// refused, written in place or brought in, and so is another section's key
// written in storage's own mapping. The old project plan's keys
// (lifecycle_enabled, replication) are refused too; no release read them.
func TestReadFileSettings_AnUnknownStorageKeyIsRefused_3063(t *testing.T) {
	const typo = " is not a key CargoShip reads: storage takes default_storage_class, kms_key_id and sse_encryption"
	for _, tc := range []struct{ name, text, want string }{
		{"a misspelled KMS key", "storage:\n  kms_key: alias/lab\n", "storage.kms_key (line 2)" + typo},
		{"a misspelled storage class", "storage:\n  default_storage_clas: GLACIER\n",
			"storage.default_storage_clas (line 2)" + typo},
		{"the plan's lifecycle_enabled", "storage:\n  default_bucket: research-archives\n  lifecycle_enabled: true\n",
			"storage.lifecycle_enabled (line 3)" + typo},
		{"the plan's replication", "storage:\n  replication:\n    enabled: true\n    destination_bucket: backup\n",
			"storage.replication (line 2)" + typo},
		{"a typo from a defaults block", "defaults: &d\n  kms_key: alias/lab\nstorage:\n  <<: *d\n",
			"storage.kms_key (line 2, through the alias at line 4)" + typo},
		{"a typo a read key aliases", "storage:\n  kms_key: &k alias/x\n  kms_key_id: *k\n", "storage.kms_key (line 2)" + typo},
		{"aws's region written in storage", "storage:\n  region: us-east-1\n",
			"storage.region (line 2) is a key of aws and metrics, not storage: move it under the section it is for, or remove it"},
		// #3077 review round 5: beside security's own true it sets nothing
		// other than what is read, and is warned of
		// (TestReadFileSettings_AStrayIsRefusedOnlyWhenItDiffersFromWhatIsRead_3077).
		{"require_encryption written in storage", "storage:\n  require_encryption: true\n",
			"storage.require_encryption (line 2) is a key of security, not storage: move it under security, or remove it"},
		{"an enabled written in storage", "storage:\n  enabled: true\n",
			"storage.enabled (line 2) is a key of cost_control, magika and metrics, not storage: " +
				"move it under the section it is for, or remove it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err == nil {
				t.Fatalf("ReadFileSettings took a storage key nothing reads (Unread %v, MergedIn %v):\n%s",
					s.Unread, s.MergedIn, tc.text)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ReadFileSettings = %v, want it to say %q", err, tc.want)
			}
			if err := CheckConfigFile(path); !errors.Is(err, ErrUnreadableConfig) {
				t.Fatalf("CheckConfigFile = %v, want ErrUnreadableConfig", err)
			}
		})
	}
}

// TestReadFileSettings_AKnownStorageKeyIsWarnedOf_3063: the keys storage
// knows and doesn't read, the struct's, are warned of, as before. So is
// another section's key a shared block brings in, or one written in a
// mapping the section it is for shares. (#3077 review round 2: storage_class,
// which docs/USER_GUIDE.md showed, is refused, saying to rename it:
// TestReadFileSettings_TheUserGuidesStorageClassIsRefused_3077.)
func TestReadFileSettings_AKnownStorageKeyIsWarnedOf_3063(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		unread     []string
		merged     []string
	}{
		{"the struct's unread keys", "storage:\n  default_bucket: b\n  object_tagging: {team: lab}\n  metadata_directive: COPY\n",
			[]string{"storage.default_bucket", "storage.metadata_directive", "storage.object_tagging.team"}, nil},
		{"a region from a block aws shares", "common: &c\n  region: us-east-1\n  kms_key_id: alias/k\naws:\n  <<: *c\n" +
			"storage:\n  <<: *c\n", []string{"aws.kms_key_id", "storage.region"}, []string{"aws.kms_key_id", "storage.region"}},
		{"a region in a mapping aws aliases", "storage: &s\n  kms_key_id: alias/k\n  region: us-east-1\naws: *s\n",
			[]string{"aws.kms_key_id", "storage.region"}, []string{"aws.kms_key_id", "storage.region"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want a key storage knows warned of", err)
			}
			if err := CheckConfigFile(path); err != nil {
				t.Fatalf("CheckConfigFile = %v, want every command to run", err)
			}
			if !slices.Equal(s.Unread, tc.unread) {
				t.Errorf("Unread = %v, want %v", s.Unread, tc.unread)
			}
			if got := slices.Sorted(maps.Keys(s.MergedIn)); !slices.Equal(got, tc.merged) {
				t.Errorf("MergedIn names %v, want %v", got, tc.merged)
			}
		})
	}
}

// TestStorageKeys_AreTheStructs_3063 pins storage's allow-list:
// StorageConfig's yaml keys, the same at every tag. A field added to the
// struct is known here, not refused. (#3077 review round 2: the old user
// guide's storage_class isn't among them.)
func TestStorageKeys_AreTheStructs_3063(t *testing.T) {
	var want []string
	typ := reflect.TypeFor[StorageConfig]()
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("yaml"), ",")
		want = append(want, name)
	}
	slices.Sort(want)
	if got := slices.Sorted(slices.Values(sectionKeys()["storage"])); !slices.Equal(got, want) {
		t.Errorf("storage knows %v, want %v", got, want)
	}
}
