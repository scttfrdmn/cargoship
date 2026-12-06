package yamlkeys

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func root(t *testing.T, text string) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Content[0]
}

// TestEntries: a mapping's keys as yaml.v3 decodes it, which is what the
// config readers must see (#1644).
func TestEntries(t *testing.T) {
	tests := []struct {
		name, text, at string
		want           string // key=value, in order
	}{
		{"plain", "m:\n  a: 1\n  b: 2\n", "m", "a=1 b=2"},
		{"through an alias", "x: &x\n  a: 1\nm: *x\n", "m", "a=1"},
		{"a merge", "x: &x\n  a: 1\nm:\n  <<: *x\n  b: 2\n", "m", "b=2 a=1"},
		{"a key beside a merge wins", "x: &x\n  a: 1\nm:\n  <<: *x\n  a: 2\n", "m", "a=2"},
		{"an earlier merge wins", "x: &x\n  a: 1\ny: &y\n  a: 2\n  b: 3\nm:\n  <<: [*x, *y]\n", "m", "a=1 b=3"},
		{"a merge inside a merged mapping", "x: &x\n  a: 1\ny: &y\n  <<: *x\n  b: 2\nm:\n  <<: *y\n", "m", "b=2 a=1"},
		{"not a mapping", "m: [1, 2]\n", "m", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, m := Lookup(root(t, tc.text), tc.at)
			es, err := Entries(m)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range es {
				got = append(got, e.Key.Value+"="+Deref(e.Value).Value)
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("Entries = %v, want %s", got, tc.want)
			}
			// Lookup agrees with Entries on every key.
			for _, e := range es {
				if _, v := Lookup(m, e.Key.Value); v != e.Value {
					t.Errorf("Lookup(%s) = %v, want the entry's value", e.Key.Value, v)
				}
			}
		})
	}
}

// TestEntries_BadMerge: a merge key whose value isn't a mapping or a list of
// them is an error, as yaml.v3 decoding refuses it.
func TestEntries_BadMerge(t *testing.T) {
	for _, text := range []string{"m:\n  <<: 5\n", "m:\n  <<: [5]\n", "x: &x [1]\nm:\n  <<: *x\n"} {
		_, m := Lookup(root(t, text), "m")
		if _, err := Entries(m); err == nil || !strings.Contains(err.Error(), "merge key") {
			t.Errorf("%q: Entries error = %v, want a merge-key error", text, err)
		}
	}
}

// TestEntries_RecursiveMerge: a mapping that merges a mapping it's inside is
// refused, as yaml.v3 refuses it, rather than walked to MaxDepth (#1644,
// review round 2).
func TestEntries_RecursiveMerge(t *testing.T) {
	for _, text := range []string{"m: &m {<<: *m, x: 1}\n", "m: &m {<<: {<<: *m}}\n"} {
		_, m := Lookup(root(t, text), "m")
		if _, err := Entries(m); err == nil || !strings.Contains(err.Error(), "recursive") {
			t.Errorf("%q: Entries error = %v, want a recursive-alias error", text, err)
		}
	}
}

// TestEntries_Merge: a merged key names the "<<" value, written in the
// mapping, that brought it in; a key written there names none.
func TestEntries_Merge(t *testing.T) {
	_, m := Lookup(root(t, "b: &b {x: 1}\nm:\n  y: 2\n  <<: *b\n"), "m")
	es, err := Entries(m)
	if err != nil || len(es) != 2 {
		t.Fatalf("Entries = %v, %v", es, err)
	}
	if es[0].Merge != nil || es[1].Merge == nil || es[1].Merge.Line != 4 {
		t.Errorf("Merge = %v, %v; want nil, then the alias at line 4", es[0].Merge, es[1].Merge)
	}
}

// TestDeref: an alias is followed to the node it names.
func TestDeref(t *testing.T) {
	r := root(t, "a: &a 1\nb: *a\n")
	_, b := Lookup(r, "b")
	if n := Deref(b); n == nil || n.Value != "1" {
		t.Errorf("Deref = %v, want the scalar 1", n)
	}
	if Deref(nil) != nil {
		t.Error("Deref(nil) != nil")
	}
}
