package manifest

import (
	"testing"

	"github.com/scttfrdmn/cargoship/internal/jsonkeys/jsonkeystest"
)

// completeManifest is doc, a manifest a test writes by hand, with each key it
// lacks that every manifest records added, at its zero value, as a writer
// writes a Manifest that leaves the field zero (#3170).
func completeManifest(t *testing.T, doc string) []byte {
	t.Helper()
	return jsonkeystest.Complete(t, []byte(doc), &Manifest{})
}
