package cmd

import (
	"strings"
	"testing"
)

// TestDeleteGuardReport_NamesTheWritersThatDontSeeIt pins #2016's review
// (#2012 issuecomment-7508452904). A ghostship writer that can't read its
// manifests checks the chain its manifest cache entry records, and an entry
// written before v0.52.0 records none, so until it expires the writer
// doesn't see the delete of a version its dataset reads no file from. A
// delete that --allow-dependents lets strand versions says so, where the
// risky action happens, and names the way to the full version that fixes
// it: removing the entry, which starts a new dataset. Round 3: it named a
// `cargoship sync --force`, which such a writer's cycles don't build on. A
// delete that strands nothing says nothing of it.
func TestDeleteGuardReport_NamesTheWritersThatDontSeeIt(t *testing.T) {
	deps := &deleteGuard{deps: []string{"u2"}}
	tests := []struct {
		name string
		g    *deleteGuard
		o    guardOverrides
		want bool
	}{
		{"dependents allowed", deps, guardOverrides{dependents: true}, true},
		{"refused", deps, guardOverrides{}, false},
		{"no dependents", &deleteGuard{}, guardOverrides{dependents: true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := captureStdout(t, func() { tt.g.report("u1", tt.o) })
			for _, s := range []string{"before v0.52.0", "remove that entry", "as a new dataset", "until its entry expires"} {
				if got := strings.Contains(out, s); got != tt.want {
					t.Errorf("report contains %q = %v, want %v:\n%s", s, got, tt.want, out)
				}
			}
			if strings.Contains(out, "sync --force") {
				t.Errorf("the report names a `sync --force`, which such a writer's cycles don't build on:\n%s", out)
			}
		})
	}
}
