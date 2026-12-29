package cost

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// #2988 review, round 3: the advice released a reservation once a dry run,
// run again, said nothing of its upload is stored. Delete says that, word
// for word, of a wrong bucket or prefix too, and the URL is built from the
// bucket and prefix the user gives when the reservation records no
// location: a mistyped prefix said "nothing else is stored" on the first
// dry run, and the release left the upload's data stored and uncounted. A
// warning in the dry run, such as one that it couldn't look at all of the
// upload, wasn't said to mean stop either.

// releasedAfterADelete is the tail of the advice on adviceBase's
// reservation: a warning stops it, and the release takes a first dry run
// of the URL that listed objects of the upload, and a second of that same
// URL that says nothing else is stored.
const releasedAfterADelete = "If it prints any line marked ⚠️ but its `Will delete` line, such as `⚠️ Not " +
	"looked at:`, `⚠️ Not listed:` or `⚠️ Kept:`, stop, and don't delete: something of the upload may be where it didn't " +
	"look, or stay stored or open after the delete, or there is something to check first, and the line says what. A " +
	"`Kept:` line it doesn't mark keeps what other uploads name, which their records count. " +
	"Release the reservation only once a dry run of that URL listed objects of the upload, and then, after the delete, a " +
	"second dry run of that same URL says `nothing else is stored under its uploads/up-1/; check the upload ID and the " +
	"prefix`: then `cargoship budget release up-1` removes the reservation. "

// releasedAfterAListingDryRun is releasedAfterADelete, for a reservation
// that records no location: a first dry run that already says nothing is
// stored was of a wrong URL.
const releasedAfterAListingDryRun = releasedAfterADelete + "If the first dry run already says nothing is " +
	"stored, that URL is wrong, or the upload is stored elsewhere: don't release; find where it is stored (`cargoship budget status` " +
	"shows its location when the reservation records one; otherwise the run's own warning or its log names it), and run " +
	"the dry run there"

// releasedAtTheRecordedLocation is releasedAfterADelete, for adviceBase's
// reservation, which records its location (#3018): a first dry run there
// that already says nothing is stored is the run's own, and a second, 15
// minutes after its run stopped, releases it.
const releasedAtTheRecordedLocation = releasedAfterADelete + "If the first dry run already says that, its URL is the " +
	"run's own, from the location the reservation records, so the run left nothing stored there, unless a write it sent " +
	"whose answer was lost is still to land: run the dry run again 15 minutes after its run stopped, and if it says that " +
	"again, `cargoship budget release up-1` removes the reservation"

// TestDeleteWaysText_ReleasesOnlyAfterADryRunThatListedObjects: every way
// to delete what a reservation's upload stored, its run's own, a shared
// store's, and a ghostship cycle's, with a location and without, releases
// it only after a first dry run of the URL listed objects of the upload,
// and says a warning in the dry run means stop.
func TestDeleteWaysText_ReleasesOnlyAfterADryRunThatListedObjects(t *testing.T) {
	noLocation := adviceBase()
	noLocation.Location = ""
	cycle := adviceBase()
	cycle.Series = true
	for name, c := range map[string]struct{ text, released string }{
		"its run's own":                {DeleteWaysText(adviceBase(), false), releasedAtTheRecordedLocation},
		"a shared store's":             {DeleteWaysText(adviceBase(), true), releasedAtTheRecordedLocation},
		"a ghostship cycle's":          {CycleWaysText(cycle, true), releasedAtTheRecordedLocation},
		"one that records no location": {DeleteWaysText(noLocation, true), releasedAfterAListingDryRun},
	} {
		text := c.text
		t.Run(name, func(t *testing.T) {
			assertInOrder(t, text, "If the dry run says `⛔ This delete would be REFUSED`, don't delete",
				"any other refusal says why. "+c.released)
			assert.NotContains(t, text, "Once a dry run, run again, says", "a dry run that lists nothing says it of a "+
				"wrong URL too")
		})
	}
	assert.Contains(t, DeleteWaysText(noLocation, true), "`cargoship delete s3://BUCKET/PREFIX/uploads/up-1 --dry-run`",
		"the URL to check is the one the user gives")
}
