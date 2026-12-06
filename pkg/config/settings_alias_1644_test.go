package config

import (
	"errors"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/yamlkeys"
)

// TestReadFileSettings_AliasesAndMergeKeys pins #1644: a read key reached
// through a YAML alias or a "<<" merge key was dropped without a word. flatten
// took an alias for a leaf, and str() read only scalars, so
// `security: *sec` with sec setting require_encryption: true turned
// enforcement off, and `kms_key_id: *k` meant no KMS key. Every read key now
// reads through both, as a YAML decoder does.
func TestReadFileSettings_AliasesAndMergeKeys(t *testing.T) {
	tests := []struct {
		name  string
		text  string
		check func(s *FileSettings) bool
		want  string
	}{
		// One row per read key, through an alias to its value.
		{"aws.region, alias", "r: &r eu-north-1\naws:\n  region: *r\n",
			func(s *FileSettings) bool { return s.Region == "eu-north-1" }, "Region eu-north-1"},
		{"aws.profile, alias", "p: &p research\naws:\n  profile: *p\n",
			func(s *FileSettings) bool { return s.Profile == "research" }, "Profile research"},
		{"storage.kms_key_id, alias", "k: &k alias/lab\nstorage:\n  kms_key_id: *k\n",
			func(s *FileSettings) bool { return s.KMSKeyID == "alias/lab" }, "KMSKeyID alias/lab"},
		{"storage.default_storage_class, alias", "c: &c glacier\nstorage:\n  default_storage_class: *c\n",
			func(s *FileSettings) bool { return s.StorageClass == "GLACIER" }, "StorageClass GLACIER"},
		{"storage.sse_encryption, alias", "f: &f false\nsecurity:\n  require_encryption: true\nstorage:\n  sse_encryption: *f\n",
			func(s *FileSettings) bool { return s.SSEDisabled }, "SSEDisabled"},
		{"security.require_encryption, alias", "t: &t true\nsecurity:\n  require_encryption: *t\n",
			func(s *FileSettings) bool { return s.RequireEncryption }, "RequireEncryption"},
		{"cost_control.budget_store_location, alias", "b: &b /srv/budgets\ncost_control:\n  budget_store_location: *b\n",
			func(s *FileSettings) bool { return s.BudgetStore == "/srv/budgets" }, "BudgetStore /srv/budgets"},
		{"cost_control.require_live_pricing, alias", "t: &t true\ncost_control:\n  require_live_pricing: *t\n",
			func(s *FileSettings) bool { return s.RequireLivePricing }, "RequireLivePricing"},
		{"cost_control.upload_history_location, alias", "h: &h /srv/history.jsonl\ncost_control:\n  upload_history_location: *h\n",
			func(s *FileSettings) bool { return s.UploadHistory == "/srv/history.jsonl" }, "UploadHistory /srv/history.jsonl"},
		{"cost_control.pricing.discounts, alias", "d: &d\n  - name: edp\n    percent: 10\ncost_control:\n  pricing:\n    discounts: *d\n",
			func(s *FileSettings) bool {
				return len(s.Pricing.Discounts) == 1 && s.Pricing.Discounts[0].Percent == 10
			}, "one 10% discount"},

		// A whole section through an alias: the issue's repro.
		{"security section, alias", "x-common: &sec\n  require_encryption: true\nsecurity: *sec\n",
			func(s *FileSettings) bool { return s.RequireEncryption }, "RequireEncryption"},
		{"storage section, alias", "x: &st\n  kms_key_id: alias/lab\nstorage: *st\n",
			func(s *FileSettings) bool { return s.KMSKeyID == "alias/lab" }, "KMSKeyID alias/lab"},
		{"pricing section, alias", "p: &p\n  discounts:\n    - name: edp\n      percent: 10\ncost_control:\n  pricing: *p\n",
			func(s *FileSettings) bool { return len(s.Pricing.Discounts) == 1 }, "one discount"},

		// Merge keys: a mapping, a list of them, and a key set beside them.
		{"security, merge", "base: &b\n  require_encryption: true\nsecurity:\n  <<: *b\n",
			func(s *FileSettings) bool { return s.RequireEncryption }, "RequireEncryption"},
		{"aws, merge beside a key", "base: &b\n  region: eu-north-1\naws:\n  <<: *b\n  profile: research\n",
			func(s *FileSettings) bool { return s.Region == "eu-north-1" && s.Profile == "research" }, "Region and Profile"},
		{"storage, merge of a list", "a: &a\n  kms_key_id: alias/a\nb: &b\n  default_storage_class: glacier\nstorage:\n  <<: [*a, *b]\n",
			func(s *FileSettings) bool { return s.KMSKeyID == "alias/a" && s.StorageClass == "GLACIER" }, "both keys"},
		{"a key beside a merge wins", "base: &b\n  kms_key_id: alias/base\nstorage:\n  <<: *b\n  kms_key_id: alias/own\n",
			func(s *FileSettings) bool { return s.KMSKeyID == "alias/own" }, "KMSKeyID alias/own"},
		{"an earlier merge wins", "a: &a\n  kms_key_id: alias/a\nb: &b\n  kms_key_id: alias/b\nstorage:\n  <<: [*a, *b]\n",
			func(s *FileSettings) bool { return s.KMSKeyID == "alias/a" }, "KMSKeyID alias/a"},
		{"cost_control, merge", "base: &b\n  require_live_pricing: true\ncost_control:\n  <<: *b\n",
			func(s *FileSettings) bool { return s.RequireLivePricing }, "RequireLivePricing"},
		{"pricing, merge", "base: &b\n  discounts:\n    - name: edp\n      percent: 10\ncost_control:\n  pricing:\n    <<: *b\n",
			func(s *FileSettings) bool { return len(s.Pricing.Discounts) == 1 }, "one discount"},
		{"a discount, merge", "d: &d\n  percent: 10\ncost_control:\n  pricing:\n    discounts:\n      - name: edp\n        <<: *d\n",
			func(s *FileSettings) bool {
				return len(s.Pricing.Discounts) == 1 && s.Pricing.Discounts[0].Percent == 10
			}, "a 10% discount"},
		{"override rates, merge", "r: &r\n  storage_per_gb_month: 0.003\ncost_control:\n  pricing:\n    price_overrides:\n      GLACIER:\n        <<: *r\n",
			func(s *FileSettings) bool {
				for _, o := range s.Pricing.PriceOverrides {
					return o.StoragePerGBMonth != nil && *o.StoragePerGBMonth == 0.003
				}
				return false
			}, "a GLACIER storage rate of 0.003"},
		{"egress waiver, merge", "w: &w\n  program: gdew\ncost_control:\n  pricing:\n    egress_waiver:\n      <<: *w\n",
			func(s *FileSettings) bool {
				return s.Pricing.EgressWaiver != nil && s.Pricing.EgressWaiver.Program == "gdew"
			}, "the GDEW waiver"},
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
			for _, k := range append(append([]string(nil), s.Unread...), s.CostControl...) {
				if strings.Contains(k, "<<") || isReadKey(k) {
					t.Errorf("%q is reported unread", k)
				}
			}
		})
	}
}

// TestReadFileSettings_UnreadKeysThroughAliases: a key nothing reads, reached
// through an alias or a merge key, is still reported, under the path it is
// read at (#1644).
func TestReadFileSettings_UnreadKeysThroughAliases(t *testing.T) {
	s, err := readSettingsFromText(t, "x: &sec\n  require_encryption: true\n  allowed_regions: [eu-north-1]\n"+
		"base: &b\n  max_retries: 5\nsecurity: *sec\naws:\n  <<: *b\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"security.allowed_regions", "aws.max_retries"} {
		found := false
		for _, k := range s.Unread {
			found = found || k == want
		}
		if !found {
			t.Errorf("Unread = %v, want it to name %s", s.Unread, want)
		}
	}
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
func TestReadFileSettings_EmptySectionsStillRead(t *testing.T) {
	for _, text := range []string{
		"aws:\n", "security: {}\n", "storage:\n  kms_key_id:\n", "aws:\n  region: ~\n", "e: &e {}\nsecurity: *e\n",
	} {
		s, err := readSettingsFromText(t, text)
		if err != nil {
			t.Errorf("%q: %v", text, err)
			continue
		}
		if s.Region != "" || s.KMSKeyID != "" || s.RequireEncryption {
			t.Errorf("%q: settings = %+v, want nothing set", text, s)
		}
		for _, k := range s.Unread {
			if k != "e" { // the anchor's own key is unread
				t.Errorf("%q: %s reported unread", text, k)
			}
		}
	}
}
