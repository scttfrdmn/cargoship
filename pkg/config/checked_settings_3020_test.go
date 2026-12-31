package config

import (
	"slices"
	"strings"
	"testing"
)

// uncheckedReadKeys are the read keys a skipped config file's warning
// doesn't name: they choose how Magika runs, not which program, account,
// region, encryption, storage class or budget the commands use; and the
// format floor (#3166), which only says the file is for this release.
var uncheckedReadKeys = []string{"magika.enabled", "magika.batch_size", "magika.timeout", "magika.enable_cache",
	"magika.use_mime_type", "magika.include_scores", "format_floor"}

// TestCheckedSettings_NameTheReadKeys_3020 pins #3020: the skip warning of
// a ./.cargoship.yaml that isn't the user's alone listed the settings to
// check before trusting it, and left out storage.default_storage_class and
// storage.sse_encryption, two keys such a file sets. Every key the commands
// read is named, by itself or by its section's ".*", but those
// uncheckedReadKeys says why it isn't.
func TestCheckedSettings_NameTheReadKeys_3020(t *testing.T) {
	for _, k := range ReadKeys() {
		if slices.Contains(uncheckedReadKeys, k) {
			continue
		}
		section, _, _ := strings.Cut(k, ".")
		named := strings.Contains(checkedSettings, k) || strings.Contains(checkedSettings, section+".*")
		if k == "aws.region" || k == "aws.profile" {
			named = strings.Contains(checkedSettings, "AWS profile and region")
		}
		if !named {
			t.Errorf("the skip warning's settings to check (%q) don't name %s", checkedSettings, k)
		}
	}
}
