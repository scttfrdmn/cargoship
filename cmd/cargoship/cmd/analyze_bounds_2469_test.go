package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAnalyzeTable_SaysWhichSideIsABound pins #2469 in analyze's text: a
// side billed at a bound says so, and the savings are then the least they
// can be.
func TestAnalyzeTable_SaysWhichSideIsABound(t *testing.T) {
	const atMost = "At most: the chunks' sizes are modelled, so each is billed the most S3 can bill it"
	const atLeast = "At least: the objects' sizes weren't counted, so each is billed the least S3 can bill it"
	for _, tc := range []struct {
		name        string
		least, most bool
	}{
		{"exact", false, false},
		{"the chunks at their most", false, true},
		{"the bucket at its least", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := analysisAt(10)
			r.CurrentCosts.PerObjectAtLeast, r.ProjectedCosts.PerObjectAtMost = tc.least, tc.most
			var buf bytes.Buffer
			require.NoError(t, outputAnalysisTable(&buf, r, true, false))
			out := buf.String()
			check := func(want bool, s string) {
				t.Helper()
				if want {
					assert.Contains(t, out, s)
				} else {
					assert.NotContains(t, out, s)
				}
			}
			check(tc.most, atMost)
			check(tc.least, atLeast)
			check(tc.least || tc.most, "Monthly Savings:  at least $")
			check(tc.least || tc.most, "Annual Savings:   at least $")
		})
	}
}
