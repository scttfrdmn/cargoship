package config

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

// viperString is what viper, which config --validate, config --show and the
// magika section read the file through, reads for key.
func viperString(t *testing.T, path, key string) string {
	t.Helper()
	v := viper.New()
	v.SetConfigType("yaml")
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		t.Fatalf("viper: %v", err)
	}
	return v.GetString(key)
}

// TestReadFileSettings_KeyCaseIsFoldedAsViperFoldsIt pins the #1614 nits
// follow-up: viper folds key case, so config --validate read
// Storage.Default_Storage_Class: glacierr as the storage class and failed,
// while ReadFileSettings, which every writer reads its settings through,
// matched keys exact-case, read no class, and only warned that the key had
// no effect. ReadFileSettings now folds case as viper does.
func TestReadFileSettings_KeyCaseIsFoldedAsViperFoldsIt(t *testing.T) {
	// #3063: the unread key is under AWS; storage refuses a key it doesn't know.
	p := writeSettingsFile(t, "Storage:\n  Default_Storage_Class: glacierr\nAWS:\n  Region: us-west-2\n  Bogus: 1\n"+
		"Security:\n  Require_Encryption: true\nCost_Control:\n  Pricing:\n    Discounts:\n      - Name: EDP\n        Percent: 10\n")
	if got := viperString(t, p, "storage.default_storage_class"); got != "glacierr" {
		t.Fatalf("viper reads storage.default_storage_class as %q; the test assumes it folds case", got)
	}
	s, err := ReadFileSettings(p)
	if err != nil {
		t.Fatalf("ReadFileSettings: %v", err)
	}
	if s.StorageClass != "GLACIERR" {
		t.Errorf("StorageClass = %q, want GLACIERR, the class viper reads", s.StorageClass)
	}
	if s.Region != "us-west-2" {
		t.Errorf("Region = %q, want us-west-2", s.Region)
	}
	if !s.RequireEncryption {
		t.Error("Security.Require_Encryption: true read as unset")
	}
	if len(s.Pricing.Discounts) != 1 || s.Pricing.Discounts[0].Percent != 10 {
		t.Errorf("Discounts = %+v, want the one 10%% discount", s.Pricing.Discounts)
	}
	if strings.Join(s.Unread, ",") != "aws.bogus" {
		t.Errorf("Unread = %q, want only aws.bogus", s.Unread)
	}

	// A key's scalar that an alias uses as a value keeps its case there, and
	// a name a user picks (a storage class, a tag) keeps its case in a
	// message.
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte("AWS:\n  &k Region: us-west-2\nstorage:\n  kms_key_id: *k\n"), &doc); err != nil {
		t.Fatal(err)
	}
	if err := foldKeyCase(doc.Content[0]); err != nil {
		t.Fatal(err)
	}
	// get is the value of key in mapping m, through an alias, or nil.
	get := func(m *yaml.Node, key string) *yaml.Node {
		for i := 0; m != nil && i+1 < len(m.Content); i += 2 {
			if m.Content[i].Value == key {
				if v := m.Content[i+1]; v.Kind == yaml.AliasNode {
					return v.Alias
				}
				return m.Content[i+1]
			}
		}
		return nil
	}
	region, kms := get(get(doc.Content[0], "aws"), "region"), get(get(doc.Content[0], "storage"), "kms_key_id")
	if region == nil || region.Value != "us-west-2" || kms == nil || kms.Value != "Region" {
		t.Errorf("got aws.region %v, storage.kms_key_id %v, want us-west-2 and Region", region, kms)
	}
	s, err = readSettingsFromText(t, "storage:\n  object_tagging:\n    Project: genome\n")
	if err != nil {
		t.Fatalf("ReadFileSettings: %v", err)
	}
	if strings.Join(s.Unread, ",") != "storage.object_tagging.Project" {
		t.Errorf("Unread = %q, want storage.object_tagging.Project", s.Unread)
	}
	_, err = readSettingsFromText(t, "cost_control:\n  pricing:\n    price_overrides:\n      Glacier: {Get_Per_1000: cheap}\n")
	if want := `price_overrides.Glacier.get_per_1000 must be a price in USD, not "cheap"`; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("error %v, want one containing %q", err, want)
	}
}

// TestReadFileSettings_KeySetTwiceUnderAnotherCaseIsRefused: a mapping that
// sets one key twice, in two cases, is refused. viper keeps one of them, and
// for a section the whole section (AWS: replaces aws:, dropping its region),
// so no reading of it can be the one both readers agree on.
func TestReadFileSettings_KeySetTwiceUnderAnotherCaseIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"a key", "storage:\n  kms_key_id: alias/a\n  KMS_Key_ID: alias/b\n",
			[]string{"storage.kms_key_id is set twice", "kms_key_id (line 2)", "KMS_Key_ID (line 3)"}},
		{"a section", "aws:\n  region: us-west-2\nAWS:\n  profile: p\n",
			[]string{"aws is set twice", "aws (line 1)", "AWS (line 3)"}},
		{"inside a list item", "cost_control:\n  pricing:\n    discounts:\n      - name: a\n        Name: b\n        percent: 1\n",
			[]string{"name is set twice", "name (line 4)", "Name (line 5)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSettingsFile(t, tc.text)
			_, err := ReadFileSettings(p)
			if err == nil {
				t.Fatalf("ReadFileSettings accepted %q", tc.text)
			}
			for _, want := range append([]string{p}, tc.want...) {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q doesn't contain %q", err, want)
				}
			}
			if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
				t.Errorf("CheckConfigFile = %v, want ErrUnreadableConfig", err)
			}
		})
	}
}

// TestWriteConfigKeys_MergesIntoAKeyOfAnotherCase: setup writes its keys
// into the file's own section whatever its case. A Storage: section got a
// second, storage:, section, which ReadFileSettings now refuses.
func TestWriteConfigKeys_MergesIntoAKeyOfAnotherCase(t *testing.T) {
	p := writeSettingsFile(t, "Storage:\n  KMS_Key_ID: alias/old\n  default_storage_class: GLACIER\n")
	if _, err := WriteConfigKeys(p, map[string]string{"storage.kms_key_id": "alias/new"}, ""); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(p)
	s, err := ReadFileSettings(p)
	if err != nil {
		t.Fatalf("ReadFileSettings of what setup wrote: %v\n%s", err, data)
	}
	if s.KMSKeyID != "alias/new" || s.StorageClass != "GLACIER" {
		t.Errorf("got KMS key %q, class %q, want alias/new and GLACIER:\n%s", s.KMSKeyID, s.StorageClass, data)
	}
	if got := viperString(t, p, "storage.kms_key_id"); got != "alias/new" {
		t.Errorf("viper reads storage.kms_key_id as %q, want alias/new:\n%s", got, data)
	}
}
