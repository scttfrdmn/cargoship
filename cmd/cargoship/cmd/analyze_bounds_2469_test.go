package cmd

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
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

// TestAnalyzeTable_StorageIsTheSameOnlyWhenItIs pins #2469's review: the
// projected storage said "(same)" whatever it was, though the chunks escape
// the 128 KB minimum and the 40 KB overhead the bucket's objects pay. It
// says so only when the two are equal, and gives the projected figure.
func TestAnalyzeTable_StorageIsTheSameOnlyWhenItIs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		projected float64
		same      bool
	}{
		{"equal", 10, true},
		{"less", 7.5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := analysisAt(10)
			r.ProjectedCosts.StorageCost = 0.9 * tc.projected
			r.ProjectedCosts.StorageCostListNet = pricingpkg.NewAmount(tc.projected, 0.9*tc.projected)
			var buf bytes.Buffer
			require.NoError(t, outputAnalysisTable(&buf, r, true, false))
			_, line, ok := strings.Cut(buf.String(), "├─ Storage:")
			require.True(t, ok, buf.String())
			line, _, _ = strings.Cut(line, "\n")
			assert.True(t, strings.HasPrefix(strings.TrimSpace(line), fmt.Sprintf("$%.2f net", 0.9*tc.projected)), line)
			assert.Equal(t, tc.same, strings.HasSuffix(line, " (same)"), line)
		})
	}
}
