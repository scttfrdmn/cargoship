package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestLoadConfig_StorageClassAsTheWritersRead pins #1651 item 2: the class
// config --validate and --show load was matched case-sensitively, so
// "standard" was refused, though every writer upper-cases it and turns '-'
// into '_' (validateStorageClassFlag). A class no writer takes,
// REDUCED_REDUNDANCY among them, is still refused.
func TestLoadConfig_StorageClassAsTheWritersRead(t *testing.T) {
	for _, tc := range []struct {
		class string
		ok    bool
	}{
		{"STANDARD", true},
		{"standard", true},
		{" Glacier-IR ", true},
		{"deep_archive", true},
		{"REDUCED_REDUNDANCY", false},
		{"reduced-redundancy", false},
		{"GLACIERR", false},
	} {
		t.Run(tc.class, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(p, []byte(floored("storage:\n  default_storage_class: \""+tc.class+"\"\n")), 0o600); err != nil {
				t.Fatal(err)
			}
			err := NewManager().LoadConfig(p)
			if tc.ok && err != nil {
				t.Errorf("LoadConfig refused %q, which the writers take: %v", tc.class, err)
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), "invalid storage class")) {
				t.Errorf("LoadConfig(%q) = %v, want an invalid storage class error", tc.class, err)
			}
		})
	}
}

// TestReadFileSettings_MagikaKeysAnyCase pins #1651 item 3: the magika
// section is read through viper, which folds case, so Magika: / Enabled: is
// applied. The key report matched it exact-case and called it unread. A key
// viper doesn't read under any case is still reported. Since the #1614 nits
// follow-up every key is read whatever its case, as viper reads it, so
// aws.Region is read too, and the unread key is named in lower case. Since
// #3171 that key is refused.
func TestReadFileSettings_MagikaKeysAnyCase(t *testing.T) {
	read := func(text string) (*FileSettings, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte(floored(text)), 0o600); err != nil {
			t.Fatal(err)
		}
		return ReadFileSettings(p)
	}
	text := "Magika:\n  Enabled: true\n  Batch_Size: 10\n  TIMEOUT: 5s\n" + "aws:\n  Region: eu-west-1\n"
	s, err := read(text)
	if err != nil {
		t.Fatalf("viper reads every key in any case: %v", err)
	}
	if s.Region != "eu-west-1" {
		t.Errorf("Region = %q, want eu-west-1: aws.Region is aws.region", s.Region)
	}
	_, err = read("Magika:\n  Enabled: true\n  Typo: 1\nMagika_x: 1\n")
	assertRefusedKeys(t, err, "magika.typo", "magika_x")
}

// TestExampleConfig_NamesEveryCommandThatReadsAKey pins #1651 item 4: the
// generated example said default_storage_class and kms_key_id applied to
// upload and sync, and require_encryption to upload and sync, though since
// #1532 and #1459 create upload, migrate and ghostship run read them too, and
// resume checks require_encryption.
func TestExampleConfig_NamesEveryCommandThatReadsAKey(t *testing.T) {
	ex := GenerateExampleConfig()
	writers := "upload, sync, create upload, migrate and ghostship run"
	for key, want := range map[string]string{
		"default_storage_class": writers,
		"kms_key_id":            writers,
		"require_encryption":    writers,
	} {
		// The comment lines just above the key.
		re := regexp.MustCompile(`((?:#   #[^\n]*\n)+)#   ` + key + `:`)
		m := re.FindStringSubmatch(ex)
		if m == nil {
			t.Fatalf("no comment above %s in the example:\n%s", key, ex)
		}
		comment := strings.Join(strings.Fields(strings.ReplaceAll(m[1], "#", " ")), " ")
		if !strings.Contains(comment, want) {
			t.Errorf("the comment above %s, %q, doesn't name %s", key, comment, want)
		}
		if key == "require_encryption" && !strings.Contains(comment, "resume") {
			t.Errorf("the comment above require_encryption, %q, doesn't say resume checks it", comment)
		}
	}
}
