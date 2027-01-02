package config

import (
	"testing"
)

// TestReadFileSettings_AnAliasedTypoIsRefused_3048 pins #3048's review: a
// misspelled key whose value a read key aliases (require_encrypton: &t true,
// then sse_encryption: *t) was taken for an anchor the read key uses
// (#1644), so it was neither refused nor warned of, and the writers ran
// without a KMS key. A key of a section that the section doesn't read is
// refused wherever its value is used: under cost_control and security since
// #3048, and under every section since #3171.
func TestReadFileSettings_AnAliasedTypoIsRefused_3048(t *testing.T) {
	for _, tc := range []struct{ name, text, key string }{
		{"aliased by storage", "security:\n  require_encrypton: &t true\nstorage:\n  sse_encryption: *t\n",
			"security.require_encrypton"},
		{"aliased by magika", "security:\n  require_encrypton: &t true\nmagika:\n  enabled: *t\n", "security.require_encrypton"},
		{"aliased by security", "cost_control:\n  require_live_prices: &t true\nsecurity:\n  require_encryption: *t\n",
			"cost_control.require_live_prices"},
		{"aliased beside it", "security:\n  enc: &e true\n  require_encryption: *e\n", "security.enc"},
		{"written in place, aliasing", "common:\n  t: &t true\nsecurity:\n  require_encrypton: *t\n", "security.require_encrypton"},
		{"a typo in a shared anchor", "common: &c\n  region: us-east-1\n  require_encrypton: true\n" +
			"aws:\n  <<: *c\nsecurity:\n  <<: *c\n", "security.require_encrypton"},
		// #3048 warned of these two, under magika and aws.
		{"under magika", "magika:\n  enabeld: &t true\nsecurity:\n  require_encryption: *t\n", "magika.enabeld"},
		{"under aws", "aws:\n  regoin: &r us-east-1\n  region: *r\n", "aws.regoin"},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.key) })
	}
}

// TestReadFileSettings_AnAnchorOutsideTheSectionsIsRefused_3048: an anchor
// outside the sections, there only for a read key to alias, was read as a
// template, and the documented security: *common form read as before.
// #3171 review: it is a key nothing reads where it is written, and is
// refused, whoever aliases it: a misspelled section's key passed as one.
func TestReadFileSettings_AnAnchorOutsideTheSectionsIsRefused_3048(t *testing.T) {
	for _, tc := range []struct{ text, key string }{
		{"common:\n  enc: &e true\nsecurity:\n  require_encryption: *e\n", "common.enc"},
		{"aws:\n  region: us-east-1\ncommon: &common\n  require_encryption: true\nsecurity: *common\n",
			"common.require_encryption"},
		{"common: &c\n  require_encryption: true\nsecurity:\n  <<: *c\n", "common.require_encryption"},
	} {
		assertFileRefusesKeys(t, tc.text, tc.key)
	}
}

// TestReadFileSettings_ASharedAnchorsOtherKeysAreRefused_3048 pinned #3048's
// review rounds 1 to 6, which told a key a shared mapping brings into
// another section (region into security) apart from a misspelling: warned of
// as ignored there when a section sharing the mapping, or the key's own
// section, knew or set it, refused otherwise. Since #3171 every such key is
// one CargoShip doesn't read where it is, and is refused: a mapping merged
// or aliased into two sections holds only keys both read.
func TestReadFileSettings_ASharedAnchorsOtherKeysAreRefused_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		keys       []string
	}{
		{"merged", "common: &c\n  region: us-east-1\n  require_encryption: true\naws:\n  <<: *c\nsecurity:\n  <<: *c\n",
			[]string{"aws.require_encryption", "security.region"}},
		{"aliased", "common: &c\n  region: us-east-1\n  require_encryption: true\naws: *c\nsecurity: *c\n",
			[]string{"aws.require_encryption", "security.region"}},
		{"into cost_control", "common: &c\n  region: us-east-1\n  budget_store_location: /b.json\n  require_encryption: true\n" +
			"aws:\n  <<: *c\ncost_control:\n  <<: *c\nsecurity:\n  <<: *c\n",
			[]string{"aws.budget_store_location", "aws.require_encryption", "security.budget_store_location",
				"security.region", "cost_control.region", "cost_control.require_encryption"}},
		{"storage's keys, aliased into security alone", "sec: &sec\n  sse_encryption: true\n  kms_key_id: alias/x\nsecurity: *sec\n",
			[]string{"security.kms_key_id", "security.sse_encryption"}},
		{"cost_control's key, merged into security alone", "common: &c\n  budget_store_location: /b.json\nsecurity:\n  <<: *c\n",
			[]string{"security.budget_store_location"}},
		{"an aws key the CLI doesn't read", "common: &c\n  region: us-east-1\n  max_retries: 3\n  require_encryption: true\n" +
			"aws:\n  <<: *c\nsecurity:\n  <<: *c\n",
			[]string{"aws.max_retries", "aws.require_encryption", "security.max_retries", "security.region"}},
		{"a policy key, into cost_control", "common: &c\n  allowed_regions: [us-east-1]\n  require_encryption: true\n" +
			"security:\n  <<: *c\ncost_control:\n  <<: *c\n",
			[]string{"security.allowed_regions", "cost_control.allowed_regions",
				"cost_control.require_encryption"}},
		{"storage's own mapping, aliased", "storage: &s\n  sse_encryption: true\nsecurity: *s\n", []string{"security.sse_encryption"}},
		{"storage's key, from another anchor", "storage:\n  sse_encryption: true\ncommon: &c\n  sse_encryption: true\n" +
			"security:\n  <<: *c\n", []string{"security.sse_encryption"}},
		{"aws overrides the shared value", "common: &c\n  region: us-east-1\n  require_encryption: true\n" +
			"aws:\n  <<: *c\n  region: eu-west-1\nsecurity:\n  <<: *c\n",
			[]string{"aws.require_encryption", "security.region"}},
		{"a merge list's other item", "a: &a\n  region: us-east-1\n  require_encryption: true\nb: &b\n  region: eu-west-1\n" +
			"aws:\n  <<: [*a]\nsecurity:\n  <<: [*b, *a]\n", []string{"aws.require_encryption", "security.region"}},
		{"the anchor on security, aliased by aws", "security: &s\n  require_encryption: true\n  region: us-east-1\naws: *s\n",
			[]string{"aws.require_encryption", "security.region"}},
		{"a misspelled key in a shared anchor", "common: &c\n  region: us-east-1\n  require_encrypton: true\n" +
			"aws:\n  <<: *c\n  region: eu-west-1\nsecurity:\n  <<: *c\n", []string{"security.require_encrypton"}},
		{"a safeguard key no section sharing its anchor knows", "common: &c\n  region: us-east-1\n" +
			"  budget_store_location: /b.json\naws:\n  <<: *c\nsecurity:\n  <<: *c\n", []string{"security.budget_store_location"}},
		{"a shared key written over in security's own mapping", "common: &c\n  region: us-east-1\naws:\n  <<: *c\n" +
			"security:\n  <<: *c\n  region: eu-west-1\n", []string{"security.region"}},
		{"defaults' region, aws writing its own", "defaults: &d\n  region: us-east-1\n  require_encryption: true\n" +
			"security:\n  <<: *d\naws:\n  region: us-east-1\n", []string{"security.region"}},
		{"defaults' region, with no aws section", "defaults: &d\n  region: us-east-1\n  require_encryption: true\n" +
			"security:\n  <<: *d\n", []string{"security.region"}},
		{"a budget store cost_control sets itself", "defaults: &d\n  budget_store_location: /real.json\n" +
			"  require_encryption: true\nsecurity:\n  <<: *d\ncost_control:\n  budget_store_location: /real.json\n",
			[]string{"security.budget_store_location"}},
		{"a budget store no cost_control sets", "defaults: &d\n  budget_store_location: /b.json\n  require_encryption: true\n" +
			"security:\n  <<: *d\n", []string{"security.budget_store_location"}},
		{"require_encryption security doesn't set", "defaults: &d\n  budget_store_location: /b.json\n  require_encryption: true\n" +
			"cost_control:\n  <<: *d\n", []string{"cost_control.require_encryption"}},
		{"a typo from a defaults block", "defaults: &d\n  require_encrypton: true\nsecurity:\n  <<: *d\n",
			[]string{"security.require_encrypton"}},
		{"a budget merged into security", "d: &d\n  max_budget: 100\n  require_encryption: true\nsecurity:\n  <<: *d\n",
			[]string{"security.max_budget"}},
		{"a policy merged into cost_control", "d: &d\n  allowed_regions: [us-east-1]\n  budget_store_location: /b.json\n" +
			"cost_control:\n  <<: *d\n", []string{"cost_control.allowed_regions"}},
		{"beside a null budget store", "cost_control:\n  budget_store_location: ~\nd: &d\n  budget_store_location: /b.json\n" +
			"  require_encryption: true\nsecurity:\n  <<: *d\n", []string{"security.budget_store_location"}},
		{"beside an empty KMS key", "storage:\n  kms_key_id: ''\nd: &d\n  kms_key_id: alias/x\n  require_encryption: true\n" +
			"security:\n  <<: *d\n", []string{"security.kms_key_id"}},
		{"beside an empty pricing", "cost_control:\n  pricing: {}\nd: &d\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n" +
			"  require_encryption: true\nsecurity:\n  <<: *d\n", []string{"security.pricing"}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.keys...) })
	}
}
