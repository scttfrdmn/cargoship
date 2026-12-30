package cost

import (
	"cmp"
	"fmt"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// AdoptText is how to record an upload that completed with no record
// counting it, uploadID ("" for one the text names before it), stored
// under location, s3://bucket/prefix, in project's budget, and, with
// release, the command that then removes its reservation (#3013): `budget
// reconcile --adopt`'s dry run, which writes nothing, and the check that it
// reports the upload `adopted`, and nothing else you don't expect, as
// --adopt opens an entry in the project for every upload under the
// location that no open entry stands for; only then the same with --apply,
// and then the release. The texts gave the --apply alone, against #2988's
// rule that every way that changes the ledger gives its check first. With
// no location both name one to give: one with none lists the entries' own
// locations, where no entry stands for the upload. With no project they
// name one to give. Each command is quoted for a shell, as it can be shown
// on one line of a terminal.
func AdoptText(project, location, uploadID, release string) string {
	location = cmp.Or(location, "s3://BUCKET/PREFIX")
	upload := "the upload"
	if uploadID != "" {
		upload = "upload " + termsafe.Line(uploadID)
	}
	text := fmt.Sprintf("`%s` is a dry run of its record, which writes nothing: check that it reports %s `adopted`, and "+
		"nothing you don't expect, as --adopt opens an entry for every upload under the location that no open entry stands "+
		"for; then `%s` records it", ReconcileDryRunCommand(project, location), upload,
		reconcileCommand(project, location, " --adopt --apply"))
	if release != "" {
		text += ", and then `" + release + "` removes the reservation"
	}
	return text
}

// ReleasedWaysText is the ways on of what a run stored, if anything, that
// no record counts once its reservation is released (#2993): upload
// uploadID's, stored under location, in project ("" for each not known).
// Delete's dry run tells whether the upload completed, and deletes
// nothing. One that did is recorded (AdoptText). One that didn't is
// counted by its resume, or, if it won't be resumed, removed by a delete
// after its checks: `budget reconcile --adopt` adopts only an upload with a
// final manifest, and reports one without it `no_final_manifest`, so it
// can't record an interrupted one. The texts paired the release with the
// resume or the reconcile, as though either did for either.
func ReleasedWaysText(project, location, uploadID string) string {
	id := "ID"
	check := "`" + CheckUploadCommand("", "ID") + "`, of the upload its run's own warning or its log names,"
	resume := "resuming it where its run ran (`cargoship resume ID`)"
	if uploadID != "" {
		id = termsafe.Line(uploadID)
		check = "`" + CheckUploadCommand(location, uploadID) + "`"
		resume = "resuming it where its run ran (`cargoship resume " + termsafe.Line(shellarg.Quote(uploadID)) + "`)"
	}
	return fmt.Sprintf("%s tells whether its upload completed, reading it as a delete would, and deletes nothing. "+
		"`Will delete upload: %s` means it did: record it; %s. `Will delete interrupted upload: %s` or `Will delete upload "+
		"with no manifest: %s` means it didn't, and `budget reconcile --adopt` can't record it (it reports it "+
		"`no_final_manifest`): %s counts what it stored, or, if it won't be resumed, delete it, after the checks `cargoship "+
		"budget release --help` gives. A dry run that fails can't tell: find out why first, with the uploader's key or "+
		"credentials", check, id, AdoptText(project, location, uploadID, ""), id, id, resume)
}
