package config

import (
	"errors"
	"strings"
	"testing"
)

// TestReadFileSettings_BooleanKeysRefuseNonBool pins #1460: a boolean key the
// file sets to anything but true or false is refused, naming the key and the
// value. security.require_encryption: "true" (quoted) used to decode as unset,
// so enforcement was silently off while config --show printed true.
func TestReadFileSettings_BooleanKeysRefuseNonBool(t *testing.T) {
	for _, tc := range []struct {
		name, text, key, value string
	}{
		{"quoted true", "security:\n  require_encryption: \"true\"\n", "security.require_encryption", `"true"`},
		{"one", "security:\n  require_encryption: 1\n", "security.require_encryption", `"1"`},
		{"word", "security:\n  require_encryption: always\n", "security.require_encryption", `"always"`},
		{"empty", "security:\n  require_encryption:\n", "security.require_encryption", "an empty value"},
		{"list", "security:\n  require_encryption: [true]\n", "security.require_encryption", "a list"},
		{"sse quoted false", "storage:\n  sse_encryption: \"false\"\n", "storage.sse_encryption", `"false"`},
		{"sse zero", "storage:\n  sse_encryption: 0\n", "storage.sse_encryption", `"0"`},
		{"live pricing", "cost_control:\n  require_live_pricing: sometimes\n", requireLivePricingKey, `"sometimes"`},
		{"live pricing empty", "cost_control:\n  require_live_pricing: ~\n", requireLivePricingKey, "an empty value"},
		// #2889: the magika booleans too. A quoted "true" or a 1 turned
		// detection on, through viper's loose decode.
		{"magika quoted true", "magika:\n  enabled: \"true\"\n", "magika.enabled", `"true"`},
		{"magika one", "magika:\n  enabled: 1\n", "magika.enabled", `"1"`},
		{"magika cache word", "magika:\n  enable_cache: always\n", "magika.enable_cache", `"always"`},
		{"magika mime empty", "magika:\n  use_mime_type:\n", "magika.use_mime_type", "an empty value"},
		{"magika scores quoted yes", "magika:\n  include_scores: \"yes\"\n", "magika.include_scores", `"yes"`},
		{"magika list", "magika:\n  enabled: [true]\n", "magika.enabled", "a list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSettingsFile(t, tc.text)
			_, err := ReadFileSettings(p)
			if err == nil {
				t.Fatalf("ReadFileSettings accepted %q", tc.text)
			}
			msg := err.Error()
			for _, want := range []string{p, tc.key + " must be true or false", tc.value} {
				if !strings.Contains(msg, want) {
					t.Errorf("error %q doesn't contain %q", msg, want)
				}
			}
			if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
				t.Errorf("CheckConfigFile = %v, want ErrUnreadableConfig", err)
			}
		})
	}
}

// TestReadFileSettings_BooleanKeysAccepted: real booleans still read, YAML 1.1
// spellings included, so a config that worked keeps working (#1460).
func TestReadFileSettings_BooleanKeysAccepted(t *testing.T) {
	for _, tc := range []struct {
		name, text     string
		require, noSSE bool
		requireLive    bool
	}{
		{"true", "security:\n  require_encryption: true\n", true, false, false},
		{"True", "security:\n  require_encryption: True\n", true, false, false},
		{"false", "security:\n  require_encryption: false\n", false, false, false},
		{"yes", "security:\n  require_encryption: yes\n", true, false, false},
		{"sse off", "storage:\n  sse_encryption: false\n", false, true, false},
		{"sse on", "storage:\n  sse_encryption: true\n", false, false, false},
		{"live", "cost_control:\n  require_live_pricing: true\n", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatal(err)
			}
			if s.RequireEncryption != tc.require || s.SSEDisabled != tc.noSSE || s.RequireLivePricing != tc.requireLive {
				t.Fatalf("got %+v", s)
			}
		})
	}
}
