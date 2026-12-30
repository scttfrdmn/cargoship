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

// TestReadFileSettings_AnAliasedTypoIsWarnedOf_3048: the same key under aws
// or magika, whose typos are warned of, not refused, is warned of too; it
// was dropped from the warning. (#3063: storage's typos are refused now.) An anchor outside the sections
// (common.enc), there only for a read key to alias, still isn't named.
func TestReadFileSettings_AnAliasedTypoIsWarnedOf_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		unread     []string
	}{
		{"magika", "magika:\n  enabeld: &t true\nsecurity:\n  require_encryption: *t\n", []string{"magika.enabeld"}},
		{"aws", "aws:\n  regoin: &r us-east-1\n  region: *r\n", []string{"aws.regoin"}},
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
			"security.kms_key_id (line 3, through the alias at line 4) is a key of storage, not security, and storage " +
				"doesn't set it, so it isn't in effect: set it under storage"},
		{"cost_control's key, merged into security alone", "common: &c\n  budget_store_location: /b.json\nsecurity:\n  <<: *c\n",
			"security.budget_store_location (line 2, through the alias at line 4) is a key of cost_control, not security, " +
				"and cost_control doesn't set it"},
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
		// Round 5: storage sets its own sse_encryption, so the one merged
		// into security from another anchor is warned of, not refused.
		{"storage's key, from another anchor", "storage:\n  sse_encryption: true\ncommon: &c\n  sse_encryption: true\n" +
			"security:\n  <<: *c\n", []string{"common.sse_encryption", "security.sse_encryption"}, nil},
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

// TestReadFileSettings_AKeyIsAnothersByTheMappingItSitsIn_3048 pins #3048's
// fourth review round. A key of cost_control or security the section doesn't
// know is another section's, and warned of as ignored here, when a mapping it
// sits in, the section's own or one it merges or aliases, is one another
// section has too and that section knows the key. Round 3 matched the key's
// value node, so a section that overrode the shared value (aws: {<<: *c,
// region: eu-west-1}), or took it from another merge item, or held the
// anchor itself while aws aliased it, made a file v0.56.0 took stop every
// command. A key no section that has its mapping knows is refused.
func TestReadFileSettings_AKeyIsAnothersByTheMappingItSitsIn_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text          string
		unread, costControl []string
		region, budgetStore string
	}{
		{"aws overrides the shared value", "common: &c\n  region: us-east-1\n  require_encryption: true\n" +
			"aws:\n  <<: *c\n  region: eu-west-1\nsecurity:\n  <<: *c\n",
			[]string{"aws.require_encryption", "common.region", "security.region"}, nil, "eu-west-1", ""},
		{"cost_control overrides the shared value", "common: &c\n  budget_store_location: /shared.json\n" +
			"  require_encryption: true\ncost_control:\n  <<: *c\n  budget_store_location: /real.json\nsecurity:\n  <<: *c\n",
			[]string{"common.budget_store_location", "security.budget_store_location"},
			[]string{"cost_control.require_encryption"}, "", "/real.json"},
		{"a merge list's other item", "a: &a\n  region: us-east-1\n  require_encryption: true\nb: &b\n  region: eu-west-1\n" +
			"aws:\n  <<: [*a]\nsecurity:\n  <<: [*b, *a]\n",
			[]string{"aws.require_encryption", "b.region", "security.region"}, nil, "us-east-1", ""},
		{"the anchor on security, aliased by aws", "security: &s\n  require_encryption: true\n  region: us-east-1\naws: *s\n",
			[]string{"aws.require_encryption", "security.region"}, nil, "us-east-1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want the shared mapping's keys warned of", err)
			}
			if !s.RequireEncryption || s.Region != tc.region || s.BudgetStore != tc.budgetStore {
				t.Errorf("RequireEncryption %v, Region %q, BudgetStore %q: want true, %q, %q",
					s.RequireEncryption, s.Region, s.BudgetStore, tc.region, tc.budgetStore)
			}
			if !slices.Equal(s.Unread, tc.unread) {
				t.Errorf("Unread = %v, want %v", s.Unread, tc.unread)
			}
			if !slices.Equal(s.CostControl, tc.costControl) {
				t.Errorf("CostControl = %v, want %v", s.CostControl, tc.costControl)
			}
		})
	}
	for _, tc := range []struct{ name, text, want string }{
		{"a misspelled key in a shared anchor", "common: &c\n  region: us-east-1\n  require_encrypton: true\n" +
			"aws:\n  <<: *c\n  region: eu-west-1\nsecurity:\n  <<: *c\n",
			"security.require_encrypton (line 3, through the alias at line 8) is not a key CargoShip reads"},
		{"a safeguard key no section sharing its anchor knows", "common: &c\n  region: us-east-1\n" +
			"  budget_store_location: /b.json\naws:\n  <<: *c\nsecurity:\n  <<: *c\n",
			"security.budget_store_location (line 3, through the alias at line 7) is a key of cost_control, not security, " +
				"and cost_control doesn't set it"},
		{"a shared key written over in security's own mapping", "common: &c\n  region: us-east-1\naws:\n  <<: *c\n" +
			"security:\n  <<: *c\n  region: eu-west-1\n",
			"security.region (line 7) is a key of aws and metrics, not security: move it under the section it is for, or remove it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err == nil {
				t.Fatalf("ReadFileSettings took a key no section sharing its mapping knows (Unread %v):\n%s", s.Unread, tc.text)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ReadFileSettings = %v, want it to say %q", err, tc.want)
			}
		})
	}
}

// TestReadFileSettings_AMergedInKeyIsDecidedByWhoKnowsIt_3048 pins #3048's
// fifth review round. A key a merge or an alias brings into cost_control or
// security that the section doesn't know is refused when no section knows it
// (a typo), or when it is the other safeguard section's and that section
// doesn't set it, so the safeguard isn't in effect where it seems to be;
// otherwise it is warned of as another section's. Round 4 refused it unless
// another section had its mapping, so a defaults block that also set region,
// merged into security, stopped every command, as v0.56.0 didn't.
func TestReadFileSettings_AMergedInKeyIsDecidedByWhoKnowsIt_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text          string
		unread              []string
		region, budgetStore string
	}{
		{"defaults' region, aws writing its own", "defaults: &d\n  region: us-east-1\n  require_encryption: true\n" +
			"security:\n  <<: *d\naws:\n  region: us-east-1\n", []string{"defaults.region", "security.region"}, "us-east-1", ""},
		{"defaults' region, with no aws section", "defaults: &d\n  region: us-east-1\n  require_encryption: true\n" +
			"security:\n  <<: *d\n", []string{"defaults.region", "security.region"}, "", ""},
		// #3077 review round 2: the same store; another is refused
		// (TestReadFileSettings_AStraySafeguardOfAnotherValueIsRefused_3077).
		{"a budget store cost_control sets itself", "defaults: &d\n  budget_store_location: /real.json\n" +
			"  require_encryption: true\nsecurity:\n  <<: *d\ncost_control:\n  budget_store_location: /real.json\n",
			[]string{"defaults.budget_store_location", "security.budget_store_location"}, "", "/real.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want the merged-in key warned of", err)
			}
			if !s.RequireEncryption || s.Region != tc.region || s.BudgetStore != tc.budgetStore {
				t.Errorf("RequireEncryption %v, Region %q, BudgetStore %q: want true, %q, %q",
					s.RequireEncryption, s.Region, s.BudgetStore, tc.region, tc.budgetStore)
			}
			if !slices.Equal(s.Unread, tc.unread) {
				t.Errorf("Unread = %v, want %v", s.Unread, tc.unread)
			}
		})
	}
	for _, tc := range []struct{ name, text, want string }{
		{"a budget store no cost_control sets", "defaults: &d\n  budget_store_location: /b.json\n  require_encryption: true\n" +
			"security:\n  <<: *d\n", "security.budget_store_location (line 2, through the alias at line 5) is a key of " +
			"cost_control, not security, and cost_control doesn't set it, so it isn't in effect: set it under cost_control"},
		{"require_encryption security doesn't set", "defaults: &d\n  budget_store_location: /b.json\n  require_encryption: true\n" +
			"cost_control:\n  <<: *d\n", "cost_control.require_encryption (line 3, through the alias at line 5) is a key of " +
			"security, not cost_control, and security doesn't set it, so it isn't in effect: set it under security"},
		{"a typo from a defaults block", "defaults: &d\n  require_encrypton: true\nsecurity:\n  <<: *d\n",
			"security.require_encrypton (line 2, through the alias at line 4) is not a key CargoShip reads"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err == nil {
				t.Fatalf("ReadFileSettings took it (Unread %v):\n%s", s.Unread, tc.text)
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

// TestReadFileSettings_AMisplacedSafeguardIsOneItsSectionReads_3048 pins
// #3048's sixth review round. A key brought into cost_control or security
// is refused as the other's only when the other reads it, or it is storage's
// KMS key or sse_encryption, and the section it is for doesn't set it to a
// value its reader takes. Round 5 refused a key the other section knows but
// never reads (a cargoship-cost budget, a security policy), with advice that
// moved it into a refusal, and took an empty value there for one set.
func TestReadFileSettings_AMisplacedSafeguardIsOneItsSectionReads_3048(t *testing.T) {
	for _, tc := range []struct {
		name, text          string
		unread, costControl []string
	}{
		{"a budget merged into security", "d: &d\n  max_budget: 100\n  require_encryption: true\nsecurity:\n  <<: *d\n",
			[]string{"d.max_budget", "security.max_budget"}, nil},
		{"a policy merged into cost_control", "d: &d\n  allowed_regions: [us-east-1]\n  budget_store_location: /b.json\n" +
			"cost_control:\n  <<: *d\n", []string{"d.allowed_regions"}, []string{"cost_control.allowed_regions"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(path)
			if err != nil {
				t.Fatalf("ReadFileSettings = %v, want a key the other section doesn't read warned of", err)
			}
			if err := CheckConfigFile(path); err != nil {
				t.Fatalf("CheckConfigFile = %v, want every command to run", err)
			}
			if !slices.Equal(s.Unread, tc.unread) {
				t.Errorf("Unread = %v, want %v", s.Unread, tc.unread)
			}
			if !slices.Equal(s.CostControl, tc.costControl) {
				t.Errorf("CostControl = %v, want %v", s.CostControl, tc.costControl)
			}
		})
	}
	for _, tc := range []struct{ name, text, want string }{
		{"a null budget store", "cost_control:\n  budget_store_location: ~\nd: &d\n  budget_store_location: /b.json\n" +
			"  require_encryption: true\nsecurity:\n  <<: *d\n",
			"security.budget_store_location (line 4, through the alias at line 7) is a key of cost_control, not security, " +
				"and cost_control doesn't set it"},
		{"an empty KMS key", "storage:\n  kms_key_id: ''\nd: &d\n  kms_key_id: alias/x\n  require_encryption: true\n" +
			"security:\n  <<: *d\n",
			"security.kms_key_id (line 4, through the alias at line 7) is a key of storage, not security, and storage doesn't set it"},
		{"an empty pricing", "cost_control:\n  pricing: {}\nd: &d\n  pricing:\n    discounts:\n      - {name: EDP, percent: 5}\n" +
			"  require_encryption: true\nsecurity:\n  <<: *d\n",
			"security.pricing (line 4, through the alias at line 9) is a key of cost_control, not security, " +
				"and cost_control doesn't set it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			if err == nil {
				t.Fatalf("ReadFileSettings took a safeguard whose section sets it to nothing (Unread %v):\n%s", s.Unread, tc.text)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ReadFileSettings = %v, want it to say %q", err, tc.want)
			}
		})
	}
}
