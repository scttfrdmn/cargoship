package config

import "testing"

// TestReadFileSettings_ASafeguardKeyInAnotherSectionIsRefused_3072 pins
// #3072: a safeguard key, one security or cost_control reads or storage's
// KMS key or sse_encryption, brought into or written in a section that isn't
// a safeguard section was only warned of when its own section doesn't set
// it, so the upload ran with no encryption requirement, or the budget gate
// enforced from the default store. #3072 refused it when its own section
// didn't set it, and warned of it otherwise, and of enabled, a name three
// sections knew, and of a key outside the sections (#3063 kept a merged-in
// old-docs enabled a warning too). Since #3171 each is refused as a key
// CargoShip doesn't read where it is.
func TestReadFileSettings_ASafeguardKeyInAnotherSectionIsRefused_3072(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		keys       []string
	}{
		{"require_encryption merged into aws", "defaults: &d\n  region: us-east-1\n  require_encryption: true\naws:\n  <<: *d\n",
			[]string{"aws.require_encryption"}},
		{"a budget store merged into storage", "defaults: &d\n  budget_store_location: ~/b.json\nstorage:\n  <<: *d\n",
			[]string{"storage.budget_store_location"}},
		{"a KMS key aliased into aws", "defaults: &d\n  region: us-east-1\n  kms_key_id: alias/k\naws: *d\n",
			[]string{"aws.kms_key_id"}},
		{"live pricing merged into metrics beside its enabled", "d: &d\n  enabled: true\n  require_live_pricing: true\n" +
			"metrics:\n  <<: *d\n", []string{"metrics.require_live_pricing", "metrics.enabled"}},
		{"require_encryption written in cargohold", "cargohold:\n  require_encryption: true\n",
			[]string{"cargohold.require_encryption"}},
		{"a KMS key written in aws", "aws:\n  region: us-east-1\n  kms_key_id: alias/k\n", []string{"aws.kms_key_id"}},
		{"pricing written in upload", "upload:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n",
			[]string{"upload.pricing"}},
		{"the upload history written in logging", "logging:\n  level: info\n  upload_history_location: true\n",
			[]string{"logging.upload_history_location", "logging.level"}},
		{"an empty budget store", "cost_control:\n  budget_store_location: ''\naws:\n  budget_store_location: ~/b.json\n",
			[]string{"aws.budget_store_location"}},
		{"a null KMS key", "storage:\n  kms_key_id: ~\naws:\n  kms_key_id: alias/k\n", []string{"aws.kms_key_id"}},
		{"an empty pricing", "cost_control:\n  pricing: {}\nupload:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n",
			[]string{"upload.pricing"}},
		{"security sets it, merged into aws", "security:\n  require_encryption: true\nd: &d\n  region: us-east-1\n" +
			"  require_encryption: true\naws:\n  <<: *d\n", []string{"aws.require_encryption"}},
		{"security sets it, written in aws", "security:\n  require_encryption: true\naws:\n  require_encryption: true\n",
			[]string{"aws.require_encryption"}},
		{"security shares aws's mapping", "aws: &a\n  region: us-east-1\n  require_encryption: true\nsecurity:\n  <<: *a\n",
			[]string{"aws.require_encryption", "security.region"}},
		{"an enabled merged into aws", "d: &d\n  enabled: true\naws:\n  <<: *d\n", []string{"aws.enabled"}},
		{"an enabled written in logging", "logging:\n  enabled: true\n", []string{"logging.enabled"}},
		{"a safeguard key outside the sections", "defaults:\n  require_encryption: true\n",
			[]string{"defaults.require_encryption"}},
		{"an old-docs enabled merged in beside metrics'", "d: &d\n  enabled: true\nmetrics:\n  <<: *d\ncost_control:\n  <<: *d\n",
			[]string{"cost_control.enabled", "metrics.enabled"}},
		{"an old-docs enabled aliased from metrics", "metrics: &m\n  enabled: true\ncost_control: *m\n",
			[]string{"cost_control.enabled"}},
		{"an old-docs enabled written in place", "cost_control:\n  enabled: true\n", []string{"cost_control.enabled"}},
		{"an old-docs enabled in a mapping metrics aliases", "cost_control: &c\n  enabled: true\nmetrics: *c\n",
			[]string{"cost_control.enabled", "metrics.enabled"}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.keys...) })
	}
}
