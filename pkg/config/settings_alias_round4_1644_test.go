package config

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// discountListAliases is a file in which a list big holds items storage
// classes, and each of uses discounts names it as its storage_classes, or
// its components.
func discountListAliases(items, uses int, key string) string {
	var b strings.Builder
	b.WriteString("big: &big [")
	for i := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("GLACIER")
	}
	b.WriteString("]\ncost_control:\n  pricing:\n    discounts:\n")
	for i := range uses {
		fmt.Fprintf(&b, "      - {name: n%d, percent: 10, %s: *big}\n", i, key)
	}
	return b.String()
}

// TestReadFileSettings_DiscountListAliasesAreBounded pins review round 4 of
// #1644. The contract-pricing reader read each discount's storage_classes and
// components list item by item, and spent nothing from the file's budget for
// it: 2,500 discounts naming one 100,000-item list, a 1 MB file, read 250
// million items, took 11 s and 4.4 GiB, and were accepted. Each list read now
// counts against the budget, so the file is refused.
func TestReadFileSettings_DiscountListAliasesAreBounded(t *testing.T) {
	for _, key := range []string{"storage_classes", "components"} {
		t.Run(key, func(t *testing.T) {
			text := discountListAliases(100_000, 2500, key)
			if len(text) < 800_000 {
				t.Fatalf("the file is %d bytes, want some 1 MB", len(text))
			}
			// #1839: walkLimit, as the other alias tests use. The limit only
			// catches a walk that doesn't return (the bug took 11 s); the
			// allocation bound below is what tells bounded work from it. With
			// only 100 ms over twice one timed parse, a loaded macOS runner
			// ran past it with the right refusal.
			limit := walkLimit(t, text)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			start := time.Now()
			_, err := readSettingsWithin(t, text, limit)
			took := time.Since(start)
			runtime.ReadMemStats(&after)
			if err == nil || !strings.Contains(err.Error(), "expands to more than 10000 keys") || !strings.Contains(err.Error(), discountsKey) {
				t.Errorf("ReadFileSettings = %v, want the discounts refused as expanding too far", err)
			}
			alloc := after.TotalAlloc - before.TotalAlloc
			if alloc > 256<<20 {
				t.Errorf("reading the file allocated %d MiB, want under 256 MiB", alloc>>20)
			}
			t.Logf("%d bytes, refused in %s with %d MiB allocated", len(text), took, alloc>>20)
		})
	}
}

// TestReadFileSettings_ManyPlainKeysAreNotCalledAliasing pins review round 4
// of #1644: the budget counts every key read, written or reached through an
// alias, so a file of more than 10,000 plain keys is refused too. The refusal
// said "aliases and merge keys expand to … (excessive aliasing)" of a file
// with none.
func TestReadFileSettings_ManyPlainKeysAreNotCalledAliasing(t *testing.T) {
	var b strings.Builder
	for i := range maxExpandedKeys + 1 {
		fmt.Fprintf(&b, "k%d: 1\n", i)
	}
	_, err := readSettingsFromText(t, b.String())
	if err == nil || !strings.Contains(err.Error(), "the file expands to more than 10000 keys") || strings.Contains(err.Error(), "alias") {
		t.Errorf("ReadFileSettings = %v, want it to say the file expands to more than 10000 keys, and not name aliases", err)
	}
}
