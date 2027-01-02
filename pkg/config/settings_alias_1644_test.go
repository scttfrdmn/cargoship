package config

import (
	"errors"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/yamlkeys"
	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestReadFileSettings_AliasesAndMergeKeys pins #1644: a read key set
// through a YAML alias or a "<<" merge key was dropped, so the file's
// security.require_encryption: true, say, enforced nothing. Each is read.
//
// #3171 review: the anchor of each is on a read key, since every key, at
// every position, must be one CargoShip reads. The rows whose anchor was
// under a name nothing reads, as a template (r: &r eu-north-1), are
// refused, naming it (refused, below).
func TestReadFileSettings_AliasesAndMergeKeys(t *testing.T) {
	tests := []struct {
		name  string
		text  string
		check func(s *FileSettings) bool
		want  string
	}{
		// One row per read key, through an alias to another read key's value.
		{"aws.region, alias", "aws:\n  profile: &r eu-north-1\n  region: *r\n",
			func(s *FileSettings) bool { return s.Region == "eu-north-1" }, "Region eu-north-1"},
		{"aws.profile, alias", "storage:\n  kms_key_id: &p research\naws:\n  profile: *p\n",
			func(s *FileSettings) bool { return s.Profile == "research" }, "Profile research"},
		{"storage.kms_key_id, alias", "aws:\n  profile: &k alias/lab\nstorage:\n  kms_key_id: *k\n",
			func(s *FileSettings) bool { return s.KMSKeyID == "alias/lab" }, "KMSKeyID alias/lab"},
		{"storage.default_storage_class, alias", "aws:\n  profile: &c glacier\nstorage:\n  default_storage_class: *c\n",
			func(s *FileSettings) bool { return s.StorageClass == "GLACIER" }, "StorageClass GLACIER"},
		{"storage.sse_encryption, alias", "magika:\n  enabled: &f false\nsecurity:\n  require_encryption: true\n" +
			"storage:\n  sse_encryption: *f\n",
			func(s *FileSettings) bool { return s.SSEDisabled }, "SSEDisabled"},
		{"security.require_encryption, alias", "magika:\n  enabled: &t true\nsecurity:\n  require_encryption: *t\n",
			func(s *FileSettings) bool { return s.RequireEncryption }, "RequireEncryption"},
		{"cost_control.budget_store_location, alias", "aws:\n  profile: &b /srv/budgets\ncost_control:\n  budget_store_location: *b\n",
			func(s *FileSettings) bool { return s.BudgetStore == "/srv/budgets" }, "BudgetStore /srv/budgets"},
		{"cost_control.require_live_pricing, alias", "magika:\n  enabled: &t true\ncost_control:\n  require_live_pricing: *t\n",
			func(s *FileSettings) bool { return s.RequireLivePricing }, "RequireLivePricing"},
		{"cost_control.upload_history_location, alias", "cost_control:\n  budget_store_location: &h /srv/history.jsonl\n" +
			"  upload_history_location: *h\n",
			func(s *FileSettings) bool { return s.UploadHistory == "/srv/history.jsonl" }, "UploadHistory /srv/history.jsonl"},

		// Merge keys, between places that read the same keys: a discount and
		// another, a class's rates and another's.
		{"a discount, merge", "cost_control:\n  pricing:\n    discounts:\n      - &d\n        name: edp\n        percent: 10\n" +
			"      - <<: *d\n        name: ppa\n",
			func(s *FileSettings) bool {
				return len(s.Pricing.Discounts) == 2 && s.Pricing.Discounts[1].Name == "ppa" && s.Pricing.Discounts[1].Percent == 10
			}, "a second 10% discount"},
		{"override rates, merge", "cost_control:\n  pricing:\n    price_overrides:\n      GLACIER: &r\n" +
			"        storage_per_gb_month: 0.003\n      DEEP_ARCHIVE:\n        <<: *r\n",
			func(s *FileSettings) bool { return overrideStorage(s, awsconfig.StorageClassDeepArchive) == 0.003 },
			"a DEEP_ARCHIVE storage rate of 0.003"},
		{"a key beside a merge wins", "cost_control:\n  pricing:\n    price_overrides:\n      GLACIER: &r\n" +
			"        storage_per_gb_month: 0.003\n      DEEP_ARCHIVE:\n        <<: *r\n        storage_per_gb_month: 0.001\n",
			func(s *FileSettings) bool { return overrideStorage(s, awsconfig.StorageClassDeepArchive) == 0.001 },
			"a DEEP_ARCHIVE storage rate of 0.001"},
		{"an earlier merge wins", "cost_control:\n  pricing:\n    price_overrides:\n      GLACIER: &a\n" +
			"        storage_per_gb_month: 0.003\n      GLACIER_IR: &b\n        storage_per_gb_month: 0.004\n" +
			"      DEEP_ARCHIVE:\n        <<: [*a, *b]\n",
			func(s *FileSettings) bool { return overrideStorage(s, awsconfig.StorageClassDeepArchive) == 0.003 },
			"a DEEP_ARCHIVE storage rate of 0.003"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, err := readSettingsFromText(t, tc.text)
			if err != nil {
				t.Fatalf("ReadFileSettings: %v", err)
			}
			if !tc.check(s) {
				t.Errorf("settings = %+v, want %s", s, tc.want)
			}
		})
	}

	// #3171 review: an anchor under a name nothing reads is refused there,
	// as any key CargoShip doesn't read is, whoever aliases or merges it.
	refused := []struct{ name, text, key string }{
		{"cost_control.pricing.discounts, alias", "d: &d\n  - name: edp\n    percent: 10\ncost_control:\n  pricing:\n    discounts: *d\n", "d"},
		{"security section, alias", "x-common: &sec\n  require_encryption: true\nsecurity: *sec\n", "x-common.require_encryption"},
		{"storage section, alias", "x: &st\n  kms_key_id: alias/lab\nstorage: *st\n", "x.kms_key_id"},
		{"pricing section, alias", "p: &p\n  discounts:\n    - name: edp\n      percent: 10\ncost_control:\n  pricing: *p\n", "p.discounts"},
		{"security, merge", "base: &b\n  require_encryption: true\nsecurity:\n  <<: *b\n", "base.require_encryption"},
		{"aws, merge beside a key", "base: &b\n  region: eu-north-1\naws:\n  <<: *b\n  profile: research\n", "base.region"},
		{"storage, merge of a list", "a: &a\n  kms_key_id: alias/a\nb: &b\n  default_storage_class: glacier\nstorage:\n  <<: [*a, *b]\n",
			"a.kms_key_id"},
		{"cost_control, merge", "base: &b\n  require_live_pricing: true\ncost_control:\n  <<: *b\n", "base.require_live_pricing"},
		{"pricing, merge", "base: &b\n  discounts:\n    - name: edp\n      percent: 10\ncost_control:\n  pricing:\n    <<: *b\n",
			"base.discounts"},
		{"a discount, merge of a template", "d: &d\n  percent: 10\ncost_control:\n  pricing:\n    discounts:\n      - name: edp\n        <<: *d\n",
			"d.percent"},
		{"egress waiver, merge", "w: &w\n  program: gdew\ncost_control:\n  pricing:\n    egress_waiver:\n      <<: *w\n", "w.program"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			assertFileRefusesKeys(t, tc.text, tc.key)
		})
	}
}

// overrideStorage is the storage rate the file's price override of class
// sets, or -1.
func overrideStorage(s *FileSettings, class awsconfig.StorageClass) float64 {
	if o, ok := s.Pricing.PriceOverrides[class]; ok && o.StoragePerGBMonth != nil {
		return *o.StoragePerGBMonth
	}
	return -1
}

// TestReadFileSettings_UnreadKeysThroughAliases: a key nothing reads, reached
// through an alias or a merge key, is still reported, under the path it is
// read at (#1644), and refused (#3171).
func TestReadFileSettings_UnreadKeysThroughAliases(t *testing.T) {
	_, err := readSettingsFromText(t, "x: &sec\n  require_encryption: true\n  allowed_regions: [eu-north-1]\n"+
		"base: &b\n  max_retries: 5\nsecurity: *sec\naws:\n  <<: *b\n")
	assertRefusedKeys(t, err, "security.allowed_regions", "aws.max_retries")
}

// TestReadFileSettings_NonScalarUnderAReadKey pins #1644's other half: a
// list or a mapping where a read key takes one value, or a read section set to
// a value, read as unset. Each is now refused, like a file that can't be
// parsed, so every command exits 2.
func TestReadFileSettings_NonScalarUnderAReadKey(t *testing.T) {
	tests := []struct {
		name, text, key, what string
	}{
		{"aws.region list", "aws:\n  region: [eu-north-1]\n", "aws.region", "a list"},
		{"aws.profile mapping", "aws:\n  profile: {name: research}\n", "aws.profile", "a mapping"},
		{"storage.kms_key_id list", "storage:\n  kms_key_id: [alias/lab]\n", "storage.kms_key_id", "a list"},
		{"storage.kms_key_id alias to a list", "k: &k [alias/lab]\nstorage:\n  kms_key_id: *k\n", "storage.kms_key_id", "a list"},
		{"storage.kms_key_id mapping", "storage:\n  kms_key_id:\n    id: alias/lab\n", "storage.kms_key_id", "a mapping"},
		{"storage.default_storage_class list", "storage:\n  default_storage_class: [GLACIER]\n", "storage.default_storage_class", "a list"},
		{"budget_store_location mapping", "cost_control:\n  budget_store_location: {path: /x}\n", budgetStoreKey, "a mapping"},
		{"upload_history_location list", "cost_control:\n  upload_history_location: [/x]\n", uploadHistoryKey, "a list"},
		{"security.require_encryption mapping, through a merge", "b: &b\n  require_encryption: {on: true}\nsecurity:\n  <<: *b\n",
			"security.require_encryption", "a mapping"},
		{"security set to a value", "security: true\n", "security", "a value"},
		{"security set to a list", "security: [require_encryption]\n", "security", "a list"},
		{"storage set to a value through an alias", "s: &s alias/lab\nstorage: *s\n", "storage", "a value"},
		{"cost_control set to a value", "cost_control: /srv/budgets\n", "cost_control", "a value"},
		{"a merge of a value", "aws:\n  <<: eu-north-1\n", "aws", "<<"},
		{"a merge of a value at the top level", "<<: 5\n", "the top level", "<<"},
		{"a merge of a value under an unread key", "aws:\n  extra:\n    <<: 5\n", "aws.extra", "<<"},
		{"a merge of a value in a discount", "cost_control:\n  pricing:\n    discounts:\n      - <<: 5\n", discountsKey + "[0]", "<<"},
		{"storage.kms_key_id empty mapping", "storage:\n  kms_key_id: {}\n", "storage.kms_key_id", "a mapping"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(p)
			if err == nil {
				t.Fatalf("ReadFileSettings accepted %q: %+v", tc.text, s)
			}
			for _, want := range []string{p, tc.key, tc.what} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q doesn't name %q", err, want)
				}
			}
			if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
				t.Errorf("CheckConfigFile = %v, want ErrUnreadableConfig (exit 2)", err)
			}
		})
	}
}

// TestReadPricing_BadMerge: the contract-pricing reader refuses a "<<" merge
// key of a value inside the egress waiver, the overrides and a class's rates
// (#1644). ReadFileSettings's flatten refuses these first; this is the
// pricing reader's own check.
func TestReadPricing_BadMerge(t *testing.T) {
	for _, tc := range []struct{ name, text, at string }{
		{"egress waiver", "cost_control:\n  pricing:\n    egress_waiver:\n      <<: 5\n", egressWaiverKey},
		{"overrides", "cost_control:\n  pricing:\n    price_overrides:\n      <<: 5\n", priceOverridesKey},
		{"rates", "cost_control:\n  pricing:\n    price_overrides:\n      GLACIER:\n        <<: 5\n", priceOverridesKey + ".GLACIER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(tc.text), &doc); err != nil {
				t.Fatal(err)
			}
			_, err := readPricing(yamlkeys.NewReader(maxExpandedKeys), doc.Content[0])
			if err == nil || !strings.Contains(err.Error(), tc.at) || !strings.Contains(err.Error(), "<<") {
				t.Errorf("readPricing = %v, want a merge-key error at %s", err, tc.at)
			}
		})
	}
}

// TestReadFileSettings_EmptySectionsStillRead: a bare or empty section, and an
// empty value under a string key, are unset, not refused (#1644 keeps #989's
// reading of them). A "~" is an empty value too: it read as the region "~".
// An empty anchor a section aliases is a template, not refused (#3171); one
// nothing aliases is.
func TestReadFileSettings_EmptySectionsStillRead(t *testing.T) {
	for _, text := range []string{
		"aws:\n", "security: {}\n", "storage:\n  kms_key_id:\n", "aws:\n  region: ~\n", "aws: &e {}\nsecurity: *e\n",
	} {
		s, err := readSettingsFromText(t, text)
		if err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		if s.Region != "" || s.KMSKeyID != "" || s.RequireEncryption {
			t.Errorf("%q: settings = %+v, want nothing set", text, s)
		}
	}
	_, err := readSettingsFromText(t, "e: &e {}\n")
	assertRefusedKeys(t, err, "e")
}
