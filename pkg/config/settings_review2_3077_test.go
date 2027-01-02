package config

import "testing"

// TestReadFileSettings_KeysOfAnotherSectionAreRefused_3077 pinned #3077's
// second review: an enabled that cost_control got through a merge was
// exempt when a section that knows enabled shared its block; the user
// guide's storage.storage_class was refused with its own advice; a
// safeguard key written in another section was refused when it differed
// from the value read, and warned of when the same. Since #3171 each is a
// key CargoShip doesn't read, and is refused, whatever it shares or holds.
func TestReadFileSettings_KeysOfAnotherSectionAreRefused_3077(t *testing.T) {
	for _, tc := range []struct{ name, text, key string }{
		{"a budget block cost_control alone merges", "budget: &b\n  enabled: false\ncost_control:\n  <<: *b\n",
			"cost_control.enabled"},
		{"a block metrics doesn't take, beside metrics' own", "b: &b\n  enabled: true\nmetrics:\n  enabled: true\n" +
			"cost_control:\n  <<: *b\n", "cost_control.enabled"},
		{"a block only magika shares", "d: &d\n  enabled: true\nmagika:\n  <<: *d\ncost_control:\n  <<: *d\n",
			"cost_control.enabled"},
		{"the user guide's storage_class", "storage:\n  storage_class: deep-archive\n", "storage.storage_class"},
		{"storage_class merged in", "d: &d\n  storage_class: GLACIER_IR\nstorage:\n  <<: *d\n", "storage.storage_class"},
		{"storage_class beside default_storage_class", "storage:\n  storage_class: deep-archive\n  default_storage_class: GLACIER\n",
			"storage.storage_class"},
		{"require_encryption written in aws", "security:\n  require_encryption: false\naws:\n  require_encryption: true\n",
			"aws.require_encryption"},
		{"require_encryption merged into aws", "security:\n  require_encryption: false\nd: &d\n  region: us-east-1\n" +
			"  require_encryption: true\naws:\n  <<: *d\n", "aws.require_encryption"},
		{"the budget store merged into security", "cost_control:\n  budget_store_location: ~/real.json\nd: &d\n" +
			"  budget_store_location: ~/shared.json\n  require_encryption: true\nsecurity:\n  <<: *d\n",
			"security.budget_store_location"},
		{"a KMS key in aws", "storage:\n  kms_key_id: alias/a\naws:\n  kms_key_id: alias/b\n", "aws.kms_key_id"},
		{"another pricing", "cost_control:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\nupload:\n" +
			"  pricing:\n    discounts:\n      - {name: EDP, percent: 10}\n", "upload.pricing"},
		{"the same require_encryption, spelled otherwise", "security:\n  require_encryption: yes\naws:\n  require_encryption: true\n",
			"aws.require_encryption"},
		{"the same KMS key, with spaces", "storage:\n  kms_key_id: alias/a\naws:\n  kms_key_id: ' alias/a '\n", "aws.kms_key_id"},
		{"the same pricing", "cost_control:\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\nupload:\n" +
			"  pricing:\n    discounts:\n      - name: EDP\n        percent: 5\n", "upload.pricing"},
		{"the same history, as a boolean", "cost_control:\n  upload_history_location: on\nlogging:\n  upload_history_location: true\n",
			"logging.upload_history_location"},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.key) })
	}
}
