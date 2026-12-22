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
