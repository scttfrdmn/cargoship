package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// readPolicyFile writes yaml, floored, and reads it as the commands do.
func readPolicyFile(t *testing.T, yaml string) (*FileSettings, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.yaml")
	require.NoError(t, os.WriteFile(path, []byte(floored(yaml)), 0o600))
	return ReadFileSettings(path)
}

// TestReadFileSettings_OldDefaultStorageClasses pinned the #2318 review: a
// security.allowed_storage_classes that was the six-class default an older
// setup wrote was told apart from a list someone chose, which every writer
// refused. Since #3171 nothing tells them apart: the key is refused by every
// command, default or not, in any YAML form.
func TestReadFileSettings_OldDefaultStorageClasses(t *testing.T) {
	for _, tc := range []struct{ name, yaml string }{
		{"block style, as setup wrote it", "security:\n    allowed_storage_classes:\n        - STANDARD\n        - STANDARD_IA\n" +
			"        - ONEZONE_IA\n        - INTELLIGENT_TIERING\n        - GLACIER\n        - DEEP_ARCHIVE\n"},
		{"flow style, another order", "security:\n  allowed_storage_classes: [GLACIER, STANDARD, DEEP_ARCHIVE, STANDARD_IA, " +
			"INTELLIGENT_TIERING, ONEZONE_IA]\n"},
		{"quoted", "security:\n  allowed_storage_classes: ['STANDARD', \"STANDARD_IA\", ONEZONE_IA, INTELLIGENT_TIERING, " +
			"GLACIER, DEEP_ARCHIVE]\n"},
		{"through an alias", "x-classes: &c [STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, GLACIER, DEEP_ARCHIVE]\n" +
			"security:\n  allowed_storage_classes: *c\n"},
		{"the key's case folded", "Security:\n  Allowed_Storage_Classes: [STANDARD, STANDARD_IA, ONEZONE_IA, " +
			"INTELLIGENT_TIERING, GLACIER, DEEP_ARCHIVE]\n"},
		{"one class less", "security:\n  allowed_storage_classes: [STANDARD, STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, GLACIER]\n"},
		{"a nested list", "security:\n  allowed_storage_classes: [[STANDARD], STANDARD_IA, ONEZONE_IA, INTELLIGENT_TIERING, " +
			"GLACIER, DEEP_ARCHIVE]\n"},
		{"one value", "security:\n  allowed_storage_classes: STANDARD\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readPolicyFile(t, tc.yaml)
			assertRefusedKeys(t, err, "security.allowed_storage_classes")
		})
	}
	_, err := readPolicyFile(t, "security:\n  require_encryption: false\n")
	require.NoError(t, err, "unset")
}

// TestReadFileSettings_PolicyKeyAnchorAliasedByAReadKey pins the #2318
// review's round 3: a policy key whose value is an anchor that a read key
// aliases was taken for the read key's value (#1644) and dropped from
// Unread, so nothing refused it or warned of it. It is a key nothing reads
// all the same, and is refused (#3171).
func TestReadFileSettings_PolicyKeyAnchorAliasedByAReadKey(t *testing.T) {
	for _, tc := range []struct{ name, yaml, key string }{
		{"allowed_storage_classes", "security:\n  allowed_storage_classes: &c GLACIER\nstorage:\n  default_storage_class: *c\n",
			"security.allowed_storage_classes"},
		{"allowed_regions", "security:\n  allowed_regions: &r us-east-1\naws:\n  region: *r\n", "security.allowed_regions"},
		{"under a policy key", "security:\n  max_file_size:\n    limit: &r us-east-1\naws:\n  region: *r\n",
			"security.max_file_size.limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readPolicyFile(t, tc.yaml)
			assertRefusedKeys(t, err, tc.key)
		})
	}

	// #3171 review: and so is one outside the sections, which was let
	// through as a template.
	t.Run("a key that isn't in a read section", func(t *testing.T) {
		_, err := readPolicyFile(t, "x-region: &r us-east-1\naws:\n  region: *r\n")
		assertRefusedKeys(t, err, "x-region")
	})
}

// TestReadFileSettings_InertPolicyKeys pinned the #2318 review: a policy key
// set to a value that restricts nothing (no value, an empty list or mapping,
// a max_file_size of 0) was told apart from one that would restrict
// something, which every writer refused. Since #3171 both are refused by
// every command, whatever the value, an empty one included.
func TestReadFileSettings_InertPolicyKeys(t *testing.T) {
	for _, tc := range []struct{ name, yaml, key string }{
		{"no value", "security:\n  allowed_regions:\n", "security.allowed_regions"},
		{"null", "security:\n  allowed_regions: null\n  blocked_extensions: ~\n", "security.blocked_extensions"},
		{"an empty list", "security:\n  blocked_extensions: []\n", "security.blocked_extensions"},
		{"an empty mapping", "security:\n  allowed_storage_classes: {}\n", "security.allowed_storage_classes"},
		{"an empty string", "security:\n  max_file_size: \"\"\n", "security.max_file_size"},
		{"a size of 0", "security:\n  max_file_size: 0\n", "security.max_file_size"},
		{"through an alias", "x-none: &n []\nsecurity:\n  blocked_extensions: *n\n", "security.blocked_extensions"},
		{"a mapping merging an empty one", "security:\n  allowed_regions: {<<: {}}\n", "security.allowed_regions"},
		{"a mapping merging an empty alias", "x-e: &e {}\nsecurity:\n  allowed_regions:\n    <<: *e\n",
			"security.allowed_regions"},
		{"a mapping merging one with a key", "x-e: &e {a: 1}\nsecurity:\n  allowed_regions:\n    <<: *e\n",
			"security.allowed_regions.a"},
		{"a list with an item", "security:\n  blocked_extensions: [.exe]\n", "security.blocked_extensions"},
		{"a size", "security:\n  max_file_size: 10GB\n", "security.max_file_size"},
		{"a mapping with a key", "security:\n  max_file_size:\n    limit: 0\n", "security.max_file_size.limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readPolicyFile(t, tc.yaml)
			assertRefusedKeys(t, err, tc.key)
		})
	}
}
