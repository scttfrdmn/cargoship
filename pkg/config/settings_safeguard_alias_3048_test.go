package config

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// TestReadFileSettings_AnAliasedTypoIsRefused_3048 pins #3048's review: a
// misspelled key of cost_control or security whose value a read key aliases
// (require_encrypton: &t true, then sse_encryption: *t) was taken for an
// anchor the read key uses (#1644), so it was neither refused nor warned of,
// and the writers ran without a KMS key. A key a section doesn't take is
// refused wherever its value is used.
func TestReadFileSettings_AnAliasedTypoIsRefused_3048(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"aliased by storage", "security:\n  require_encrypton: &t true\nstorage:\n  sse_encryption: *t\n",
			"security.require_encrypton (line 2) is not a key CargoShip reads"},
		{"aliased by magika", "security:\n  require_encrypton: &t true\nmagika:\n  enabled: *t\n",
			"security.require_encrypton (line 2) is not a key CargoShip reads"},
		{"aliased by security", "cost_control:\n  require_live_prices: &t true\nsecurity:\n  require_encryption: *t\n",
			"cost_control.require_live_prices (line 2) is not a key CargoShip reads"},
		{"aliased beside it", "security:\n  enc: &e true\n  require_encryption: *e\n",
			"security.enc (line 2) is not a key CargoShip reads"},
		{"written in place, aliasing", "common:\n  t: &t true\nsecurity:\n  require_encrypton: *t\n",
			"security.require_encrypton (line 4) is not a key CargoShip reads"},
		{"a typo in a shared anchor", "common: &c\n  region: us-east-1\n  require_encrypton: true\n" +
			"aws:\n  <<: *c\nsecurity:\n  <<: *c\n",
			"security.require_encrypton (line 3, through the alias at line 7) is not a key CargoShip reads"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err == nil {
				t.Fatalf("ReadFileSettings took an aliased key nothing reads (Unread %v, RequireEncryption %v):\n%s",
					s.Unread, s.RequireEncryption, tc.text)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ReadFileSettings = %v, want it to say %q", err, tc.want)
			}
			if err := CheckConfigFile(writeSettingsFile(t, tc.text)); !errors.Is(err, ErrUnreadableConfig) {
				t.Fatalf("CheckConfigFile = %v, want ErrUnreadableConfig", err)
			}
		})
	}
}

// TestReadFileSettings_AnAliasedTypoIsWarnedOf_3048: the same key under aws,
// storage or magika, whose typos are warned of, not refused, is warned of
// too; it was dropped from the warning. An anchor outside the sections
// (common.enc), there only for a read key to alias, still isn't named.
func TestReadFileSettings_AnAliasedTypoIsWarnedOf_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		unread     []string
	}{
		{"magika", "magika:\n  enabeld: &t true\nsecurity:\n  require_encryption: *t\n", []string{"magika.enabeld"}},
		{"aws", "aws:\n  regoin: &r us-east-1\n  region: *r\n", []string{"aws.regoin"}},
		{"storage", "storage:\n  kms_key: &k alias/x\n  kms_key_id: *k\n", []string{"storage.kms_key"}},
		{"an anchor outside the sections", "common:\n  enc: &e true\nsecurity:\n  require_encryption: *e\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want a warning", err)
			}
			if !slices.Equal(s.Unread, tc.unread) {
				t.Errorf("Unread = %v, want %v", s.Unread, tc.unread)
			}
		})
	}
}

// TestReadFileSettings_ASharedAnchorIsNotRefused_3048 pins #3048's review: a
// mapping merged, or aliased, into more than one section brings each of them
// the other's keys (region into security). Such a key, read in another
// section, is warned of as ignored there, not refused: #3048 as first
// written stopped every command on a file with no typo. The documented
// security: *common form reads as before.
func TestReadFileSettings_ASharedAnchorIsNotRefused_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text          string
		unread, costControl []string
		budgetStore         string
	}{
		{"merged", "common: &c\n  region: us-east-1\n  require_encryption: true\naws:\n  <<: *c\nsecurity:\n  <<: *c\n",
			[]string{"aws.require_encryption", "security.region"}, nil, ""},
		{"aliased", "common: &c\n  region: us-east-1\n  require_encryption: true\naws: *c\nsecurity: *c\n",
			[]string{"aws.require_encryption", "security.region"}, nil, ""},
		{"into cost_control", "common: &c\n  region: us-east-1\n  budget_store_location: /b.json\n  require_encryption: true\n" +
			"aws:\n  <<: *c\ncost_control:\n  <<: *c\nsecurity:\n  <<: *c\n",
			[]string{"aws.budget_store_location", "aws.require_encryption", "security.budget_store_location",
				"security.region"}, []string{"cost_control.region", "cost_control.require_encryption"}, "/b.json"},
		{"security: *common", "aws:\n  region: us-east-1\ncommon: &common\n  require_encryption: true\nsecurity: *common\n",
			nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want the shared anchor read", err)
			}
			if !s.RequireEncryption || s.Region != "us-east-1" || s.BudgetStore != tc.budgetStore {
				t.Errorf("RequireEncryption %v, Region %q, BudgetStore %q: want the keys read where they belong",
					s.RequireEncryption, s.Region, s.BudgetStore)
			}
			if !slices.Equal(s.Unread, tc.unread) {
				t.Errorf("Unread = %v, want %v", s.Unread, tc.unread)
			}
			if !slices.Equal(s.CostControl, tc.costControl) {
				t.Errorf("CostControl = %v, want %v", s.CostControl, tc.costControl)
			}
		})
	}
}

// TestReadFileSettings_AMergedInKeyIsAnothersOnlyThroughTheSameAnchor_3048
// pins #3048's third review round. A key a merge or an alias brings into
// security or cost_control is another section's, and warned of as ignored
// there, only when that section has the same key through the same anchor and
// knows it, read or documented. Round 2 went by the key's name, so a
// security: *sec holding storage's keys, which no storage section has, was
// only warned of, while the same keys written in place are refused; and an
// aws key the CLI doesn't read (max_retries), shared by aws and security, was
// refused.
func TestReadFileSettings_AMergedInKeyIsAnothersOnlyThroughTheSameAnchor_3048(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"storage's keys, aliased into security alone", "sec: &sec\n  sse_encryption: true\n  kms_key_id: alias/x\nsecurity: *sec\n",
			"security.kms_key_id (line 3, through the alias at line 4) is not a key CargoShip reads"},
		{"cost_control's key, merged into security alone", "common: &c\n  budget_store_location: /b.json\nsecurity:\n  <<: *c\n",
			"security.budget_store_location (line 2, through the alias at line 4) is not a key CargoShip reads"},
		{"storage's key, from another anchor", "storage:\n  sse_encryption: true\ncommon: &c\n  sse_encryption: true\n" +
			"security:\n  <<: *c\n", "security.sse_encryption (line 4, through the alias at line 6) is not a key CargoShip reads"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err == nil {
				t.Fatalf("ReadFileSettings took a key no section shares (Unread %v):\n%s", s.Unread, tc.text)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ReadFileSettings = %v, want it to say %q", err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name, text          string
		unread, costControl []string
	}{
		{"an aws key the CLI doesn't read", "common: &c\n  region: us-east-1\n  max_retries: 3\n  require_encryption: true\n" +
			"aws:\n  <<: *c\nsecurity:\n  <<: *c\n",
			[]string{"aws.max_retries", "aws.require_encryption", "common.max_retries", "security.max_retries",
				"security.region"}, nil},
		{"a policy key, into cost_control", "common: &c\n  allowed_regions: [us-east-1]\n  require_encryption: true\n" +
			"security:\n  <<: *c\ncost_control:\n  <<: *c\n",
			[]string{"common.allowed_regions", "security.allowed_regions"},
			[]string{"cost_control.allowed_regions", "cost_control.require_encryption"}},
		{"storage's own mapping, aliased", "storage: &s\n  sse_encryption: true\nsecurity: *s\n",
			[]string{"security.sse_encryption"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want the shared keys warned of", err)
			}
			if !slices.Equal(s.Unread, tc.unread) {
				t.Errorf("Unread = %v, want %v", s.Unread, tc.unread)
			}
			if !slices.Equal(s.CostControl, tc.costControl) {
				t.Errorf("CostControl = %v, want %v", s.CostControl, tc.costControl)
			}
		})
	}
}
