package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReadFileSettings_OldDefaultStorageClasses pins the #2318 review: a
// file whose security.allowed_storage_classes is the six-class default an
// older setup wrote, in any order and in any YAML form, is told apart from a
// list someone chose, which every writer refuses. The key is unread either
// way.
func TestReadFileSettings_OldDefaultStorageClasses(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		want       bool
	}{
		{"block style, as setup wrote it", "security:\n    allowed_storage_classes:\n        - STANDARD\n        - STANDARD_IA\n" +
			"        - ONEZONE_IA\n        - INTELLIGENT_TIERING\n        - GLACIER\n        - DEEP_ARCHIVE\n", true},
		{"flow style, another order", "security:\n  allowed_storage_classes: [GLACIER, STANDARD, DEEP_ARCHIVE, STANDARD_IA, " +
			"INTELLIGENT_TIERING, ONEZONE_IA]\n", true},
		{"quoted", "security:\n  allowed_storage_classes: ['STANDARD', \"STANDARD_IA\", ONEZONE_IA, INTELLIGENT_TIERING, " +
			"GLACIER, DEEP_ARCHIVE]\n", true},
		{"through an alias", "x-classes: &c [STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, GLACIER, DEEP_ARCHIVE]\n" +
			"security:\n  allowed_storage_classes: *c\n", true},
		{"the key's case folded", "Security:\n  Allowed_Storage_Classes: [STANDARD, STANDARD_IA, ONEZONE_IA, " +
			"INTELLIGENT_TIERING, GLACIER, DEEP_ARCHIVE]\n", true},
		{"one class less", "security:\n  allowed_storage_classes: [STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, GLACIER]\n", false},
		{"one class more", "security:\n  allowed_storage_classes: [STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, " +
			"GLACIER, DEEP_ARCHIVE, GLACIER_IR]\n", false},
		{"one class twice", "security:\n  allowed_storage_classes: [STANDARD, STANDARD, ONEZONE_IA, INTELLIGENT_TIERING, " +
			"GLACIER, DEEP_ARCHIVE]\n", false},
		{"lower case, as no setup wrote it", "security:\n  allowed_storage_classes: [standard, standard_ia, onezone_ia, " +
			"intelligent_tiering, glacier, deep_archive]\n", false},
		{"a nested list", "security:\n  allowed_storage_classes: [[STANDARD], STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, " +
			"GLACIER, DEEP_ARCHIVE]\n", false},
		{"one value", "security:\n  allowed_storage_classes: STANDARD\n", false},
		{"unset", "security:\n  require_encryption: false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.yaml")
			require.NoError(t, os.WriteFile(path, []byte(floored(tc.yaml)), 0o600))
			s, err := ReadFileSettings(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, s.OldDefaultStorageClasses)
			if tc.name != "unset" {
				assert.Contains(t, s.Unread, allowedStorageClassesKey, "nothing reads it, default or not")
			}
		})
	}
}

// TestOldSetupStorageClasses_AreTheDefault: the list told apart is the one
// setup and config --show wrote, DefaultConfig's from v0.3.1 on. It is
// pinned as written then (#2318 review round 3), so a change to
// DefaultConfig doesn't change which files are told apart.
func TestOldSetupStorageClasses_AreTheDefault(t *testing.T) {
	assert.ElementsMatch(t, []string{"STANDARD", "STANDARD_IA", "ONEZONE_IA", "INTELLIGENT_TIERING", "GLACIER",
		"DEEP_ARCHIVE"}, oldSetupStorageClasses)
}

// TestOldSetupListsClass: GLACIER_IR came after the list an older setup
// wrote, so it is the one storage class the list doesn't name (#2318 review
// round 3). A class is matched as S3 spells it, whatever its case.
func TestOldSetupListsClass(t *testing.T) {
	for class, want := range map[string]bool{
		"STANDARD": true, "standard_ia": true, "onezone-ia": true, "INTELLIGENT_TIERING": true, "GLACIER": true,
		"DEEP_ARCHIVE": true, "GLACIER_IR": false, "glacier-ir": false, "": false,
	} {
		assert.Equal(t, want, OldSetupListsClass(class), class)
	}
}

// TestReadFileSettings_PolicyKeyAnchorAliasedByAReadKey pins the #2318
// review's round 3: a policy key whose value is an anchor that a read key
// aliases was taken for the read key's value (#1644) and dropped from
// Unread, so nothing refused it or warned of it. It is a policy all the
// same, and is in Unread; the read key still reads the value.
func TestReadFileSettings_PolicyKeyAnchorAliasedByAReadKey(t *testing.T) {
	for _, tc := range []struct{ name, yaml, key string }{
		{"allowed_storage_classes", "security:\n  allowed_storage_classes: &c GLACIER\nstorage:\n  default_storage_class: *c\n",
			"security.allowed_storage_classes"},
		{"allowed_regions", "security:\n  allowed_regions: &r us-east-1\naws:\n  region: *r\n", "security.allowed_regions"},
		{"under a policy key", "security:\n  max_file_size:\n    limit: &r us-east-1\naws:\n  region: *r\n",
			"security.max_file_size.limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.yaml")
			require.NoError(t, os.WriteFile(path, []byte(floored(tc.yaml)), 0o600))
			s, err := ReadFileSettings(path)
			require.NoError(t, err)
			assert.Equal(t, []string{tc.key}, s.Unread)
			assert.Empty(t, s.InertPolicyKeys)
			assert.True(t, s.Region == "us-east-1" || s.StorageClass == "GLACIER", "the read key reads it: %+v", s)
		})
	}

	t.Run("a key that isn't a policy key", func(t *testing.T) { // #1644, as before
		path := filepath.Join(t.TempDir(), "c.yaml")
		require.NoError(t, os.WriteFile(path, []byte(floored("x-region: &r us-east-1\naws:\n  region: *r\n")), 0o600))
		s, err := ReadFileSettings(path)
		require.NoError(t, err)
		assert.Empty(t, s.Unread)
	})
}

// TestReadFileSettings_InertPolicyKeys pins the #2318 review: a policy key
// set to a value that restricts nothing (no value, an empty list or mapping,
// a max_file_size of 0) is told apart from one that would restrict
// something, which every writer refuses.
func TestReadFileSettings_InertPolicyKeys(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		inert      []string
	}{
		{"no value", "security:\n  allowed_regions:\n", []string{"security.allowed_regions"}},
		{"null", "security:\n  allowed_regions: null\n  blocked_extensions: ~\n",
			[]string{"security.allowed_regions", "security.blocked_extensions"}},
		{"an empty list", "security:\n  blocked_extensions: []\n", []string{"security.blocked_extensions"}},
		{"an empty mapping", "security:\n  allowed_storage_classes: {}\n", []string{"security.allowed_storage_classes"}},
		{"an empty string", "security:\n  max_file_size: \"\"\n", []string{"security.max_file_size"}},
		{"a size of 0", "security:\n  max_file_size: 0\n", []string{"security.max_file_size"}},
		{"a size of 0 with a unit", "security:\n  max_file_size: 0GB\n", []string{"security.max_file_size"}},
		{"a size of 0.0 with a spaced unit", "security:\n  max_file_size: 0.0 MB\n", []string{"security.max_file_size"}},
		{"through an alias", "x-none: &n []\nsecurity:\n  blocked_extensions: *n\n", []string{"security.blocked_extensions"}},
		// #2318 review round 3: a mapping is read with its merges.
		{"a mapping merging an empty one", "security:\n  allowed_regions: {<<: {}}\n", []string{"security.allowed_regions"}},
		{"a mapping merging an empty alias", "x-e: &e {}\nsecurity:\n  allowed_regions:\n    <<: *e\n",
			[]string{"security.allowed_regions"}},
		{"a size of -0.00 bytes", "security:\n  max_file_size: -0.00 bytes\n", []string{"security.max_file_size"}},
		{"a size of .0 GiB", "security:\n  max_file_size: .0GiB\n", []string{"security.max_file_size"}},
		{"a mapping merging one with a key", "x-e: &e {a: 1}\nsecurity:\n  allowed_regions:\n    <<: *e\n", nil},
		// and a size is 0 as written: one that only rounds to 0, or a 0
		// followed by what isn't a unit, isn't.
		{"a size that underflows", "security:\n  max_file_size: 1e-400\n", nil},
		{"a size that underflows, with a unit", "security:\n  max_file_size: 1e-400 TB\n", nil},
		{"0x", "security:\n  max_file_size: 0x\n", nil},
		{"0 in exponent form", "security:\n  max_file_size: 0e5\n", nil},
		{"a sign alone", "security:\n  max_file_size: \"-\"\n", nil},
		{"a point alone, with a unit", "security:\n  max_file_size: . GB\n", nil},
		{"a list with an item", "security:\n  blocked_extensions: [.exe]\n", nil},
		{"one value for a list", "security:\n  allowed_regions: us-east-1\n", nil},
		{"a size", "security:\n  max_file_size: 10GB\n", nil},
		{"a size of 1", "security:\n  max_file_size: 1\n", nil},
		{"0 for a list key", "security:\n  allowed_regions: 0\n", nil},
		{"a mapping with a key", "security:\n  max_file_size:\n    limit: 0\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.yaml")
			require.NoError(t, os.WriteFile(path, []byte(floored(tc.yaml)), 0o600))
			s, err := ReadFileSettings(path)
			require.NoError(t, err)
			assert.Equal(t, tc.inert, s.InertPolicyKeys)
			for _, k := range tc.inert {
				assert.Contains(t, s.Unread, k, "nothing reads it")
			}
		})
	}
}
