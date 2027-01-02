package config

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseFileSettings_RefusesEveryKeyItDoesntRead_3171 pins #3171: a key
// CargoShip doesn't read is refused, in every section and outside them,
// naming the key, its line and the file. Before, most were only named on
// stderr, in tiers: a key nothing reads, a budget, a policy, an old-docs
// key, the six-class list an older setup wrote, an inert policy, the old
// discount keys, and a key a merge brought into a section it isn't for.
func TestParseFileSettings_RefusesEveryKeyItDoesntRead_3171(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		key  string
		line string
	}{
		{"a misspelled aws key", "aws:\n  regoin: us-east-1\n", "aws.regoin", "line 2"},
		{"a key of aws nothing reads", "aws:\n  region: us-east-1\n  max_retries: 5\n", "aws.max_retries", "line 3"},
		{"a section nothing reads", "logging:\n  level: info\n", "logging.level", "line 2"},
		{"a top-level key", "verbose: true\n", "verbose", "line 1"},
		{"a misspelled magika key", "magika:\n  enabeld: true\n", "magika.enabeld", "line 2"},
		{"a storage key nothing reads", "storage:\n  default_bucket: lab\n", "storage.default_bucket", "line 2"},
		{"the old docs' storage_class, naming the writers' class", "storage:\n  storage_class: standard\n",
			"storage.storage_class", "line 2"},
		{"a budget cargoship-cost reads", "cost_control:\n  max_monthly_budget: 100\n",
			"cost_control.max_monthly_budget", "line 2"},
		{"the old docs' budget", "cost_control:\n  enabled: true\n  max_budget: 100\n", "cost_control.enabled", "line 2"},
		{"the old discount keys", "cost_control:\n  pricing:\n    global_discount: 5\n",
			"cost_control.pricing.global_discount", "line 3"},
		{"a pricing key cargoship-cost reads", "cost_control:\n  pricing:\n    currency: USD\n",
			"cost_control.pricing.currency", "line 3"},
		{"a security policy", "security:\n  allowed_regions: [us-east-1]\n", "security.allowed_regions", "line 2"},
		{"the six-class list an older setup wrote", "security:\n  allowed_storage_classes: [STANDARD, STANDARD_IA, " +
			"ONEZONE_IA, INTELLIGENT_TIERING, GLACIER, DEEP_ARCHIVE]\n", "security.allowed_storage_classes", "line 2"},
		{"an inert policy", "security:\n  max_file_size: 0\n", "security.max_file_size", "line 2"},
		{"a key a merge brings into a section it isn't for",
			"base: &b\n  region: us-east-1\naws:\n  <<: *b\nsecurity:\n  <<: *b\n  require_encryption: true\n",
			"security.region", "line 2, through the alias at line 6"},
		{"a key a shared mapping writes for another section",
			"security: &s\n  require_encryption: true\n  region: us-east-1\naws: *s\n", "security.region", "line 3"},
		// #3171 review: every key, at every position, must be one CargoShip
		// reads, whatever anchor it carries or alias reaches it. An anchor
		// under a name nothing reads is refused there, whoever uses it; the
		// template rule let it through when a read key aliased it, so a
		// misspelled section's require_encryption set sse_encryption and
		// nothing else.
		{"a template only a key nothing reads uses", "upload: &u\n  max_concurrency: 4\nfoo: *u\n",
			"upload.max_concurrency", "line 2"},
		{"a templated value only a key nothing reads uses", "upload:\n  max_concurrency: &u 4\nfoo: *u\n",
			"upload.max_concurrency", "line 2"},
		{"a misspelled section a safeguard aliases", "securty:\n  require_encryption: &t true\nstorage:\n  sse_encryption: *t\n",
			"securty.require_encryption", "line 2"},
		{"an old section magika aliases", "cargohold:\n  enable: &on true\nmagika:\n  enabled: *on\n",
			"cargohold.enable", "line 2"},
		{"a template a read section merges", "defaults: &d\n  region: us-east-1\naws:\n  <<: *d\n",
			"defaults.region", "line 2"},
		// A key is matched segment by segment: a name that holds a dot is
		// one key, which nothing reads, however it joins.
		{"a key whose name holds a dot", "security:\n  \"require_encryption.enabled\": true\n",
			`security."require_encryption.enabled"`, "line 2"},
		{"a top-level key that spells a read key's path", "\"security.require_encryption\": true\n",
			`"security.require_encryption"`, "line 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSettingsFile(t, tc.text)
			s, err := ReadFileSettings(p)
			require.Error(t, err, "%+v", s)
			assert.Contains(t, err.Error(), p, "the refusal names the file")
			assert.Contains(t, err.Error(), tc.key+" ("+tc.line, "the refusal names the key and its line")
			assert.Regexp(t, `remove (it|each)`, err.Error(), "the refusal says the way on")
		})
	}
}

// TestParseFileSettings_ReadsTheExampleAndEveryReadKey_3171: the keys
// CargoShip reads are still read, the example config's included.
func TestParseFileSettings_ReadsTheExampleAndEveryReadKey_3171(t *testing.T) {
	_, err := ReadFileSettings(writeSettingsFile(t, GenerateExampleConfig()))
	require.NoError(t, err)

	s, err := ReadFileSettings(writeSettingsFile(t, `aws:
  region: eu-north-1
  profile: research
storage:
  default_storage_class: glacier
  kms_key_id: alias/lab
  sse_encryption: true
security:
  require_encryption: true
magika:
  enabled: true
  binary_path: /usr/local/bin/magika
  batch_size: 50
  timeout: 10s
  enable_cache: true
  use_mime_type: false
  include_scores: false
cost_control:
  budget_store_location: /var/lib/cargoship/budgets.json
  require_live_pricing: true
  upload_history_location: true
  pricing:
    discounts:
      - name: EDP
        percent: 8
    price_overrides:
      DEEP_ARCHIVE:
        storage_per_gb_month: 0.0008
    egress_waiver:
      program: gdew
      percent: 100
`))
	require.NoError(t, err, "every key CargoShip reads")
	assert.Equal(t, "eu-north-1", s.Region)
	assert.True(t, s.RequireEncryption)
	assert.Equal(t, "alias/lab", s.KMSKeyID)
	assert.Len(t, s.Pricing.Discounts, 1)

	_, err = ReadFileSettings(writeSettingsFile(t, "common:\n  t: &t true\n"))
	require.Error(t, err, "common.t is an anchor no read key aliases")
	assert.Contains(t, err.Error(), "common.t (line 2")

	_, err = ReadFileSettings(writeSettingsFile(t, "common:\n  t: &t true\nsecurity:\n  require_encryption: *t\n"))
	require.Error(t, err, "common.t is refused, though a read key aliases it (#3171 review)")
	assert.Contains(t, err.Error(), "common.t (line 2")

	// An anchor on a read key, aliased by another read key: both are read.
	s, err = ReadFileSettings(writeSettingsFile(t, "security:\n  require_encryption: &t true\nstorage:\n  sse_encryption: *t\n"))
	require.NoError(t, err)
	assert.True(t, s.RequireEncryption)
	assert.False(t, s.SSEDisabled)
}

// TestUnreadKeyError_StatesEachWayOnOnce_3171: the refusal says how to set
// a budget only when it names a cost_control key outside pricing, and how to
// share a block only when it names a key an alias or merge brought.
func TestUnreadKeyError_StatesEachWayOnOnce_3171(t *testing.T) {
	const budget, share = "'cargoship budget set'", "share into each section only the keys it reads"
	for _, tc := range []struct {
		name, text    string
		budget, share bool
	}{
		{"a key nothing reads", "aws:\n  max_retries: 5\n", false, false},
		{"a budget", "cost_control:\n  max_budget: 5\n  alert_threshold: 0.8\n", true, false},
		{"a pricing key", "cost_control:\n  pricing:\n    currency: USD\n", false, false},
		{"a merged key", "b: &b\n  region: us-east-1\naws:\n  <<: *b\nsecurity:\n  <<: *b\n", false, true},
		{"an aliased mapping", "security: &s\n  require_encryption: true\naws: *s\n", false, true},
		{"a merged budget and a key nothing reads", "b: &b\n  max_budget: 5\ncost_control:\n  <<: *b\n" +
			"aws:\n  max_retries: 5\n", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadFileSettings(writeSettingsFile(t, tc.text))
			require.ErrorIs(t, err, ErrUnreadKeys)
			assert.Len(t, regexp.MustCompile(`remove (it|each)\b`).FindAllString(err.Error(), -1), 1,
				"one way on: %v", err)
			for _, c := range []struct {
				want string
				on   bool
			}{{budget, tc.budget}, {share, tc.share}} {
				n := 0
				if c.on {
					n = 1
				}
				assert.Equal(t, n, strings.Count(err.Error(), c.want), "%q in %v", c.want, err)
			}
		})
	}
}

// TestUnreadKeyError_BudgetNoteRemovesFirst_3171: budget set refuses to
// run while the file sets a budget, as every command does, so the refusal's
// budget note says to take the keys out of the file before it, not after
// (#3171 review).
func TestUnreadKeyError_BudgetNoteRemovesFirst_3171(t *testing.T) {
	_, err := ReadFileSettings(writeSettingsFile(t, "cost_control:\n  max_budget: 5\n"))
	require.ErrorIs(t, err, ErrUnreadKeys)
	_, note, ok := strings.Cut(err.Error(), "A budget is set")
	require.True(t, ok, "the budget note: %v", err)
	remove, set := strings.Index(note, "remove"), strings.Index(note, "'cargoship budget set'")
	require.GreaterOrEqual(t, set, 0, "the note names budget set: %q", note)
	assert.True(t, remove >= 0 && remove < set, "the note removes the keys before budget set: %q", note)
}

// assertRefusedKeys checks err is the refusal of a key CargoShip doesn't
// read, naming each of keys, or, for a mapping, a key under it.
func assertRefusedKeys(t *testing.T, err error, keys ...string) {
	t.Helper()
	require.Error(t, err)
	for _, k := range keys {
		if !strings.Contains(err.Error(), k+" (line") && !strings.Contains(err.Error(), k+".") {
			t.Errorf("the refusal doesn't name %s: %v", k, err)
		}
	}
	// The refusal here, or #3022's of a key under cost_control.pricing,
	// which names the first and what the section takes.
	assert.Regexp(t, `not (a key|keys) CargoShip reads`, err.Error())
}

// assertFileRefusesKeys writes text, floored, and checks that both readers
// refuse it, ReadFileSettings naming each of keys, and CheckConfigFile as a
// file the commands can't read (exit 2).
func assertFileRefusesKeys(t *testing.T, text string, keys ...string) {
	t.Helper()
	path := writeSettingsFile(t, text)
	_, err := ReadFileSettings(path)
	assertRefusedKeys(t, err, keys...)
	if err := CheckConfigFile(path); !errors.Is(err, ErrUnreadableConfig) {
		t.Errorf("CheckConfigFile = %v, want ErrUnreadableConfig (exit 2)", err)
	}
}
