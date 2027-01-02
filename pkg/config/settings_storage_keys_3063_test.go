package config

import "testing"

// TestReadFileSettings_AnUnknownStorageKeyIsRefused_3063 pins #3063's second
// item: a key under storage that no section knows was only warned of. A
// misspelled kms_key_id, with security.require_encryption off, left new
// objects on S3's default encryption rather than the KMS key, and a
// misspelled default_storage_class stored in STANDARD. #3063 refused such a
// key, and warned of the keys StorageConfig knows and doesn't read, and of
// another section's key a shared block brings in. Since #3171 each is
// refused as a key CargoShip doesn't read.
func TestReadFileSettings_AnUnknownStorageKeyIsRefused_3063(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		keys       []string
	}{
		{"a misspelled KMS key", "storage:\n  kms_key: alias/lab\n", []string{"storage.kms_key"}},
		{"a misspelled storage class", "storage:\n  default_storage_clas: GLACIER\n", []string{"storage.default_storage_clas"}},
		{"the plan's lifecycle_enabled", "storage:\n  default_bucket: research-archives\n  lifecycle_enabled: true\n",
			[]string{"storage.lifecycle_enabled", "storage.default_bucket"}},
		{"the plan's replication", "storage:\n  replication:\n    enabled: true\n    destination_bucket: backup\n",
			[]string{"storage.replication"}},
		{"a typo from a defaults block", "defaults: &d\n  kms_key: alias/lab\nstorage:\n  <<: *d\n", []string{"storage.kms_key"}},
		{"a typo a read key aliases", "storage:\n  kms_key: &k alias/x\n  kms_key_id: *k\n", []string{"storage.kms_key"}},
		{"aws's region written in storage", "storage:\n  region: us-east-1\n", []string{"storage.region"}},
		{"require_encryption written in storage", "storage:\n  require_encryption: true\n", []string{"storage.require_encryption"}},
		{"an enabled written in storage", "storage:\n  enabled: true\n", []string{"storage.enabled"}},
		{"the struct's unread keys", "storage:\n  default_bucket: b\n  object_tagging: {team: lab}\n  metadata_directive: COPY\n",
			[]string{"storage.default_bucket", "storage.metadata_directive", "storage.object_tagging.team"}},
		{"a region from a block aws shares", "common: &c\n  region: us-east-1\n  kms_key_id: alias/k\naws:\n  <<: *c\n" +
			"storage:\n  <<: *c\n", []string{"aws.kms_key_id", "storage.region"}},
		{"a region in a mapping aws aliases", "storage: &s\n  kms_key_id: alias/k\n  region: us-east-1\naws: *s\n",
			[]string{"aws.kms_key_id", "storage.region"}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertFileRefusesKeys(t, tc.text, tc.keys...) })
	}
}
