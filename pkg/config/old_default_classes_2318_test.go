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
			require.NoError(t, os.WriteFile(path, []byte(tc.yaml), 0o600))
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
// DefaultConfig holds, which setup and config --show wrote.
func TestOldSetupStorageClasses_AreTheDefault(t *testing.T) {
	assert.ElementsMatch(t, DefaultConfig().Security.AllowedStorageClasses, oldSetupStorageClasses)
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
		{"a list with an item", "security:\n  blocked_extensions: [.exe]\n", nil},
		{"one value for a list", "security:\n  allowed_regions: us-east-1\n", nil},
		{"a size", "security:\n  max_file_size: 10GB\n", nil},
		{"a size of 1", "security:\n  max_file_size: 1\n", nil},
		{"0 for a list key", "security:\n  allowed_regions: 0\n", nil},
		{"a mapping with a key", "security:\n  max_file_size:\n    limit: 0\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.yaml), 0o600))
			s, err := ReadFileSettings(path)
			require.NoError(t, err)
			assert.Equal(t, tc.inert, s.InertPolicyKeys)
			for _, k := range tc.inert {
				assert.Contains(t, s.Unread, k, "nothing reads it")
			}
		})
	}
}
