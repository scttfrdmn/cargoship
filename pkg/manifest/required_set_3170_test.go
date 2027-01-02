package manifest

import (
	"testing"

	"github.com/scttfrdmn/cargoship/internal/jsonkeys/jsonkeystest"
)

// TestManifest_RequiredSetIsPinnedToItsFormatVersion pins #3170: the keys
// every manifest records change only with a step of ManifestVersion.
// FromJSON refuses a manifest without one of them as damaged or planted, so
// a field a later release adds without omitempty would refuse every manifest
// an earlier release wrote, each version of each dataset.
func TestManifest_RequiredSetIsPinnedToItsFormatVersion(t *testing.T) {
	jsonkeystest.RequiredSetPinned(t, &Manifest{}, "manifest.ManifestVersion", ManifestVersion,
		"testdata/required/manifest.golden")
}
