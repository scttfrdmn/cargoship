package launch

import (
	"strings"
	"testing"
)

// TestValidateConfig_DeleteAfterArchiveSaysNothingActsOnIt pins #2630 area
// E. The warning for delete_after_archive on a broad rule said "this
// deletes source files after upload", but no agent reads the key:
// ghostship run ignores archival_rules, and the legacy daemon never reads
// delete_after_archive. It is still a warning, which --strict counts, and
// says the key does nothing.
func TestValidateConfig_DeleteAfterArchiveSaysNothingActsOnIt(t *testing.T) {
	c := validConfig()
	c.ArchivalRules[0].FilePattern = "*"
	c.ArchivalRules[0].PathPattern = ""
	c.ArchivalRules[0].DeleteAfterArchive = true
	var msg string
	for _, is := range ValidateConfig(c) {
		if strings.HasSuffix(is.Field, ".delete_after_archive") {
			if is.Severity != SeverityWarn {
				t.Errorf("severity %q, want %q", is.Severity, SeverityWarn)
			}
			msg = is.Message
		}
	}
	if msg == "" {
		t.Fatal("no delete_after_archive warning")
	}
	if strings.Contains(msg, "deletes source files") {
		t.Errorf("the warning says the rule deletes source files, which nothing does: %s", msg)
	}
	for _, want := range []string{"nothing acts on it", "ghostship run ignores archival_rules", "no cargoship agent deletes"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the warning doesn't say %q: %s", want, msg)
		}
	}
}

// TestWatchScopeWidenings_DeleteAfterArchiveIsNoWidening pins #2699's
// review: a config that turns on delete_after_archive, on a rule it had or
// one it adds, widens nothing, since nothing reads the key. It was reported
// as a widening, so a pushed config that set it was refused without
// allow_scope_expansion.
func TestWatchScopeWidenings_DeleteAfterArchiveIsNoWidening(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(c *GhostShipConfig)
	}{
		{name: "on a rule it had", edit: func(c *GhostShipConfig) { c.ArchivalRules[0].DeleteAfterArchive = true }},
		{name: "on a rule it adds", edit: func(c *GhostShipConfig) {
			r := c.ArchivalRules[0]
			r.Name, r.DeleteAfterArchive = r.Name+"-2", true
			c.ArchivalRules = append(c.ArchivalRules, r)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev, next := validConfig(), validConfig()
			prev.ArchivalRules[0].DeleteAfterArchive = false
			next.ArchivalRules[0].DeleteAfterArchive = false
			tc.edit(next)
			if w := WatchScopeWidenings(prev, next); len(w) != 0 {
				t.Errorf("turning on delete_after_archive, which nothing reads, widens scope: %v", w)
			}
		})
	}
}
