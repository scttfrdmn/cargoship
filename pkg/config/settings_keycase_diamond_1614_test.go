package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestReadFileSettings_DiamondMergesAreLinear pins the #1769 review's
// bound on the key-case fold: 40 levels of l(i): {<<: [*l(i-1), *l(i-1)]}
// merge 2^40 copies of l0's keys into aws. foldKeyCase records each
// spelling once however many merges bring it, and stops at 10,000 merged
// spellings, so the read is quick. Without both it ran for more than 20 s.
func TestReadFileSettings_DiamondMergesAreLinear(t *testing.T) {
	var b strings.Builder
	b.WriteString("x-l0: &l0\n  Region: us-west-2\n")
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&b, "x-l%d: &l%d\n  <<: [*l%d, *l%d]\n", i, i, i-1, i-1)
	}
	b.WriteString("aws:\n  <<: *l40\n")
	p := writeSettingsFile(t, b.String())

	const bound = time.Second
	type result struct {
		s   *FileSettings
		err error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		s, err := ReadFileSettings(p)
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		if took := time.Since(start); took >= bound {
			t.Fatalf("ReadFileSettings took %v, want under %v (err %v)", took, bound, r.err)
		}
		if r.err != nil {
			t.Fatalf("ReadFileSettings: %v", r.err)
		}
		if r.s.Region != "us-west-2" {
			t.Errorf("Region = %q, want us-west-2, merged in from l0 and folded", r.s.Region)
		}
	case <-time.After(10 * bound):
		t.Fatalf("ReadFileSettings is still running after %v, want under %v", 10*bound, bound)
	}
}
