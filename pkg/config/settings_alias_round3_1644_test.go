package config

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// checkConfigWithin runs CheckConfigFile on text, as every command but config
// does before it runs, and fails the test when it runs past limit.
func checkConfigWithin(t *testing.T, text string, limit time.Duration) error {
	t.Helper()
	p := writeSettingsFile(t, text)
	done := make(chan error, 1)
	go func() { done <- CheckConfigFile(p) }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		t.Fatalf("CheckConfigFile still running after %s", limit)
		return nil
	}
}

// walkLimit is the time ReadFileSettings may take on text: a second more than
// twice the time parsing text takes, which is nearly all of it, and under the
// race detector some 400 ms for 600 KB.
func walkLimit(t *testing.T, text string) time.Duration {
	t.Helper()
	start := time.Now()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	return time.Second + 2*time.Since(start)
}

// mergeChain is levels mappings with no cycle, each merging the next one
// twice: m1 merges m2 twice, m2 merges m3 twice, down to m<levels>, which has
// the one key z. A search that reads a merged mapping each time it's named
// reads m<levels> 2^(levels-1) times.
func mergeChain(levels int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "m%d: &m%d {z: 1}\n", levels, levels)
	for l := levels - 1; l >= 1; l-- {
		fmt.Fprintf(&b, "m%d: &m%d {<<: [*m%d, *m%d]}\n", l, l, l+1, l+1)
	}
	return b.String()
}

// mergeFanIn is a file in which x merges n one-key mappings, all with the key
// k, defined in a list, and k keys are each an alias of x: so x has one key,
// and reading it means reading n mappings.
func mergeFanIn(n, k int) string {
	var b strings.Builder
	b.WriteString("defs:\n")
	for i := range n {
		fmt.Fprintf(&b, "  - &a%d {k: 1}\n", i)
	}
	b.WriteString("x: &x {<<: [")
	for i := range n {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "*a%d", i)
	}
	b.WriteString("]}\n")
	for i := range k {
		fmt.Fprintf(&b, "y%d: *x\n", i)
	}
	return b.String()
}

// TestCheckConfigFile_MergeChainDoesNotHang pins review round 3 of #1644. The
// contract-pricing reader found cost_control, pricing and its keys with
// yamlkeys.Lookup, which searched a merged mapping each time a merge named
// it. So 30 mappings, each merging the next twice, with no cycle, were 2^29
// searches: every command but config reads the file first, and hung on it.
// The file is refused, exit 2, in bounded time.
//
// #1945: the limit only catches a check that doesn't return, so it is 5 s,
// as the other does-not-hang checks allow. The check takes about 1 ms, but
// it took 138 ms at a load average of 182, and the 100 ms it allowed failed in
// the short suite at 154. The search the bug made doubles with each level: 24
// levels of it took 0.33 s at that load, so 30 take some 20 s.
func TestCheckConfigFile_MergeChainDoesNotHang(t *testing.T) {
	// #3171: the settings refuse a key CargoShip doesn't read before viper's
	// read of the file refuses the aliasing, so each chain's one key is one
	// read where the chain is merged. #3171 review: the chain's mappings are
	// under names nothing reads (m1 to m30), so it is refused for them, once
	// the pricing reader has read cost_control through the merges.
	chain := strings.Replace(mergeChain(30), "{z: 1}", "{aws: {region: us-east-1}}", 1)
	pricingChain := strings.Replace(chain, "{aws: {region: us-east-1}}", "{discounts: []}", 1)
	costChain := strings.Replace(chain, "{aws: {region: us-east-1}}", "{budget_store_location: /b.json}", 1)
	for _, tc := range []struct{ name, chain, use string }{
		{"merged at the top level", chain, "<<: *m1\n"},
		{"merged into cost_control", costChain, "cost_control:\n  <<: *m1\n"},
		{"merged into cost_control.pricing", pricingChain, "cost_control:\n  pricing:\n    <<: *m1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			err := checkConfigWithin(t, tc.chain+tc.use, 5*time.Second)
			t.Logf("refused in %s", time.Since(start))
			if !errors.Is(err, ErrUnreadableConfig) || !errors.Is(err, ErrUnreadKeys) || !strings.Contains(err.Error(), "m30.") {
				t.Errorf("CheckConfigFile = %v, want ErrUnreadableConfig (exit 2) for the chain's keys", err)
			}
		})
	}
}

// TestReadFileSettings_MergeFanInIsBounded pins review round 3 of #1644. The
// walk's cap counted keys, not the work of reading them: a mapping that
// merges n mappings with the same key has one key, so each of k aliases of it
// added one key to the count and read all n mappings, twice: 600 KB of it,
// 20,000 mappings and 4,000 aliases, read 160 million. A mapping is now read
// once per walk, and the merges read count against the cap too, so the file
// is refused, as yaml.v3 refuses it as excessive aliasing.
func TestReadFileSettings_MergeFanInIsBounded(t *testing.T) {
	text := mergeFanIn(20000, 4000)
	if len(text) < 500_000 {
		t.Fatalf("the file is %d bytes, want some 600 KB", len(text))
	}
	start := time.Now()
	_, err := readSettingsWithin(t, text, walkLimit(t, text))
	if err == nil || !strings.Contains(err.Error(), "expands to more than 10000 keys") {
		t.Errorf("ReadFileSettings = %v, want it refused as expanding to more than 10000 keys", err)
	}
	t.Logf("%d bytes, refused in %s", len(text), time.Since(start))
}

// TestReadFileSettings_DiscountAliasesAreBounded pins review round 3 of
// #1644 for the contract-pricing reader, which reads discounts, a list the
// settings walk doesn't enter. Each alias of one discount read it afresh and
// listed each of its unknown keys as unread again: 1,000 aliases of a
// discount that merges 4,000 keys were four million keys. They count against
// the same cap now.
func TestReadFileSettings_DiscountAliasesAreBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString("defs:\n")
	for i := range 4000 {
		fmt.Fprintf(&b, "  - &a%d {k%d: 1}\n", i, i)
	}
	b.WriteString("d: &d\n  percent: 5\n  <<: [")
	for i := range 4000 {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "*a%d", i)
	}
	b.WriteString("]\ncost_control:\n  pricing:\n    discounts: [")
	for i := range 1000 {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("*d")
	}
	b.WriteString("]\n")
	_, err := readSettingsWithin(t, b.String(), walkLimit(t, b.String()))
	if err == nil || !strings.Contains(err.Error(), "expands to more than 10000 keys") || !strings.Contains(err.Error(), discountsKey) {
		t.Errorf("ReadFileSettings = %v, want the discounts refused as expanding too far", err)
	}
}

// TestReadFileSettings_MappingRefusalNamesTheLine pins review round 3 of
// #1644: a read key that takes one value, or true or false, set to a mapping
// was refused without the line, unlike every other value it refuses.
func TestReadFileSettings_MappingRefusalNamesTheLine(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"a value key", "storage:\n  kms_key_id:\n    arn: x\n", "storage.kms_key_id takes one value, not a mapping (line 3)"},
		{"a value key, through an alias", "k: &k {arn: x}\nstorage:\n  kms_key_id: *k\n", "storage.kms_key_id takes one value, not a mapping (line 1, through the alias at line 3)"},
		{"a boolean key", "security:\n  require_encryption: {enabled: true}\n", "security.require_encryption must be true or false, not a mapping (line 2)"},
		{"a boolean key, through a merge", "e: &e {enabled: true}\nsecurity:\n  require_encryption:\n    <<: *e\n", "security.require_encryption must be true or false, not a mapping (line 4)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readSettingsFromText(t, tc.text)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want it to say %q", err, tc.want)
			}
		})
	}
}
