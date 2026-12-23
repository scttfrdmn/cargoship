package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestPrunedLeft_PrintNamedElsewhere pins the #2854 review's round 2 line:
// what a pruned version's root under the prefix cleaned holds that another
// manifest names, counted with its size, by at most three upload IDs, then
// how many more, each written as terminalSafe writes it, and none of what
// another line names.
func TestPrunedLeft_PrintNamedElsewhere(t *testing.T) {
	const root = "x/y/uploads/V/"
	objects := map[string]listedObject{root + "files/a": {size: 10}, root + "files/b": {size: 20}, root + "c": {size: 5}}
	for _, tc := range []struct {
		name  string
		named map[string][]string
		said  map[string]bool
		want  string
	}{
		{name: "none"},
		{name: "one upload", named: map[string][]string{root + "files/a": {"K"}},
			want: "   Still named:      1 object(s) (10 B) in s3://b/x/y/uploads/V/ stay, named by upload K; with a budget " +
				"store, they count on upload V's entry while they stay\n"},
		{name: "uploads, each once", named: map[string][]string{root + "files/a": {"K", "P"}, root + "files/b": {"P"}},
			want: "   Still named:      2 object(s) (30 B) in s3://b/x/y/uploads/V/ stay, named by uploads K, P; with a " +
				"budget store, they count on upload V's entry while they stay\n"},
		{name: "more than three", named: map[string][]string{root + "files/a": {"E", "D", "C"}, root + "c": {"B", "A"}},
			want: "   Still named:      2 object(s) (15 B) in s3://b/x/y/uploads/V/ stay, named by uploads A, B, C, +2 more; " +
				"with a budget store, they count on upload V's entry while they stay\n"},
		{name: "an ID as written", named: map[string][]string{root + "files/a": {"K\x1b[2J"}},
			want: "   Still named:      1 object(s) (10 B) in s3://b/x/y/uploads/V/ stay, named by upload K\\x1b[2J; with a " +
				"budget store, they count on upload V's entry while they stay\n"},
		{name: "what another line names", named: map[string][]string{root + "files/a": {"K"}, root + "files/b": {"P"}},
			said: map[string]bool{root + "files/b": true},
			want: "   Still named:      1 object(s) (10 B) in s3://b/x/y/uploads/V/ stay, named by upload K; with a budget " +
				"store, they count on upload V's entry while they stay\n"},
		{name: "all of it named by another line", named: map[string][]string{root + "files/a": {"K"}},
			said: map[string]bool{root + "files/a": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := prunedLeft{cleanedLeft: cleanedLeft{root: root, at: uploadAt{prefix: "x/y", id: "V"}, objects: objects},
				named: tc.named}
			var w bytes.Buffer
			l.printNamedElsewhere(&w, "b", tc.said)
			assert.Equal(t, tc.want, w.String())
		})
	}
}
