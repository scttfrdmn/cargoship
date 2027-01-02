package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// TestCheckConfigFile_ReadsATaggedBooleanInEverySpelling pins #2940: #2664
// made the settings read a value tagged !!bool by its spelling, so
// security.require_encryption: !!bool off was documented as false, but viper,
// which reads the same file for the magika section and the struct, refused
// it ("cannot decode !!str `off` as a !!bool"), so every command stopped with
// exit 2. Each spelling a boolean key takes, tagged, quoted or not, is read
// alike by both readers, for a key the settings read and one viper reads.
func TestCheckConfigFile_ReadsATaggedBooleanInEverySpelling(t *testing.T) {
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
	for _, sp := range spellings {
		for _, format := range []string{"!!bool %s", `!!bool "%s"`, "!!bool '%s'", "!<tag:yaml.org,2002:bool> %s"} {
			value := strings.Replace(format, "%s", sp.word, 1)
			t.Run(value, func(t *testing.T) {
				p := writeSettingsFile(t, "security:\n  require_encryption: "+value+"\nmagika:\n  enabled: "+value+"\n")
				if err := CheckConfigFile(p); err != nil {
					t.Fatalf("CheckConfigFile refused %s: %v", value, err)
				}

				s, err := ReadFileSettings(p)
				if err != nil || s.RequireEncryption != sp.want {
					t.Fatalf("settings: require_encryption: %s read as %t (%v), want %t", value, s.RequireEncryption, err, sp.want)
				}

				cf, _, err := LoadConfigFile(p)
				if err != nil {
					t.Fatal(err)
				}
				v := viper.New()
				if err := cf.ReadInto(v); err != nil {
					t.Fatalf("viper refused %s: %v", value, err)
				}
				for _, key := range []string{"security.require_encryption", "magika.enabled"} {
					if got, ok := v.Get(key).(bool); !ok || got != sp.want {
						t.Errorf("viper: %s: %s read as %#v, want %t", key, value, v.Get(key), sp.want)
					}
				}

				m := NewManager()
				if err := m.ReadConfig(p); err != nil {
					t.Fatalf("Manager.ReadConfig refused %s: %v", value, err)
				}
				if c := m.GetConfig(); c.Security.RequireEncryption != sp.want || c.Magika.Enabled != sp.want {
					t.Errorf("struct: %s read as require_encryption %t, magika.enabled %t, want %t",
						value, c.Security.RequireEncryption, c.Magika.Enabled, sp.want)
				}
			})
		}
	}

	t.Run("through an alias", func(t *testing.T) {
		// #3171 review: the anchor is on a read key, as an anchor under a
		// name nothing reads (flag: &on) is refused.
		p := writeSettingsFile(t, "security:\n  require_encryption: &on !!bool on\nmagika:\n  enabled: *on\n")
		if err := CheckConfigFile(p); err != nil {
			t.Fatalf("CheckConfigFile refused an alias of !!bool on: %v", err)
		}
		m := NewManager()
		if err := m.ReadConfig(p); err != nil {
			t.Fatal(err)
		}
		if c := m.GetConfig(); !c.Security.RequireEncryption || !c.Magika.Enabled {
			t.Errorf("an alias of !!bool on read as require_encryption %t, magika.enabled %t, want true",
				c.Security.RequireEncryption, c.Magika.Enabled)
		}
	})

	// A value tagged !!bool that is no boolean is refused still, by both.
	for _, value := range []string{"!!bool maybe", "!!bool 1", `!!bool ""`} {
		t.Run("not a boolean, "+value, func(t *testing.T) {
			p := writeSettingsFile(t, "logging:\n  color: "+value+"\n")
			if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
				t.Fatalf("CheckConfigFile(%s) = %v, want ErrUnreadableConfig", value, err)
			}
		})
	}
}

// TestViperData_LeavesAFileWithNoTaggedSpellingAsItIs pins #2940's fix to the
// files it changes: viper is given the bytes read, unchanged, unless a value
// tagged !!bool is a spelling yaml.v3 doesn't read under the tag.
func TestViperData_LeavesAFileWithNoTaggedSpellingAsItIs(t *testing.T) {
	for _, text := range []string{
		"",
		"# only a comment\n",
		"security:\n  require_encryption: yes\n",
		"security:\n  require_encryption: !!bool true\nmagika:\n  enabled: !!bool \"False\"\n",
		"storage: [x\n",
		"a: !!bool maybe\n",
	} {
		data := []byte(text)
		if got := viperData(data); string(got) != text {
			t.Errorf("viperData(%q) = %q, want it unchanged", text, got)
		}
	}
}
