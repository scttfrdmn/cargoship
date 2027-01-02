package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// namedHeld2806 is why reconcile holds an upload whose root under the
// prefix cleaned holds key, which its manifest doesn't record, in root, an
// upload root other than the upload's own that holds an object named like a
// manifest, with more such objects (#2806).
func namedHeld2806(key, root string, more int) string {
	s := `the upload's root under the prefix cleaned holds "s3://b/` + key + `", which the manifest doesn't record, in the ` +
		`upload root "s3://b/` + root + `", which holds an object named like a manifest, which may be another upload's, and no ` +
		`name tells whether the objects there are this upload's files or that upload's`
	if more > 0 {
		s += fmt.Sprintf(", and %d more %s in such roots", more, plural(more, "object", "objects"))
	}
	return s
}

// TestSweptKept_WhyAndRemedyAgreeOnANamedObjectBesideFiles pins that the
// remedy reconcile gives follows the reason it gives (#2806). An object
// beside files/ in a root that holds an object named like a manifest is left
// to owed when the run lists the prefix cleaned too, so the reason it gives
// meanwhile is another's, a stray under files/ here, and so must the remedy
// be; owed's, with besideCounted unset, names the root.
func TestSweptKept_WhyAndRemedyAgreeOnANamedObjectBesideFiles(t *testing.T) {
	k := sweptKept{besideCounted: true, stray: "x/y/uploads/V/files/s.txt", strays: 1}
	k.addNamed("x/y/uploads/V/d/uploads/B/x.txt", "x/y/uploads/V/d/uploads/B/")
	why, err := k.why("b")
	require.NoError(t, err)
	assert.Contains(t, why, `holds "s3://b/x/y/uploads/V/files/s.txt", which is neither a file`, "the stray holds V")
	assert.NotContains(t, k.remedy(), "named like a manifest", "and the remedy is the stray's")

	k.besideCounted = false // as owed has it
	why, err = k.why("b")
	require.NoError(t, err)
	assert.Equal(t, namedHeld2806("x/y/uploads/V/d/uploads/B/x.txt", "x/y/uploads/V/d/uploads/B/", 0), why)
	assert.Contains(t, k.remedy(), "named like a manifest")
}
