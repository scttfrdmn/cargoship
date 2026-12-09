package cmd

import (
	"strings"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// #2036: `budget reconcile --attribute UPLOAD:CLASS=TIME --note TEXT`.

// TestParseAttribute: --attribute is read from the right, the last '='
// splitting off TIME and the last ':' before it CLASS, so an upload ID
// holding either is read as given; TIME is RFC 3339 or a date, in UTC. A
// malformed one is a usage error.
func TestParseAttribute(t *testing.T) {
	day := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	for arg, want := range map[string]cost.ReconcileAttribute{
		"up-a:GLACIER_IR=2027-01-31":             {UploadID: "up-a", Class: "GLACIER_IR", At: day},
		"a:b:GLACIER=2027-01-31T12:00:00Z":       {UploadID: "a:b", Class: "GLACIER", At: day.Add(12 * time.Hour)},
		"u=v:STANDARD=2027-01-31T13:00:00+01:00": {UploadID: "u=v", Class: "STANDARD", At: day.Add(12 * time.Hour)},
	} {
		got, err := parseAttribute([]string{arg})
		require.NoError(t, err, arg)
		assert.Equal(t, []cost.ReconcileAttribute{want}, got, arg)
	}
	for _, arg := range []string{"up-a=2027-01-31", "up-a:GLACIER", ":GLACIER=2027-01-31", "up-a:=2027-01-31", "up-a:GLACIER=", "up-a:GLACIER=31 Jan"} {
		_, err := parseAttribute([]string{arg})
		assert.ErrorIs(t, err, ErrUsage, arg)
	}
	none, err := parseAttribute(nil)
	require.NoError(t, err)
	assert.Empty(t, none)
}

// TestBudgetReconcile_AttributeUsage: --attribute without --adopt or
// --note, or --note without --attribute, is refused before anything is
// listed; one the run can't use (no data of it counted by no project's
// budget) exits 2 too, having written nothing.
func TestBudgetReconcile_AttributeUsage(t *testing.T) {
	sibling := reconcileStore(t)
	const arg = "up-z:GLACIER=2027-01-31"
	for name, tc := range map[string]struct {
		o   reconcileOptions
		why string
	}{
		"without --adopt": {reconcileOptions{project: "p", attribute: []string{arg}, note: "why"}, "give --adopt"},
		"without a note":  {reconcileOptions{project: "p", adopt: true, attribute: []string{arg}}, "--attribute needs --note"},
		"a note alone":    {reconcileOptions{project: "p", note: "why"}, "--note says why --attribute is given"},
		"a malformed one": {reconcileOptions{project: "p", adopt: true, attribute: []string{"up-z"}, note: "why"}, `--attribute "up-z" isn't UPLOAD:CLASS=TIME`},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeBuckets{}
			_, err := reconcileRun(t, f, tc.o)
			require.ErrorIs(t, err, ErrUsage)
			assert.Contains(t, err.Error(), tc.why)
			assert.Empty(t, f.listed, "refused before anything is listed")
		})
	}

	recordUpload(t, "p", "up-a", cargoconfig.StorageClassStandard, 1<<20, 2)
	f := &fakeBuckets{}
	storeUpload(f, "up-a", 1<<20, s3types.ObjectStorageClassStandard)
	_, err := reconcileRun(t, f, reconcileOptions{locations: []string{"s3://b/p"}, apply: true})
	require.NoError(t, err)
	before := fileBytes(t, sibling)
	_, err = reconcileRun(t, f, reconcileOptions{project: "p", adopt: true, apply: true, attribute: []string{arg}, note: "why"})
	require.ErrorIs(t, err, ErrUsage, "exit 2")
	assert.Contains(t, err.Error(), `this run finds no data of upload "up-z" in "GLACIER" counted by no project's budget`)
	assert.True(t, strings.HasSuffix(err.Error(), "; nothing was changed"), err.Error())
	assert.Equal(t, before, fileBytes(t, sibling))
}

// TestReconcileReport_AttributedAndFirstSightings: an attribution is an
// entry opened, dated from TIME; data no project's budget counts names when
// it was first listed so; and a run whose only change is a first sighting
// says it writes, or wrote, it.
func TestReconcileReport_AttributedAndFirstSightings(t *testing.T) {
	from := time.Date(2027, 2, 20, 0, 0, 0, 0, time.UTC)
	rep := cost.ReconcileReport{At: time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC), Changes: []cost.ReconcileChange{{
		Code: cost.ReconcileAttributed, Project: "p", UploadID: "up-a", Location: "s3://m/x", Class: cargoconfig.StorageClassGlacierIR,
		EntryID: "0123456789abcdef", ToBytes: 2 << 30, ToObjects: 2, At: from, Detail: "attributed by hand",
	}}, SightingsRemoved: 1}
	var out strings.Builder
	printReconcile(&out, rep, false)
	s := out.String()
	assert.Contains(t, s, ", and an attribution's, dated when --attribute says the copy was made")
	assert.Contains(t, s, `  attributed    "up-a" (project "p", "GLACIER_IR", entry 0123456789ab): `+formatBytes(2<<30)+` in 2 objects opened from 2027-02-20T00:00:00Z (attributed by hand)`)
	assert.Contains(t, s, "--apply writes closes 0, corrections 0, entries opened 1, locations given 0, re-pricings 0, "+
		"first sightings of data no project's budget counts recorded 0, removed 1.")

	u := uncountedReport()
	u.Untracked[0].FirstListed = u.At
	u.SightingsRecorded, u.Apply, u.Written = 1, true, true
	out.Reset()
	printReconcile(&out, u, false)
	s = out.String()
	assert.Contains(t, s, "about $0.01 a month, first listed so at 2027-03-01T12:00:00Z: whose it is can't be told")
	assert.NotContains(t, s, "Nothing to change")
	assert.Contains(t, s, "Written to the accrual ledger: closes 0, corrections 0, entries opened 0, locations given 0, re-pricings 0, "+
		"first sightings of data no project's budget counts recorded 1, removed 0.")
}
