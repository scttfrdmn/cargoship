package config

import "testing"

// TestReadFileSettings_AQuotedStrayOrAnotherSectionsKeyIsRefused_3077 pins
// #3077's sixth review, which judged a quoted boolean stray by its spelling
// (warned of at the value read, refused otherwise) and only named a key of
// another section that sets nothing. Since #3171 each is refused as a key
// CargoShip doesn't read, quoted, tagged, null or blank alike.
func TestReadFileSettings_AQuotedStrayOrAnotherSectionsKeyIsRefused_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, key string }{
		{"require_encryption \"false\"", "aws:\n  require_encryption: \"false\"\n", "aws.require_encryption"},
		{"sse_encryption \"true\"", "aws:\n  sse_encryption: \"true\"\n", "aws.sse_encryption"},
		{"'true' beside security's true", "security:\n  require_encryption: true\naws:\n  require_encryption: 'true'\n",
			"aws.require_encryption"},
		{"a block of text false", "aws:\n  require_encryption: |\n    false\n", "aws.require_encryption"},
		{"require_encryption \"true\"", "aws:\n  require_encryption: \"true\"\n", "aws.require_encryption"},
		{"\"true\" beside security's false", "security:\n  require_encryption: false\naws:\n  require_encryption: \"true\"\n",
			"aws.require_encryption"},
		{"sse_encryption \"false\" written in security", "security:\n  sse_encryption: \"false\"\n", "security.sse_encryption"},
		{"require_encryption !!str true", "aws:\n  require_encryption: !!str true\n", "aws.require_encryption"},
		{"!!str \"true\" beside security's false",
			"security:\n  require_encryption: false\naws:\n  require_encryption: !!str \"true\"\n", "aws.require_encryption"},
		{"a null region in storage", "storage:\n  region: ~\n", "storage.region"},
		{"a blank region in security", "security:\n  region: \" \"\n", "security.region"},
		{"a region in storage", "storage:\n  region: eu-west-1\n", "storage.region"},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.key) })
	}
}
