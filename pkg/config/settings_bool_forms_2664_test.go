package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// TestReadFileSettings_BooleanSpellingsQuotedAndPlain pins #2664: a boolean
// key reads each spelling the same whatever its form. Written plain, every
// spelling the keys take is read as its value; quoted, or tagged !!str, each
// is a string, and refused, saying so. A quoted "yes", "on" or "off" was
// read as a boolean, by yaml.v3's YAML 1.1 compatibility, while a quoted
// "true" was refused (#1460), so whether quotes were refused hung on the
// word inside them. Values that are no boolean are refused in any form.
//
// #2664 review: an explicit !!bool tag says the value is a boolean, quoted or
// not, so each spelling under it is read as its value: !!bool "true" is
// valid YAML that v0.54.0 read as true, and the quoted-value check, made
// before any tag's, refused it. upload_history_location, which reads a
// boolean or a path, reads each form as the boolean keys do: a boolean, or
// for a quoted or !!str value, the path it spells (#2618).
func TestReadFileSettings_BooleanSpellingsQuotedAndPlain(t *testing.T) {
	spellings := []struct {
		word string
		want bool
	}{
		{"true", true}, {"True", true}, {"TRUE", true},
		{"yes", true}, {"Yes", true}, {"YES", true},
		{"on", true}, {"On", true}, {"ON", true},
		{"y", true}, {"Y", true},
		{"false", false}, {"False", false}, {"FALSE", false},
		{"no", false}, {"No", false}, {"NO", false},
		{"off", false}, {"Off", false}, {"OFF", false},
		{"n", false}, {"N", false},
	}
	type form struct {
		name, format string // format's %s is the word
		plain        bool   // a boolean, read as one
		why          string // the refusal says why, for one that isn't
	}
	forms := []form{
		{name: "plain", format: "%s", plain: true},
		{name: "double-quoted", format: `"%s"`, why: "a quoted value is a string, so remove the quotes"},
		{name: "single-quoted", format: `'%s'`, why: "a quoted value is a string, so remove the quotes"},
		{name: "tagged !!str", format: "!!str %s", why: "a value tagged !!str is a string, so remove the tag"},
		{name: "tagged !!bool", format: "!!bool %s", plain: true},
		{name: "tagged !!bool, double-quoted", format: `!!bool "%s"`, plain: true},
		{name: "tagged !!bool, single-quoted", format: `!!bool '%s'`, plain: true},
	}
	for _, sp := range spellings {
		for _, f := range forms {
			value := strings.Replace(f.format, "%s", sp.word, 1)
			t.Run(f.name+" "+sp.word, func(t *testing.T) {
				// The boolean-or-path key reads a boolean as "true" or "",
				// and a value that isn't one as the path it spells.
				h, err := ReadFileSettings(writeSettingsFile(t, "cost_control:\n  upload_history_location: "+value+"\n"))
				if err != nil {
					t.Fatalf("upload_history_location: %s refused: %v", value, err)
				}
				wantHistory := sp.word
				if f.plain {
					wantHistory = map[bool]string{true: "true", false: ""}[sp.want]
				}
				if h.UploadHistory != wantHistory {
					t.Errorf("upload_history_location: %s read as %q, want %q", value, h.UploadHistory, wantHistory)
				}

				// #2889: and each magika boolean, as the upload commands read
				// it (ReadMagika), after the check every command makes.
				for _, key := range magikaBoolKeys {
					if strings.HasPrefix(f.format, "!!bool") && !coreBool(sp.word) {
						// viper's YAML parse refuses !!bool yes, of any key,
						// before a reader sees it.
						continue
					}
					name := strings.TrimPrefix(key, "magika.")
					m, err := readMagikaText(t, "magika:\n  "+name+": "+value+"\n")
					if !f.plain {
						if err == nil {
							t.Errorf("%s: %s read; a %s value is a string", key, value, f.name)
						} else if want := key + " must be true or false"; !strings.Contains(err.Error(), want) ||
							!strings.Contains(err.Error(), f.why) {
							t.Errorf("%s: %s: error %q doesn't say %q and %q", key, value, err, want, f.why)
						}
						continue
					}
					if err != nil {
						t.Errorf("%s: %s refused: %v", key, value, err)
						continue
					}
					if got := magikaBool(m, key); got != sp.want {
						t.Errorf("%s: %s read as %t, want %t", key, value, got, sp.want)
					}
				}

				s, err := ReadFileSettings(writeSettingsFile(t, "security:\n  require_encryption: "+value+"\n"))
				if f.plain {
					if err != nil {
						t.Fatalf("require_encryption: %s refused: %v", value, err)
					}
					if s.RequireEncryption != sp.want {
						t.Fatalf("require_encryption: %s read as %t, want %t", value, s.RequireEncryption, sp.want)
					}
					return
				}
				if err == nil {
					t.Fatalf("require_encryption: %s read as %t; a %s value is a string", value, s.RequireEncryption, f.name)
				}
				for _, want := range []string{"security.require_encryption must be true or false", `"` + sp.word + `"`, f.why} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q doesn't contain %q", err, want)
					}
				}
			})
		}
	}

	// No boolean, in any form.
	for _, word := range []string{"1", "0", "always", "maybe", "t", "f"} {
		for _, f := range forms {
			value := strings.Replace(f.format, "%s", word, 1)
			t.Run("not a boolean, "+f.name+" "+word, func(t *testing.T) {
				_, err := ReadFileSettings(writeSettingsFile(t, "storage:\n  sse_encryption: "+value+"\n"))
				if err == nil || !strings.Contains(err.Error(), "storage.sse_encryption must be true or false") {
					t.Fatalf("sse_encryption: %s: err = %v, want a refusal", value, err)
				}
			})
		}
	}
}

// readMagikaText checks the config file text as every command does
// (CheckConfigFile), then reads its magika section as the upload commands
// do (ReadMagika).
func readMagikaText(t *testing.T, text string) (*MagikaConfig, error) {
	t.Helper()
	p := writeSettingsFile(t, text)
	if err := CheckConfigFile(p); err != nil {
		return nil, err
	}
	cf, _, err := LoadConfigFile(p)
	if err != nil {
		t.Fatal(err)
	}
	v := viper.New()
	if err := cf.ReadInto(v); err != nil {
		t.Fatal(err)
	}
	m, err := ReadMagika(v)
	if err == nil && m == nil {
		t.Fatalf("ReadMagika read no magika section in %q", text)
	}
	return m, err
}

// coreBool reports whether word is a YAML 1.2 core boolean, which yaml.v3
// reads under a !!bool tag.
func coreBool(word string) bool {
	return slices.Contains([]string{"true", "True", "TRUE", "false", "False", "FALSE"}, word)
}

// magikaBool is m's boolean of key, one of magikaBoolKeys.
func magikaBool(m *MagikaConfig, key string) bool {
	return map[string]bool{
		"magika.enabled": m.Enabled, "magika.enable_cache": m.EnableCache,
		"magika.use_mime_type": m.UseMimeType, "magika.include_scores": m.IncludeScores,
	}[key]
}

// TestParseBool pins the spellings ParseBool reads, a boolean key's plain
// ones (#2664), which CARGOSHIP_UPLOAD_HISTORY takes too: no quotes, and no
// value that is empty or null.
func TestParseBool(t *testing.T) {
	for _, tc := range []struct {
		s        string
		want, ok bool
	}{
		{"true", true, true}, {"True", true, true}, {"yes", true, true}, {"ON", true, true}, {"y", true, true},
		{"false", false, true}, {"FALSE", false, true}, {"no", false, true}, {"off", false, true}, {"N", false, true},
		{"", false, false}, {"~", false, false}, {"null", false, false}, {"1", false, false}, {"0", false, false},
		{`"true"`, false, false}, {"/var/lib/history.json", false, false}, {"history.json", false, false},
	} {
		got, ok := ParseBool(tc.s)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseBool(%q) = %t, %t; want %t, %t", tc.s, got, ok, tc.want, tc.ok)
		}
	}
}
