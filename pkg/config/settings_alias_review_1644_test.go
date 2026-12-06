package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// readSettingsWithin runs ReadFileSettings on text and fails the test when it
// runs past limit: a walk that follows aliases without bound doesn't return.
func readSettingsWithin(t *testing.T, text string, limit time.Duration) (*FileSettings, error) {
	t.Helper()
	p := writeSettingsFile(t, text)
	type result struct {
		s   *FileSettings
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := ReadFileSettings(p)
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		return r.s, r.err
	case <-time.After(limit):
		t.Fatalf("ReadFileSettings still running after %s", limit)
		return nil, nil
	}
}

// fanOut is a file whose aliases expand, without a cycle, to width^levels
// leaves: each level is a mapping of width keys, every one an alias of the
// level below.
func fanOut(width, levels int) string {
	var b strings.Builder
	b.WriteString("l0: &l0 {v: 1}\n")
	for l := 1; l <= levels; l++ {
		fmt.Fprintf(&b, "l%d: &l%d {", l, l)
		for k := 0; k < width; k++ {
			if k > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "k%d: *l%d", k, l-1)
		}
		b.WriteString("}\n")
	}
	return b.String()
}

// mergeFanOut is fanOut through "<<" merge keys: each level merges width
// copies of the level below, so every mapping has the one key v.
func mergeFanOut(width, levels int) string {
	var b strings.Builder
	b.WriteString("m0: &m0 {v: 1}\n")
	for l := 1; l <= levels; l++ {
		fmt.Fprintf(&b, "m%d: &m%d {<<: [", l, l)
		for k := 0; k < width; k++ {
			if k > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "*m%d", l-1)
		}
		b.WriteString("]}\n")
	}
	return b.String()
}

// TestReadFileSettings_RecursiveAndExcessiveAliases pins review round 2 of
// #1644. flatten followed every alias up to depth 64 with no record of the
// mappings it was inside. So `a: &a {b: *a, c: *a}` walked 2^64 paths, and
// since every command reads the file first, every command hung, where the
// file used to exit 2. A self-alias recorded a 64-segment key. Alias fan-out
// with no cycle listed a key per path: 10^6 of them. A recursive alias is now
// refused, as yaml.v3 refuses one, and so is a file whose aliases expand to
// more than maxExpandedKeys keys.
func TestReadFileSettings_RecursiveAndExcessiveAliases(t *testing.T) {
	tests := []struct {
		name, text, want string
	}{
		{"an alias of the mapping it's in, twice", "a: &a {b: *a, c: *a}\n", "recursive"},
		{"an alias of the mapping it's in", "a: &a {b: *a}\n", "recursive"},
		{"an alias of a mapping above it", "a: &a\n  x:\n    y: *a\n", "recursive"},
		{"a merge of the mapping it's in", "a: &a {<<: *a, x: 1}\n", "recursive"},
		{"aliases that expand to a million keys", fanOut(10, 6), "expands to more than 10000 keys"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, err := readSettingsWithin(t, tc.text, 5*time.Second)
			if err == nil {
				t.Fatalf("accepted, with %d unread keys (first %q)", len(s.Unread), firstOf(s.Unread))
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q doesn't say %q", err, tc.want)
			}
			p := writeSettingsFile(t, tc.text)
			if err := CheckConfigFile(p); !errors.Is(err, ErrUnreadableConfig) {
				t.Errorf("CheckConfigFile = %v, want ErrUnreadableConfig (exit 2)", err)
			}
		})
	}

	// Merges that fan out add no keys: each copy merges the same one. They're
	// read once, not width^levels times.
	s, err := readSettingsWithin(t, mergeFanOut(10, 7)+"aws:\n  <<: *m7\n  region: eu-north-1\n", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if s.Region != "eu-north-1" || !slices.Contains(s.Unread, "aws.v") {
		t.Errorf("Region %q, Unread %v", s.Region, s.Unread)
	}
}

func firstOf(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

// TestReadFileSettings_AnchorUsedByAReadKeyIsNotUnread pins review round 2 of
// #1644: with the issue's own repro, `security: *sec` read
// require_encryption: true and enforced it, while the run warned that the
// anchor's own copy, x-common.require_encryption, "has no effect". An anchor's
// key that a read key uses through an alias isn't reported; one nothing reads
// still is.
func TestReadFileSettings_AnchorUsedByAReadKeyIsNotUnread(t *testing.T) {
	s, err := readSettingsFromText(t, "x-common: &sec\n  require_encryption: true\n  allowed_regions: [eu-north-1]\nsecurity: *sec\n")
	if err != nil {
		t.Fatal(err)
	}
	if !s.RequireEncryption {
		t.Fatal("require_encryption wasn't read through the alias")
	}
	if slices.Contains(s.Unread, "x-common.require_encryption") {
		t.Errorf("Unread = %v: the anchor's require_encryption is the one security reads", s.Unread)
	}
	for _, want := range []string{"security.allowed_regions", "x-common.allowed_regions"} {
		if !slices.Contains(s.Unread, want) {
			t.Errorf("Unread = %v, want it to name %s", s.Unread, want)
		}
	}
}

// TestReadFileSettings_RefusalNamesTheUse pins review round 2 of #1644: a read
// section set, through an alias, to something that isn't a mapping was
// refused at the anchor's line, not the line that sets the section.
func TestReadFileSettings_RefusalNamesTheUse(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"a section", "s: &s alias/lab\n\n\nstorage: *s\n", "line 1, through the alias at line 4"},
		{"a read key", "r: &r [eu-north-1]\naws:\n  region: *r\n", "line 1, through the alias at line 3"},
		{"no alias", "aws:\n  region: [eu-north-1]\n", "(line 2)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readSettingsFromText(t, tc.text)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want it to name %q", err, tc.want)
			}
		})
	}
}
