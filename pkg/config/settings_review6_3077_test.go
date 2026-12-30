package config

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// TestReadFileSettings_AQuotedBooleanStrayIsJudgedByItsSpelling_3077 pins
// #3077's sixth review, 2: a stray boolean safeguard written quoted
// (aws: {require_encryption: "false"}) was compared as the string, which
// never equals a boolean, so one at its section's default stopped every
// command, though v0.56.0 ran the file. It is judged by its spelling: at
// the value read it is warned of, with a note that the quotes would be
// refused under its section; otherwise it is refused, naming the value and
// the quotes.
func TestReadFileSettings_AQuotedBooleanStrayIsJudgedByItsSpelling_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, key, note string }{
		{"require_encryption \"false\"", "aws:\n  require_encryption: \"false\"\n", "aws.require_encryption",
			"aws.require_encryption (line 2) is ignored here: it is a key of security, and \"false\", quoted, is a " +
				"string, which security.require_encryption would refuse: write it unquoted under security, or remove it"},
		{"sse_encryption \"true\"", "aws:\n  sse_encryption: \"true\"\n", "aws.sse_encryption",
			"aws.sse_encryption (line 2) is ignored here: it is a key of storage, and \"true\", quoted, is a " +
				"string, which storage.sse_encryption would refuse: write it unquoted under storage, or remove it"},
		{"'true' beside security's true", "security:\n  require_encryption: true\naws:\n  require_encryption: 'true'\n",
			"aws.require_encryption",
			"aws.require_encryption (line 4) is ignored here: it is a key of security, and \"true\", quoted, is a " +
				"string, which security.require_encryption would refuse: write it unquoted under security, or remove it"},
		{"a block of text false", "aws:\n  require_encryption: |\n    false\n", "aws.require_encryption",
			"aws.require_encryption (line 2) is ignored here: it is a key of security, and \"false\\n\", a block of " +
				"text, is a string, which security.require_encryption would refuse: write it on one line under " +
				"security, or remove it"},
	} {
		t.Run("warned: "+tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want %s warned of, as v0.56.0 ran it:\n%s", err, tc.key, tc.text)
			}
			if note := s.MergedIn[tc.key]; note != tc.note {
				t.Errorf("MergedIn[%s] = %q, want %q, a note that the quotes would be refused under its section", tc.key, note, tc.note)
			}
			if err := CheckConfigFile(path); err != nil {
				t.Fatalf("CheckConfigFile = %v, want nil", err)
			}
		})
	}
	for _, tc := range []struct{ name, text, want string }{
		{"require_encryption \"true\"", "aws:\n  require_encryption: \"true\"\n",
			"aws.require_encryption (line 2) is \"true\", quoted, a key of security, not aws, and security doesn't set " +
				"it, so it isn't in effect: write it unquoted under security, or remove it"},
		{"\"true\" beside security's false", "security:\n  require_encryption: false\naws:\n  require_encryption: \"true\"\n",
			"aws.require_encryption (line 4) is \"true\", quoted, but security.require_encryption (line 2), the one read, " +
				"is false: set security.require_encryption unquoted as you mean it, and remove aws.require_encryption"},
		{"sse_encryption \"false\" written in security", "security:\n  sse_encryption: \"false\"\n",
			"security.sse_encryption (line 2) is \"false\", quoted, a key of storage, not security: write it unquoted " +
				"under storage, or remove it"},
		{"require_encryption !!str true", "aws:\n  require_encryption: !!str true\n",
			"aws.require_encryption (line 2) is \"true\", tagged !!str, a key of security, not aws, and security " +
				"doesn't set it, so it isn't in effect: write it untagged under security, or remove it"},
		{"!!str \"true\" beside security's false",
			"security:\n  require_encryption: false\naws:\n  require_encryption: !!str \"true\"\n",
			"aws.require_encryption (line 4) is \"true\", quoted and tagged !!str, but security.require_encryption " +
				"(line 2), the one read, is false: set security.require_encryption unquoted and untagged as you mean " +
				"it, and remove aws.require_encryption"},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err == nil {
				t.Fatalf("ReadFileSettings took a quoted stray that differs from what is read (MergedIn %v):\n%s", s.MergedIn, tc.text)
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

// TestReadFileSettings_AnotherSectionsKeyThatSetsNothingIsNamed_3077 pins
// #3077's sixth review, 1, the rule the docs state for a key of another
// section written in cost_control's, security's or storage's own mapping: one
// that sets nothing (null, empty or blank) is only named on stderr; one that
// sets a value is refused.
func TestReadFileSettings_AnotherSectionsKeyThatSetsNothingIsNamed_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, key string }{
		{"a null region in storage", "storage:\n  region: ~\n", "storage.region"},
		{"a blank region in security", "security:\n  region: \" \"\n", "security.region"},
	} {
		t.Run("named: "+tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want %s only named", err, tc.key)
			}
			if !slices.Contains(s.Unread, tc.key) && s.MergedIn[tc.key] == "" {
				t.Errorf("%s isn't named: Unread %v, MergedIn %v", tc.key, s.Unread, s.MergedIn)
			}
		})
	}
	path := writeSettingsFile(t, "storage:\n  region: eu-west-1\n")
	_, err := ReadFileSettings(path)
	const want = "storage.region (line 2) is a key of aws and metrics, not storage: move it under the section it is for, or remove it"
	if err == nil || !strings.HasSuffix(err.Error(), want) {
		t.Fatalf("ReadFileSettings = %v, want it to end %q", err, want)
	}
}
