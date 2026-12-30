package cost

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// #3067: DeleteWaysText against #3013's advice rules: a dry run first, and
// no step that can't work. Its shared form recorded a completed upload with
// `budget reconcile --adopt`, "a dry run, and then with --apply", without
// what to check in the dry run (AdoptText). Its run's own form, of a run
// whose warning names the resume that finishes it, deleted what the dry run
// listed without telling first, as the shared one does, a completed upload
// by `Will delete upload:`: once that resume completes it, and its record
// counts it, the delete removed counted data. And a reservation that
// records no location gave its commands with s3://BUCKET/PREFIX before it
// said where to find what to put there, as a failed cycle's did.

func TestDeleteWaysText_ACompletedOnesRecordGivesItsCheck(t *testing.T) {
	text := DeleteWaysText(adviceBase(), true)
	assertInOrder(t, text, "`cargoship delete s3://b/p/uploads/up-1 --dry-run`",
		"If it says `Will delete upload: up-1`, it read the upload's final manifest, so the upload completed",
		"don't delete it", AdoptText("p", "s3://b/p", "up-1", "cargoship budget release up-1"),
		"`cargoship delete s3://b/p/uploads/up-1`)") // the delete, after the dry run and its check
	assert.NotContains(t, text, "a dry run, and then with --apply", "the dry run's check is AdoptText's")
}

func TestDeleteWaysText_ARunsOwnResumableOneToldCompletedFirst(t *testing.T) {
	text := DeleteWaysText(adviceBase(), false)
	assertInOrder(t, text, "To delete what it stored: `cargoship delete s3://b/p/uploads/up-1 --dry-run` lists what S3 "+
		"holds of it, and deletes nothing. If it says `Will delete upload: up-1`, it read the upload's final manifest, so a "+
		"resume completed it: don't delete it, as that resume's record counts it, or its own warning says how to record it. "+
		"A dry run that fails can't tell: find out why first. Otherwise delete what it lists ",
		"(`cargoship delete s3://b/p/uploads/up-1`)")
	assert.NotContains(t, text, "budget reconcile", "a resume's record, or its warning, records it")
	for name, mod := range map[string]func(*GateReservation){
		"refused":       func(r *GateReservation) { r.Refused, r.NoResume = true, true },
		"state removed": func(r *GateReservation) { r.StateRemoved, r.NoResume = true, true },
		"no resume":     func(r *GateReservation) { r.NoResume = true },
	} {
		t.Run(name, func(t *testing.T) { // no resume completes it, so it needs no such check
			r := adviceBase()
			mod(&r)
			assert.Equal(t, "To delete what it stored: "+deleteSteps(r), DeleteWaysText(r, false))
		})
	}
}

func TestDeleteWaysText_NoLocationSaysWhereToFindItFirst(t *testing.T) {
	r := adviceBase()
	r.Location = ""
	series := r // a failed cycle's, which its writer may still resume (CycleWaysText's own delete)
	series.Series = true
	// A resumable run's reservation records none, so its own warning, which
	// these were, names none either: a reader other than the run finds it in
	// the run's command or its log, and the run's own warning says it is the
	// destination it was given.
	shared := "eservation records no location, so first find where the upload is stored: the destination its run was " +
		"given, as that run's command or its log names it. Give its bucket and prefix in place of BUCKET and PREFIX in " +
		"each command here. "
	own := "his run's reservation records no location, so give the bucket and prefix of the destination this run was " +
		"given in place of BUCKET and PREFIX in each command here. "
	for name, tc := range map[string]struct{ text, lead string }{
		"its run's own":                 {DeleteWaysText(r, false), own},
		"a shared store's":              {DeleteWaysText(r, true), shared},
		"a cycle's, resumable":          {CycleWaysText(series, true), shared},
		"a cycle's, its writer's own":   {CycleWaysText(series, false), own},
		"a cycle's, no resume finishes": {CycleWaysText(GateReservation{UploadID: "up-1", Series: true, NoResume: true}, true), shared},
	} {
		t.Run(name, func(t *testing.T) {
			lead := strings.Index(tc.text, tc.lead)
			first := strings.Index(tc.text, "s3://BUCKET/PREFIX")
			assert.GreaterOrEqual(t, lead, 0, tc.text)
			assert.GreaterOrEqual(t, first, 0, tc.text)
			assert.Less(t, lead, first, "where to find them, before a command to put them in")
		})
	}
	series.Location = "s3://b/p"
	for _, text := range []string{DeleteWaysText(adviceBase(), true), DeleteWaysText(adviceBase(), false), CycleWaysText(series, true)} {
		assert.NotContains(t, text, "records no location", "one that records it gives it")
	}
}
