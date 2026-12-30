package manifest

import (
	"strings"
	"testing"
)

// TestNothingToUpload_NamesTheProbeForms_3019 pins #3019: a source holding
// only a restore's probe files (#2888) was refused with a message that named
// only the temporary file's form (.cargoship-restore-<24 hex digits>.tmp)
// and #2660, so it didn't say why a .cargoship-case-probe-…-Aa file wasn't
// backed up. It names every form IsRestoreTempName leaves out, and #2888.
func TestNothingToUpload_NamesTheProbeForms_3019(t *testing.T) {
	for _, e := range []*NothingToUploadError{
		{Root: "/p", RestoreTemps: 1},
		{Root: "/p", RestoreTemps: 2, Symlinks: 1},
	} {
		msg := e.Error()
		for _, want := range []string{
			restoreTempPrefix + "<24 hex digits>.tmp",
			shortNameProbePrefix + "<24 hex digits>.tmp",
			caseProbePrefix + "<12 hex digits>" + caseProbeSuffix,
			normProbePrefix + "<12 hex digits>" + normProbeNFC,
			"#2660", "#2888",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("%+v: the message doesn't name %q:\n%s", e, want, msg)
			}
		}
	}

	// Each form the message names is one IsRestoreTempName takes, its
	// placeholder filled in.
	for _, name := range []string{
		restoreTempPrefix + strings.Repeat("a", restoreTempHexDigits) + ".tmp",
		shortNameProbePrefix + strings.Repeat("a", restoreTempHexDigits) + ".tmp",
		caseProbePrefix + strings.Repeat("a", probeHexDigits) + caseProbeSuffix,
		normProbePrefix + strings.Repeat("a", probeHexDigits) + normProbeNFC,
	} {
		if !IsRestoreTempName(name) {
			t.Errorf("IsRestoreTempName(%q) = false, but the message names its form", name)
		}
	}
}
