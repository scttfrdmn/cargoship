package cost

// Reservations at the budget gate (#2880). The gate checked a budget against
// this process's own read of the store, and an upload's spend was recorded
// only once it was stored, so two uploads that gated against one budget at
// once both passed and together took it over. A gate now reserves what it
// projects: it reads the store's reservations, then the ledger, checks the
// budget with the live reservations of the other gates counted, and writes
// its own beside them with a compare-and-swap of the reservations. A gate
// that loses the swap to another does it all again, so of two that race,
// the second counts the first.
//
// A reservation goes only once nothing it reserved is left uncounted: when
// the upload's record counts what it stored, or the upload stored nothing
// (BudgetHold.End). A run that stops after it stored data, and records
// nothing, leaves its reservation, which then errs high: it isn't renewed,
// and lasts LeftReservationTTL, unless a resume of its upload replaces it,
// a later record of its upload settles it (settledBy, #3012), or `budget
// release` removes it. A ghostship writer's later cycles keep its
// failed cycles' left reservations counted, since what those stored stays
// in S3. A run that dies without ending its hold leaves its reservation to
// expire, ReservationTTL after its last renewal.
//
// The reservations are a document of their own, beside the ledger: an S3
// store's <prefix>accrual/v1/reservations.json, under the accrual/* the
// store's credentials already need, and a local store's
// budgets.reservations.json, beside budgets.accrual.json. A cargoship before
// v0.56.0 reads and writes neither, so it doesn't drop them, rewrite them or
// fail on them; it doesn't count them or reserve either, so the cap holds
// across processes of v0.56.0 and later only.
//
// Each reservation is judged on its own (judgeReservations): an expired one
// is left out, and dropped by the next write; one a later release wrote,
// with a storage class this build doesn't price, is counted high; only a
// live one that can't be counted at all refuses, naming it. A storage class
// a later release adds is counted high here, at the highest storage price
// and the longest minimum storage duration this build knows; a class that
// must be counted otherwise needs reservationFormat bumped.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

const (
	// ReservationTTL is how long a gate's reservation lives past its last
	// renewal. A hold renews it every reservationRenewEvery while its upload
	// runs, so only a run that died, or that couldn't reach the store for
	// that long, lets it lapse; another gate then no longer counts it.
	ReservationTTL = 15 * time.Minute

	// LeftReservationTTL is how long a reservation lasts once its run has
	// left it (BudgetHold.End): the run stored data and no record counts it.
	// It is the time cargoship offers to resume an interrupted upload for
	// (pkg/resume's detector stops at 7 days), so the reservation counts the
	// upload for as long as a resume of it, which replaces the reservation
	// and records the upload, is the way on. Past that it no longer blocks
	// the budget; the gate that drops it says so.
	LeftReservationTTL = 7 * 24 * time.Hour

	// reservationRenewEvery is how often a hold renews its reservation: a
	// third of ReservationTTL, so two renewals can fail before it lapses.
	reservationRenewEvery = ReservationTTL / 3

	// reservationDateSlack is how far past the latest date a gate writes a
	// reservation's expiry, or its Keep, may be before the gate says it is
	// dated past it (datedBeyond, #3002), on a store with a clock of its
	// own, an S3 store, whose Date every writer dates by: the skew of a
	// writer's clock in the moment between its read and its write.
	reservationDateSlack = ReservationTTL

	// unclockedDateSlack is reservationDateSlack on a store with no clock of
	// its own, a local or NFS file (#3058 review): each writer dates its
	// reservations by its own clock there, which may be minutes or hours off
	// another's. A day covers a clock set to the wrong time zone, up to 14
	// hours off, so no running writer's reservation is named for its clock,
	// while one damaged or written by hand, as 2099, still is.
	unclockedDateSlack = 24 * time.Hour

	// reservationFormat is the newest format of the reservations document,
	// the highest this build reads; one above it is a newer cargoship's,
	// which this one neither reads nor writes. A change an older build
	// would count low, as a storage class it would count otherwise than
	// high, bumps it.
	reservationFormat = 1

	// reservationAttempts bounds a gate's, a renewal's or a release's
	// compare-and-swap attempts against other writers.
	reservationAttempts = 10

	// reservationCallBound bounds each read and write a renewal or a
	// release makes, which run after the command's own context may have
	// ended (a signal), so they can't hold the process.
	reservationCallBound = 30 * time.Second
)

// errEndBound is the cause of a read or write of a hold's group that the
// hold's EndBy deadline cut short (#2991), which the error it fails with
// wraps.
var errEndBound = errors.New("past the run's time to end")

// budgetReservation is one gate's hold on the cost budgets and volume
// quotas it checked (#2947): the loads it let through, as the gate priced
// them, and their size, until the upload's record counts them.
type budgetReservation struct {
	// ID is the hold's: random, made by the gate.
	ID string `json:"id"`
	// Holder is the Manager's that made it: random, one per Manager, which
	// a process gates with one at a time. A later gate of the same Manager
	// replaces it while its run holds it (a ghostship cycle after one whose
	// release failed), but not once the run has left it (Left).
	Holder string `json:"holder"`
	// Project is the project whose budget it was checked against; "" for
	// none. The global budget counts every project's.
	Project string `json:"project,omitempty"`
	// UploadID is the upload's, once known: given at the gate by a resume,
	// and set just before the run starts (BudgetHold.Name) otherwise. A
	// gate for the same upload, a resume of a run that died or left it,
	// replaces it.
	UploadID string `json:"upload_id,omitempty"`
	// Series names the runs it is one of that each store again what an
	// earlier one left with no record counting it: a ghostship writer's
	// cycles of one watch path, each of which uploads the change set a
	// failed one stored as an upload of its own. The writer can't delete
	// what a failed cycle stored, so it stays in S3, billed: a gate of the
	// series keeps the reservations of it that runs left counted, extending
	// each to LeftReservationTTL from the gate (#2880 review, round 3). ""
	// for none.
	Series string `json:"series,omitempty"`
	// Host is the host that made it, to tell a stuck one by.
	Host string `json:"host,omitempty"`
	// Loads are the uploads it let through: each in each class it can land
	// in, as the gate priced it (CheckWindowBudgets' loads).
	Loads [][]reservedUpload `json:"loads"`
	// VolumeBytes is the size of the upload it let through as a volume
	// quota counts it (#2947): its files' size before compression, with
	// what a resume's earlier runs stored, as its gate measured it, priced
	// or not. No cost budget reads it, so an upload its gate couldn't
	// price, which has no loads to reserve, is reserved for the volume
	// quotas alone. Zero for one a gate before v0.57.0 made, which a volume
	// quota counts at its loads' bytes (volumeGB).
	VolumeBytes int64 `json:"volume_bytes,omitempty"`
	// Made is when it was first written, and Expires when it lapses unless
	// renewed, both in the store's time. Expires says whether its run still
	// holds it (live); Keep, whether a writer may drop it.
	Made    time.Time `json:"made"`
	Expires time.Time `json:"expires"`
	// Keep is how long it is kept, and counted, once it has expired, for
	// the stored data no record counts that it holds (Stored), however its
	// run stopped renewing it (#2880 review, round 15): no writer drops it,
	// as a dead run's, until both Expires and Keep have passed. Each write
	// of a held one that holds such data sets it LeftReservationTTL from
	// the store's time, or later, as what it took in holds; a leave sets it
	// to the left one's expiry. So a reservation that holds stored data
	// lasts no shorter than a left one would, had its run left it at its
	// last write. Zero for one that holds none.
	Keep time.Time `json:"keep,omitzero"`
	// Left is when its run ended having stored data no record counts
	// (BudgetHold.End), zero while its run holds it. A left reservation
	// isn't renewed, and expires LeftReservationTTL after Left.
	Left time.Time `json:"left,omitzero"`
	// Stored is when the data it holds for began to be stored, as early
	// as is known: when it was made, for what its own run stored, or
	// earlier, for what a resume's earlier runs, or the run of a left
	// reservation it replaced, stored. Zero while nothing is stored. The
	// gate projects its loads from then, or from Made, so what they have
	// cost since is counted too (#2880 review).
	Stored time.Time `json:"stored,omitzero"`
	// Completed is when its run completed, having stored all of its
	// upload, with no record counting it: the record failed, retried
	// (BudgetHold.Unrecorded, #2880 review, round 3). No resume settles it:
	// `budget reconcile --adopt` records the upload, and `budget release`
	// then removes the reservation. Zero for none.
	Completed time.Time `json:"completed,omitzero"`
	// Location is where its upload is stored, s3://bucket/prefix, which the
	// ways on name, when its run gave it ("" for none).
	Location string `json:"location,omitempty"`
	// NoResume is set when its upload can't be resumed: its source is gone,
	// as a migration's extracted files are without --keep-temp
	// (BudgetHold.Unresumable, #2880 review, round 3), or a check refused
	// its version (Refused).
	NoResume bool `json:"no_resume,omitempty"`
	// Refused is set, with NoResume, when a check refused its upload's
	// version: the version it builds on changed while it ran, or another
	// upload took its version number (BudgetHold.Refused, #2880 review,
	// round 4). Its local resume state is marked refused, or removed, so no
	// resume completes it.
	Refused bool `json:"refused,omitempty"`
	// StateRemoved is set when its run failed and its failure's cleanup
	// removed the upload's local resume state (BudgetHold.ResumeStateRemoved,
	// #2880 review, round 6): no resume continues it, as with NoResume, and
	// S3 may still hold some of what the run sent, as a PUT whose answer was
	// lost may be stored after the cleanup. A reservation that replaces it
	// doesn't inherit it (inheriting).
	StateRemoved bool `json:"state_removed,omitempty"`

	// raw is the reservation as it was read, which a write puts back as it
	// was, so another release's fields aren't dropped; nil for one this
	// process made.
	raw json.RawMessage
	// bad is why it can't be read or used, as read; nil for one that can.
	bad error
	// counted is its loads as the gate counts them (judgeReservations).
	counted [][]NewUpload
	// high is set when a load of it is counted high (countable).
	high bool
	// stopped is set when, as judged, its run holds it but stopped
	// renewing it, and it is kept for the stored data it holds (stoppedAt).
	stopped bool
	// beyond is, when it is dated past what a gate writes, the latest a
	// gate dates one like it (datedBeyond, #3002); zero otherwise.
	beyond time.Time
}

// MarshalJSON writes r as it was read, when it was, so a field a later
// release added stays, and otherwise as its fields are.
func (r budgetReservation) MarshalJSON() ([]byte, error) {
	if r.raw != nil {
		return r.raw, nil
	}
	type fields budgetReservation // its fields, without this method
	return json.Marshal(fields(r))
}

// name is how r is named in a message: its upload's id, or its own, each
// as it can be shown on one line of a terminal (termsafe.Line): the store is
// shared, so another writer wrote what it holds (#2880 review).
func (r budgetReservation) name() string {
	if r.UploadID != "" {
		return fmt.Sprintf("upload %s's reservation", termsafe.Line(r.UploadID))
	}
	if r.ID != "" {
		return fmt.Sprintf("reservation %s", termsafe.Line(r.ID))
	}
	return "a reservation with no id"
}

// releaseCommand is the command that removes r, one that can't be counted
// (Manager.ReleaseReservations): by its own id, quoted for a shell, or, for
// one with none, every reservation that can't be counted
// (Manager.ReleaseUnreadableReservations). Not by its upload's id (#2880
// review, round 7): that removes every reservation of the upload, a
// running resume's that counts it among them, or, while r is held, none.
func (r budgetReservation) releaseCommand() string {
	if r.ID != "" {
		return ReleaseCommand(r.ID)
	}
	return "cargoship budget release --unreadable"
}

// ReleaseCommand is the command that removes the budget gate's reservation
// named id, an upload's id or a reservation's own (Manager.ReleaseReservations):
// id quoted for a shell, after "--" when it starts with "-", which would read
// as a flag, and as it can be shown on one line of a terminal.
func ReleaseCommand(id string) string {
	sep := " "
	if strings.HasPrefix(id, "-") {
		sep = " -- "
	}
	return "cargoship budget release" + sep + termsafe.Line(shellarg.Quote(id))
}

// DatedBeyondText is what the budget gate, a refusal and `budget status`
// say of r, a reservation dated past what a gate writes (DatedBeyond,
// #3002): whose it is, and until when it is counted. #3058 review: and
// what to check before it goes, by how its run ended, and never a release
// without that check. One its run holds and renews is in flight on its
// host: that run is to be checked first, and the reservation isn't to be
// released while it runs, since what it stores would then be counted by
// nothing until its next renewal writes it back; round 3, once that run is
// gone, its ways on (heldBeyondText), as nothing else ends it. One its run
// left, or stopped renewing, is to be released only once what its run
// stored is deleted or counted, or, for a completed upload, recorded, by
// the ways on `budget status` gives for how its run ended, with their
// checks, and a refusal with it. It said a reconcile --adopt dry run,
// which lists no failed upload's chunks, at s3://BUCKET/PREFIX when r named
// no location; and, round 2, delete's dry run, which status gives neither
// a completed upload nor one its run didn't name. Round 4: so each of
// those has its own ways on, held or not, in status's order, one that
// names no upload first (unnamedBeyondText), then a completed one's record
// (completedBeyondText). Its upload and host are
// another writer's, from the shared store, so each is shown as one line of
// a terminal can show it (termsafe.Line).
func DatedBeyondText(r GateReservation) string {
	name, on := "reservation "+termsafe.Line(r.ID), ""
	if r.UploadID != "" {
		name = "upload " + termsafe.Line(r.UploadID) + "'s reservation " + termsafe.Line(r.ID)
	}
	if r.Host != "" {
		on = " on " + termsafe.Line(r.Host)
	}
	text := fmt.Sprintf("%s, made at %s by a run%s, is dated past what a gate writes: it is counted until %s, where a gate "+
		"dates one like it no later than %s, so it is damaged, or was written by hand or by a writer whose clock is ahead. "+
		"It is counted as read, erring high", name, r.Made.UTC().Format("2006-01-02 15:04 UTC"), on,
		r.CountedUntil().UTC().Format("2006-01-02 15:04 UTC"), r.DatedBeyond.UTC().Format("2006-01-02 15:04 UTC"))
	if r.Left.IsZero() && !r.Stopped {
		return text + heldBeyondText(r, on)
	}
	// #3058 review, round 3: by status's ways on for how its run ended,
	// which for a completed upload are its record, not delete's dry run.
	// Round 4: in status's order, one that names no upload first, which no
	// check of status's looks at, and a completed one's record here.
	text += ", until it is released. "
	switch {
	case r.UploadID == "":
		return text + unnamedBeyondText(r, on)
	case !r.Completed.IsZero():
		return text + completedBeyondText(r)
	}
	return text + "Release it only once what its run stored is deleted or counted: `cargoship budget status --global` " +
		"gives the ways on for how its run ended, each with its checks first"
}

// DatedBeyondGivesWaysOn reports whether DatedBeyondText gives r's ways
// on itself, in place of those of how its run ended (#3058 review, round
// 5): for one its run left, or stopped renewing, whose upload completed,
// whose record it gives its dry run first, and the release by its own id,
// or whose run named no upload. A refusal and `budget status` then print
// only it, so they give one set of steps, not two that differ.
func (r GateReservation) DatedBeyondGivesWaysOn() bool {
	return !r.DatedBeyond.IsZero() && (!r.Left.IsZero() || r.Stopped) && (r.UploadID == "" || !r.Completed.IsZero())
}

// heldBeyondText is DatedBeyondText's ways on of r, which its run holds,
// as the store says, on, its host's " on HOST" ("" for none) (#3058
// review, round 3). A run that still runs renews it within ReservationTTL,
// which dates its expiry again. One whose run is gone is never judged
// stopped, its expiry being ahead, so nothing ends it: a resume of its
// upload doesn't replace one held (replaces), and a release by the
// upload's id keeps it (ReleaseReservations). Only a release by its own
// id removes it, once what its run stored, if anything, is counted,
// recorded or deleted, or before a resume whose gate it refuses. Round 4:
// not on one reading of its expiry, which a running one's dated by hand
// meets. Round 5: nor on a second's, a renewal's time later, which shows
// the same expiry for a run that can't reach the store as for one that is
// gone, as its writes don't land: that is a reason to check its host, and
// only no run there holding it says its run is gone. One that names no upload, or
// whose upload completed, has its own ways on, and the commands it gives
// are at its location when it records one.
func heldBeyondText(r GateReservation, on string) string {
	runs := "the run that made it still runs"
	ends := "nothing ends it, its expiry being ahead"
	if r.UploadID != "" {
		runs = "cargoship still runs upload " + termsafe.Line(r.UploadID)
		ends = "nothing ends it: a resume of its upload doesn't replace a reservation dated as held, and a release by the " +
			"upload's ID keeps it"
	}
	check := "on its host"
	if on != "" {
		check = strings.TrimPrefix(on, " ")
	}
	ttl := int(ReservationTTL / time.Minute)
	// Round 5: the same expiry a renewal's time later says only that no
	// renewal landed, as a run that can't reach the store's doesn't: only
	// its host says its run is gone, and every way on comes after that.
	text := fmt.Sprintf(". Its run holds it, as the store says. A run that still runs renews it within %d minutes, which dates "+
		"its expiry again when its write lands, and its end releases it or leaves it: check that run first. While %s%s, "+
		"don't release it: what that run stores would be counted by nothing until its next renewal writes it back. If "+
		"`cargoship budget status --global`, %d minutes from now or later, still shows it renewed until %s, no renewal of it "+
		"has landed: its run is gone, or can't reach the budget store (its writes denied, cut off or failing), which looks "+
		"the same from here, so go and check %s. Only once no run%s holds it is its run gone, without leaving it, as one "+
		"that died is, and %s. ", ttl, runs, on, ttl, r.Expires.UTC().Format("2006-01-02 15:04 UTC"), check, on, ends)
	switch {
	case r.UploadID == "":
		return text + unnamedBeyondText(r, on)
	case !r.Completed.IsZero():
		return text + completedBeyondText(r)
	}
	where := ""
	if r.Location == "" {
		where = upperFirst(noLocationLead)
	}
	id := termsafe.Line(r.UploadID)
	ways := where + "If it won't be resumed, "
	if r.NoResume || r.Refused || r.StateRemoved {
		ways = where + "It can't be resumed: its source is gone, a check refused its version, or its resume state is gone. So "
	} else {
		there := cmp.Or(on, " where it ran")
		ways = fmt.Sprintf("%sResuming it%s (`cargoship resume %s`) finishes it, and its record counts what it stored; if this "+
			"reservation is what refuses the resume's gate, release it first, as below. %s", where, there,
			termsafe.Line(shellarg.Quote(r.UploadID)), ways[len(where):])
	}
	return text + fmt.Sprintf("%s`%s` tells whether it completed, reading it as a delete would, and deletes nothing. `Will "+
		"delete upload: %s` means it did: record it, not delete it: %s. `Will delete interrupted upload: %s` or `Will delete "+
		"upload with no manifest: %s` means it didn't: delete what it lists (`%s`), after the checks `cargoship budget "+
		"release --help` gives. A dry run that fails can't tell: find out why first. Once what its run stored is counted, "+
		"recorded or deleted, `%s`, its own ID, removes the reservation", ways, CheckUploadCommand(r.Location, r.UploadID), id,
		recordSteps(r), id, id, DeleteUploadCommand(r.Location, r.UploadID), ReleaseCommand(r.ID))
}

// noLocationLead is where to find what a reservation that records no
// location stores, before the commands that name s3://BUCKET/PREFIX in its
// place (#3058 review, round 4, as #3070's): the destination its run was
// given, which a resumable run's reservation doesn't record.
const noLocationLead = "its reservation records no location, so first find where the upload is stored: the destination its " +
	"run was given, as that run's command or its log names it. Give its bucket and prefix in place of BUCKET and PREFIX in " +
	"each command here. "

// upperFirst is s with its first letter upper-case.
func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// unnamedBeyondText is the ways on of r, dated past what a gate writes,
// whose run named no upload, on its host's " on HOST" (#3058 review, round
// 4): neither a resume nor delete's dry run, nor `budget release --help`'s
// checks, which each take its upload's ID, can look at what it stored, so
// only what its run said can tell, and where it was storing, if r records
// it. As status, and StoppedReservationText, tell it before a completed
// one.
func unnamedBeyondText(r GateReservation, on string) string {
	where := ""
	if r.Location != "" {
		where = " (it was storing under " + termsafe.Line(r.Location) + ")"
	}
	return fmt.Sprintf("Its run named no upload, so no resume, and no dry run of a delete, can look at what it stored, if "+
		"anything: only that run's own warning, its output or its log,%s, can tell what it stored and where%s. Once that is "+
		"deleted or counted, `%s` removes it", cmp.Or(on, " where it ran"), where, ReleaseCommand(r.ID))
}

// completedBeyondText is the ways on of r, dated past what a gate writes,
// whose upload completed with no record counting it (#3058 review, rounds
// 3 and 4): its record, the dry run first, at its location when r records
// one, and then the release of its own id, which removes it held or not.
func completedBeyondText(r GateReservation) string {
	where := ""
	if r.Location == "" {
		where = upperFirst(noLocationLead)
	}
	return fmt.Sprintf("Its upload completed at %s, but no record counts it: record it, not delete it. %s%s, and then `%s`, "+
		"its own ID, removes the reservation", r.Completed.UTC().Format("2006-01-02 15:04 UTC"), where,
		upperFirst(recordSteps(r)), ReleaseCommand(r.ID))
}

// recordSteps is how to record r's upload, which completed (#3058 review,
// round 4): `budget reconcile --adopt`'s dry run, which writes nothing,
// what to check in it, and then the same command with --apply, at r's
// location, or s3://BUCKET/PREFIX for one it doesn't record (noLocationLead
// says where to find it), in r's project, or PROJECT for none.
func recordSteps(r GateReservation) string {
	location := cmp.Or(r.Location, "s3://BUCKET/PREFIX")
	project := ""
	if r.Project == "" {
		project = "it was checked against no project, so give the project to record it in, in place of PROJECT: "
	}
	return fmt.Sprintf("%s`%s` is a dry run of its record, which writes nothing: check that it reports upload %s `adopted`, "+
		"and nothing you don't expect, as --adopt opens an entry for every upload under the location that no open entry "+
		"stands for; then `%s` records it", project, reconcileCommand(r.Project, location, " --adopt"),
		termsafe.Line(r.UploadID), reconcileCommand(r.Project, location, " --adopt --apply"))
}

// ReconcileDryRunCommand is the dry run of the command that records an
// upload stored under location, s3://bucket/prefix, which no record
// counts, in project's budget (#2880 review, round 3; #2988): `budget
// reconcile --adopt`, which opens entries for data no entry stands for,
// without --apply, so it says what it would record and writes nothing.
// AdoptText gives it, what to check in it, and the --apply. With no
// project it names one to give; with no location, one to give too, as a
// left upload's ways on need one: a listing of the entries' own locations
// finds no upload that none of them stands for. Each value is quoted for a
// shell, as it can be shown on one line of a terminal.
func ReconcileDryRunCommand(project, location string) string {
	return reconcileCommand(project, cmp.Or(location, "s3://BUCKET/PREFIX"), " --adopt")
}

// RecountText is how to count what runs of upload uploadID, stored under
// location, s3://bucket/prefix, in project's budget, stored after the record
// that counts it, and, with release, the command that then removes the
// reservation that holds it (#3044 review, round 5): `budget reconcile
// --adopt`'s dry run, which writes nothing, and what to check in it; then
// the same with --apply, which corrects the upload's entries to what S3
// holds of it; and only then the release. With no location the reconcile
// lists the entries' own locations, the record's among them.
//
// Round 6: and first, that no run of the upload is still storing it, and
// how to tell. The reconcile counts only what S3 lists as it runs, so a
// report of nothing says nothing of what such a run, or a multipart
// upload's parts it hasn't completed, stores after: released then, that was
// counted nowhere.
func RecountText(project, location, uploadID, release string) string {
	id := termsafe.Line(uploadID)
	text := fmt.Sprintf("First check that no run of upload %s is still storing it: `cargoship budget status` lists no "+
		"reservation of it in flight, nor one whose run stopped renewing it without leaving it, as a run still storing it "+
		"may hold. The reconcile counts only what S3 lists as it runs, so what it reports says nothing of what a run still "+
		"storing the upload stores after it. Then `%s` is a dry run of the reconcile "+
		"that counts what S3 holds of it, which writes nothing: what it reports of upload %s, `resized` or `class_opened`, "+
		"is what a run of it stored after its record, and none of those, that none did; check too that it reports nothing "+
		"you don't expect, as --adopt opens an entry for every upload under the location that no open entry stands for; "+
		"then `%s` counts it", id, reconcileCommand(project, location, " --adopt"), id,
		reconcileCommand(project, location, " --adopt --apply"))
	if release != "" {
		text += ", and then `" + release + "` removes the reservation"
	}
	return text
}

// RecordApartText is why a run's reservation of upload uploadID, complete,
// in project's budget, stored under location ("" for none it records),
// stays, rec, the record of the upload the run made or found, settling none
// of it (BudgetHold.RecordedApart), and the ways on, with release, the
// command that then removes the reservation (#3044 review, round 6). Never
// a resume: the upload is complete. A record under another project, of the
// upload where the run stored it, counts that data in its own project's
// budget, so the way on is that project's reconcile, which counts what the
// record doesn't (RecountText), and then the release. With none in
// project's at location, the way on is the adopt that records it there
// (AdoptText), after where to find the location, where the reservation
// records none (whereFirst).
func RecordApartText(project, location, uploadID string, rec UploadRecord, release string) (why, ways string) {
	in := func(p string) string {
		if p == "" {
			return "no project"
		}
		return "project " + termsafe.Line(p)
	}
	if rec.Found() && rec.UploadID == uploadID && rec.Project != project &&
		(location == "" || locationKey(location) == rec.Location) {
		return fmt.Sprintf("a record counts it under %s, not under this run's %s, whose budget this run's reservation "+
			"counts it in", in(rec.Project), in(project)), RecountText(rec.Project, rec.recorded(), uploadID, release)
	}
	why = "no record of it in this run's " + in(project)
	if location != "" {
		why += " at " + termsafe.Line(location)
	}
	why += " that this run could read counts it"
	return why, upper(whereFirst(GateReservation{Location: location}, false)) + AdoptText(project, location, uploadID, release)
}

// reconcileCommand is `budget reconcile` of project with flags, after
// --location location when there is one.
func reconcileCommand(project, location, flags string) string {
	if location != "" {
		flags = " --location " + shellarg.Quote(location) + flags
	}
	switch {
	case project == "":
		return termsafe.Line("cargoship budget reconcile PROJECT" + flags)
	case strings.HasPrefix(project, "-"): // after "--", which ends the flags
		return termsafe.Line("cargoship budget reconcile" + flags + " -- " + shellarg.Quote(project))
	}
	return termsafe.Line("cargoship budget reconcile " + shellarg.Quote(project) + flags)
}

// CheckUploadCommand is the command that lists what S3 holds of upload
// uploadID, stored under location, s3://bucket/prefix, without deleting it
// (#2880 review, round 6): delete's dry run, which lists the upload's
// prefix where no manifest names its objects. It is quoted for a shell, as
// DeleteUploadCommand is.
func CheckUploadCommand(location, uploadID string) string {
	return DeleteUploadCommand(location, uploadID) + " --dry-run"
}

// DeleteUploadCommand is the command that deletes upload uploadID, stored
// under location, s3://bucket/prefix (#2880 review, round 3), quoted for a
// shell, as it can be shown on one line of a terminal. With no location it
// names the bucket and prefix to give.
func DeleteUploadCommand(location, uploadID string) string {
	return termsafe.Line("cargoship delete " + uploadURL(location, uploadID))
}

// uploadURL is upload uploadID's URL under location, s3://bucket/prefix,
// quoted for a shell; with no location, under the bucket and prefix to give.
func uploadURL(location, uploadID string) string {
	if location == "" {
		return "s3://BUCKET/PREFIX/uploads/" + shellarg.Quote(uploadID)
	}
	return shellarg.Quote(strings.TrimRight(location, "/") + "/uploads/" + uploadID)
}

// DeleteWaysText is how to delete what r's upload stored that no record
// counts, and then remove r (#2988): delete's dry run first, the delete,
// and the release only once a second dry run of the URL a first listed
// objects under says nothing is stored (deleteRest). With
// shared, r was read from the shared budget store, as a refusal and
// `budget status` read it, which any machine using the store can write, a
// fleet writer's included, and delete removes a completed upload as
// readily as a stopped one; so it first says how to tell that the upload
// is the stopped run's, and, round 2, how delete's dry run tells one that
// completed: by what it says it read. Only its naming the upload
// interrupted, or with no manifest, is of one that didn't; one that fails
// says nothing of it, as `cargoship list`'s failure didn't, which the text
// took for one that didn't. A run's own warning of its own upload needs
// no check that it is the run's; one that a resume can finish tells one
// that completed by the same dry run (#3067), as the resume the warning
// names may have completed it, and recorded it, by the time the delete is
// run. The shared one records one that completed as AdoptText says, its
// dry run's check first. One with no location says where to find it
// before any command that needs it (whereFirst). It is for a reservation
// that names its upload, each command quoted for a shell, as it can be
// shown on one line of a terminal. For one whose run stopped renewing it
// (Stopped), the delete waits until that run is gone, as its resume does.
func DeleteWaysText(r GateReservation, shared bool) string {
	id := termsafe.Line(r.UploadID)
	switch {
	case !shared && (r.NoResume || r.Refused || r.StateRemoved):
		return "To delete what it stored: " + whereFirst(r, false) + deleteSteps(r)
	case !shared:
		// #3067: the resume its run's own warning names may have completed
		// it, and recorded it, by the time the delete is run: delete's dry
		// run tells, as the shared one's does.
		return fmt.Sprintf("To delete what it stored: %s`%s` lists what S3 holds of it, and deletes nothing. If it says `Will "+
			"delete upload: %s`, it read the upload's final manifest, so a resume completed it: don't delete it, as that "+
			"resume's record counts it, or its own warning says how to record it. A dry run that fails can't tell: find out "+
			"why first. Otherwise delete what it lists %s", whereFirst(r, false), CheckUploadCommand(r.Location, r.UploadID),
			id, deleteRest(r))
	}
	gone := ""
	if r.Stopped { // its run may still be storing (StoppedReservationText)
		gone = " once that run is gone,"
	}
	return fmt.Sprintf("To delete what it stored,%s first check that it is your stopped run's: that run's own warning named "+
		"the upload, or `cargoship budget status` shows that run's host and when it stopped. %sThen `%s` reads it as the "+
		"delete would, and deletes nothing. If it says `Will delete upload: %s`, it read the upload's final manifest, so the "+
		"upload completed: don't delete it; ask whoever stored it, or record it: %s. Only `Will delete interrupted upload: "+
		"%s` or `Will delete upload with no manifest: %s` is of one that didn't complete, and a dry run that fails can't tell "+
		"(an encrypted manifest read without its key, a denied read, a network failure): stop, and find out why with the "+
		"uploader's key or credentials. For one that didn't complete, delete what it lists %s", gone, upper(whereFirst(r, true)),
		CheckUploadCommand(r.Location, r.UploadID), id,
		// #3067: recorded after AdoptText's check of the dry run, as #3013
		// has it, not "a dry run, and then with --apply".
		AdoptText(r.Project, r.Location, r.UploadID, ReleaseCommand(cmp.Or(r.UploadID, r.ID))), id, id, deleteRest(r))
}

// whereFirst is, for r, which records no location, where to find it before
// the commands that name s3://BUCKET/PREFIX in its place (#3067): they gave
// that before saying where to find what goes there. A run that stored data
// and can be resumed records none, so its own warning names none either:
// it is the destination the run was given, which, with shared, a reader
// other than the run finds in that run's command or its log. "" for one
// that records it.
func whereFirst(r GateReservation, shared bool) string {
	switch {
	case r.Location != "":
		return ""
	case shared:
		return "its reservation records no location, so first find where the upload is stored: the destination its run " +
			"was given, as that run's command or its log names it. Give its bucket and prefix in place of BUCKET and " +
			"PREFIX in each command here. "
	}
	return "this run's reservation records no location, so give the bucket and prefix of the destination this run was " +
		"given in place of BUCKET and PREFIX in each command here. "
}

// upper is s with its first letter upper-case.
func upper(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// deleteSteps is the dry run, the delete and the release of DeleteWaysText.
func deleteSteps(r GateReservation) string {
	return fmt.Sprintf("`%s` lists what S3 holds of it; delete that %s", CheckUploadCommand(r.Location, r.UploadID), deleteRest(r))
}

// deleteRest is the delete of what a dry run listed, after the refusal of
// one that may still be storing (#2988 review, round 2), and the release
// once a dry run says nothing is stored, as it says it, and nothing it
// can't tell.
//
// #2988 review, round 3: a warning in the dry run stops it, as one says it
// couldn't look at all of the upload, or found something to check first.
// Round 4: any line it marks ⚠️ but its header, each line that says what it
// leaves unlisted, unlooked at, undeleted or open among them (`Not listed:`,
// `Not looked at:`, `Not deleted:`, `Not aborted:`), which it didn't mark.
// The release takes a first dry run of the URL that listed objects of the
// upload, and a second of that same URL, after the delete, that says
// nothing else is stored: delete says that, word for word, of a wrong
// bucket or prefix too, and the URL is built from the bucket and prefix
// the user gives when r records no location, so a mistyped prefix said it
// on the first dry run, and the release left the upload's data stored and
// uncounted.
func deleteRest(r GateReservation) string {
	return fmt.Sprintf("(`%s`). If the dry run says `⛔ This delete would be REFUSED`, don't delete: it refuses one written to in "+
		"the last few minutes, as a run still storing it may be, so wait, and run the dry run again; any other refusal says "+
		"why. If it prints any line marked ⚠️ but its `Will delete` line, such as `⚠️ Not looked at:`, `⚠️ Not listed:` or "+
		"`⚠️ Kept:`, stop, and don't delete: something of the upload may be where it didn't look, or stay stored or open "+
		"after the delete, or there is something to check first, and the line says what. A `Kept:` line it doesn't mark "+
		"keeps what other uploads name, which their records count. Release the reservation only once a "+
		"dry run of that URL listed objects of the upload, and then, after the delete, a second dry run of that same URL "+
		"says `nothing else is stored under its uploads/%s/; check the upload ID and the prefix`: then `%s` removes the "+
		"reservation. If the first dry run already says nothing is stored, that URL is wrong, or the upload is stored "+
		"elsewhere: don't release; find where it is stored (`cargoship budget status` shows its location when the "+
		"reservation records one; otherwise the run's own warning or its log names it), and run the dry run there",
		DeleteUploadCommand(r.Location, r.UploadID), termsafe.Line(r.UploadID), ReleaseCommand(cmp.Or(r.UploadID, r.ID)))
}

// CycleWaysText is the ways on of r, a reservation a failed ghostship
// cycle left, or stopped renewing (GateReservation.Series, #2988): its
// writer can't delete what the cycle stored. While the writer holds the
// cycle's resume state, which `fleet status` counts under HELD, `cargoship
// resume` finishes it there, and replaces r (resumeGateLoad names the
// upload); once the agent retires the state, `fleet status --json` names
// the upload among the writer's unfinished_uploads, which is the check
// before the delete, made with credentials that can, after where to find
// its location for one that records none (whereFirst, #3067). One whose version a
// check refused, or whose resume state is gone, no resume can finish: it
// is deleted as DeleteWaysText says, with shared as there.
func CycleWaysText(r GateReservation, shared bool) string {
	if r.NoResume || r.Refused || r.StateRemoved {
		return "No resume can finish it, since a check refused its version, or its resume state is gone, and the writer's " +
			"credentials can't delete, so use credentials that can. " + DeleteWaysText(r, shared)
	}
	return fmt.Sprintf("While the writer holds the cycle's resume state (`cargoship fleet status` counts those under HELD, "+
		"and `cargoship resume list` on the writer names them), `cargoship resume %s` there, with the agent stopped, finishes "+
		"the cycle, records it and replaces the reservation. Once the agent retires the state, as it does when a later cycle "+
		"of the watch path completes or more than a few have failed in a row, `cargoship fleet status --json` names the "+
		"upload among the writer's `unfinished_uploads`: check that it is there. %sThen, with credentials that can delete, "+
		"which the writer's can't, %s", termsafe.Line(shellarg.Quote(r.UploadID)), upper(whereFirst(r, shared)), deleteSteps(r))
}

// storedFrom is when what r holds for began to be stored, as far as the
// store says: Stored, or Made for a left reservation, which only a run that
// stored data leaves; zero for one whose run, as far as is known, has
// stored nothing.
func (r budgetReservation) storedFrom() time.Time {
	if !r.Stored.IsZero() {
		return r.Stored
	}
	if !r.Left.IsZero() {
		return r.Made
	}
	return time.Time{}
}

// earliest is the earlier of a and b, each zero for none.
func earliest(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero() || a.Before(b):
		return a
	}
	return b
}

// reservedUpload is a NewUpload as a reservation stores it.
type reservedUpload struct {
	Class       config.StorageClass           `json:"class"`
	Bytes       int64                         `json:"bytes"`
	Objects     int64                         `json:"objects,omitempty"`
	Small       *pricingfallback.SmallObjects `json:"small,omitempty"`
	Rate        AccrualRate                   `json:"rate"`
	OneTime     pricelist.Amount              `json:"one_time"`
	StoredSince time.Time                     `json:"stored_since,omitzero"`
}

// reservedOf is u as a reservation stores it. It is a conversion, so a field
// added to NewUpload doesn't build until reservedUpload has it too, and the
// reservation format is looked at (reservationFormat).
func reservedOf(u NewUpload) reservedUpload { return reservedUpload(u) }

// upload is u as the gate prices it.
func (u reservedUpload) upload() NewUpload { return NewUpload(u) }

// countable is u, of a reservation made at made, as the gate counts it, and
// whether it is counted high. A load in a storage class this build doesn't
// price, a later release's, is counted in the class with the longest
// minimum storage duration; one with no storage price is counted at the
// table's highest, as is an archive class's 8 KB an object, or
// Intelligent-Tiering's monitoring, without its own. Either errs high. A
// load that can't be counted at all, a negative or non-finite size or
// price, is an error.
func (u reservedUpload) countable(made time.Time) (NewUpload, bool, error) {
	r := u.Rate
	for _, v := range []float64{r.List, r.Net, r.StandardList, r.StandardNet, r.MonitoringList, r.MonitoringNet} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return NewUpload{}, false, fmt.Errorf("a rate of %v isn't a price", v)
		}
	}
	switch {
	case u.Bytes < 0 || u.Objects < 0:
		return NewUpload{}, false, fmt.Errorf("a negative size: %d bytes, %d objects", u.Bytes, u.Objects)
	case !isAmount(u.OneTime):
		return NewUpload{}, false, fmt.Errorf("its one-time cost %+v isn't a cost", u.OneTime)
	}
	n, high := u.upload(), false
	if !slices.Contains(pricingfallback.Classes(), n.Class) {
		n.Class, high = longestMinimumClass(), true
	}
	if n.Rate.List <= 0 {
		price, _ := pricingfallback.StoragePriceErringHigh(u.Class)
		n.Rate.List, n.Rate.Net, n.Rate.Source, high = price, price, RateHighest, true
	}
	if n.Rate.StandardList <= 0 && hasStandardOverhead(n.Class) {
		price, _ := pricingfallback.StoragePriceErringHigh(config.StorageClassStandard)
		n.Rate.StandardList, n.Rate.StandardNet, high = price, price, true
	}
	if n.Rate.MonitoringList <= 0 && pricingfallback.MonitoringCost(n.Class, 1, 1<<20) > 0 {
		fee := pricingfallback.IntelligentTieringMonitoringFee
		n.Rate.MonitoringList, n.Rate.MonitoringNet, high = fee, fee, true
	}
	if _, err := n.entry(made); err != nil {
		return NewUpload{}, false, err
	}
	return n, high, nil
}

// longestMinimumClass is the class this build prices whose minimum storage
// duration is the longest: what a class it doesn't price is counted in.
func longestMinimumClass() config.StorageClass {
	best := config.StorageClassStandard
	for _, c := range pricingfallback.Classes() {
		if pricingfallback.MinStorageDays(c) > pricingfallback.MinStorageDays(best) {
			best = c
		}
	}
	return best
}

// live reports whether r's run still holds it at now, the store's time: it
// was renewed, or left, within its expiry.
func (r budgetReservation) live(now time.Time) bool { return now.Before(r.Expires) }

// until is when r stops being counted unless it is written again: when it
// expires, or, for one that holds stored data, when it is no longer kept
// (Keep), whichever is later.
func (r budgetReservation) until() time.Time { return latest(r.Expires, r.Keep) }

// kept reports whether r is still counted at now, the store's time: live,
// or kept for the stored data it holds (#2880 review, round 15). A writer
// drops only one that isn't.
func (r budgetReservation) kept(now time.Time) bool { return now.Before(r.until()) }

// stoppedAt reports whether, at now, r's run holds it, not having left it,
// but stopped renewing it, and it is kept for the stored data it holds: its
// run died, or can't reach the store. It is counted, and replaced, as a
// left one is (#2880 review, round 15).
func (r budgetReservation) stoppedAt(now time.Time) bool {
	return r.Left.IsZero() && !r.live(now) && r.kept(now)
}

// recordStoreSlack is how much earlier than its time, by the store's clock
// (AccrualEntry.StoreAt), a record of an upload is taken to have been made,
// where the gate judges whether it settles a reservation of the upload
// (recordTime, #3044 review, round 3): a reservation's times are the
// store's too, but each is a reading of its Date header, to the second,
// taken a request's time from when the run wrote it or stopped storing, and
// the record's is this host's clock corrected by the skew its book last
// measured, which drifts with this host's clock between reads. A minute
// covers those, so a record of a time within one of a reservation's settles
// nothing, erring high.
const recordStoreSlack = time.Minute

// recordHostSlack is how much earlier than its time, by its host's clock,
// a record that doesn't give the store's (AccrualEntry.StoreAt) is taken to
// have been made (recordTime, #3044 review, round 3): one on a store with no
// clock of its own, a local or NFS file, whose writers each date what they
// write by their own; or one a build before v0.57.0 made, or one adopted.
// No bound on how far the recording host's clock is from the one that wrote
// the reservation is known there, so it is a day, erring high: a record
// settles only a reservation left a day before it, and the gate counts one
// left since beside the record, for as long as it is kept, as it did before
// #3012, with the commands that release it.
const recordHostSlack = 24 * time.Hour

// recordTime is when a record of an upload was made (#3044 review, round
// 3): at, by the store's clock where store is set, by its host's otherwise.
type recordTime struct {
	at    time.Time
	store bool
	// location is where the record's entry records the upload is stored,
	// as it spells it (recordedLocation): a rooted location keeps the
	// slash after its bucket (#2141), which its canonical key, which
	// records are found by, drops (#3044 review, round 6).
	location string
}

// recordTimeOf is when e's record was made: its StoreAt, by the store's
// clock, or, without one, its record's time, by its host's (recordedAt).
func recordTimeOf(e *AccrualEntry) recordTime {
	if !e.StoreAt.IsZero() {
		return recordTime{at: e.StoreAt, store: true}
	}
	return recordTime{at: e.recordedAt()}
}

// floor is the earliest time, by the store's clock, that t's record may
// have been made at: at, less recordStoreSlack, or, by its host's clock,
// recordHostSlack. A record settles only what was written before it
// (settledBy); zero for none.
func (t recordTime) floor() time.Time {
	switch {
	case t.at.IsZero():
		return time.Time{}
	case t.store:
		return t.at.Add(-recordStoreSlack)
	}
	return t.at.Add(-recordHostSlack)
}

// uploadKey is an upload as a record and a reservation both name it: its
// project and its id (#3044 review). A record of the same id under another
// project counts none of this project's data.
type uploadKey struct{ project, upload string }

// uploadRecords is, of each upload, by the location its record names, in
// UploadLocation's form (locationKey), its latest record: the one made
// latest, as its floor gives it (Manager.uploadRecords). A record that names
// no location isn't in it: it can't be told to count the upload at any
// location (#3044 review, round 3).
type uploadRecords map[uploadKey]map[string]recordTime

// latestAt is the latest of records' records of project's upload upload at
// location, or, for "", at any location: the one whose floor is latest;
// zero for none.
func (records uploadRecords) latestAt(project, upload, location string) recordTime {
	var out recordTime
	for loc, t := range records[uploadKey{project, upload}] {
		if (location == "" || loc == locationKey(location)) && t.floor().After(out.floor()) {
			out = t
		}
	}
	return out
}

// locationKey is loc, an upload's s3://bucket/prefix, in UploadLocation's
// form, as locations are compared (canonicalLocation); as given where it
// isn't one.
func locationKey(loc string) string {
	if key, err := canonicalLocation(loc); err == nil {
		return key
	}
	return loc
}

// lastWritten is when r's run last wrote it, as far as r says: when it left
// it, or, for one it holds, ReservationTTL before its expiry, which each of
// its run's writes sets.
func (r budgetReservation) lastWritten() time.Time {
	if !r.Left.IsZero() {
		return r.Left
	}
	return r.Expires.Add(-ReservationTTL)
}

// settleable reports whether, at now, a record of r's upload may settle r
// (#3044 review): one its run left, or a completed upload's (Completed)
// whose run holds it no longer, not live. Not one whose run only stopped
// renewing it (stopped), which isn't one its run left: a run that stops
// renewing, its host suspended or cut off from the store, may still be
// storing, and renews it, with what it stored since, once it can. Nor one
// its run holds.
func (r budgetReservation) settleable(now time.Time) bool {
	return r.UploadID != "" && (!r.Left.IsZero() || (!r.Completed.IsZero() && !r.live(now)))
}

// ofUpload reports whether r is a reservation of upload in project, at
// location: the same id in the same project, at the same location, in
// UploadLocation's form, where r names one (#3044 review). A location of ""
// is no upload's (round 3): what settles the reservations of an upload
// (settledBy, holdSettle) settles only those of one it locates.
func (r budgetReservation) ofUpload(project, upload, location string) bool {
	return r.UploadID != "" && r.UploadID == upload && r.Project == project && location != "" &&
		(r.Location == "" || locationKey(r.Location) == locationKey(location))
}

// settledFrom is when a record of r's upload must have been made after to
// settle r (settledBy): when r's run last wrote it (lastWritten), or, for a
// completed upload's (Completed), when r was made (#2965): the upload was
// all stored by then.
func (r budgetReservation) settledFrom() time.Time {
	if !r.Completed.IsZero() {
		return r.Made
	}
	return r.lastWritten()
}

// storedUntil is how late r's run may have stored what r holds, as a
// reservation that takes it in counts it (BudgetHold.taken): when it left
// it, or, for one it holds, or stopped renewing, its expiry: a run that
// stops renewing may go on storing until then, and one that renews it after
// that writes its own again, with what it holds, which counts it.
func (r budgetReservation) storedUntil() time.Time {
	if !r.Left.IsZero() {
		return r.Left
	}
	return r.Expires
}

// settledBy is when the record of r's upload that counts what r holds was
// made (#3012), of records, the ledger's latest record of each upload
// (Manager.uploadRecords); zero for none. Only one that may be settled at
// now is (settleable), by a record of its upload (ofUpload). A record
// counts all of what its upload stored (settle), so one made after r's run
// left r counts what r holds, whichever run made it: an --ignore-budget
// resume's, which holds nothing to settle. Or, for a completed upload's
// (Completed), one made after r was made (#2965): the upload was all
// stored by then, as a resume that found it completed by a run that hadn't
// recorded it yet leaves r, so that run's record counts it, however late r
// was left (settledFrom). A record made before r's run last wrote r settles
// nothing, erring high: that run may have gone on storing, beside the run
// that recorded it.
//
// #3044 review, round 3: a record is taken as made as early as its time
// allows (recordTime.floor): by the store's clock, which r's times are by,
// less a minute, where the record gives it (StoreAt); by its host's, less a
// day, where it doesn't. A host whose clock runs ahead of the store's no
// longer settles a reservation written after its record.
func (r budgetReservation) settledBy(records uploadRecords, now time.Time) time.Time {
	if !r.settleable(now) {
		return time.Time{}
	}
	t := records.latestAt(r.Project, r.UploadID, r.Location) // at any location for one that names none
	if floor := t.floor(); floor.IsZero() || !floor.After(r.settledFrom()) {
		return time.Time{}
	}
	return t.at
}

// uploadRecords is, by project and upload id, and the location the record
// names, when the ledger m last read last records each upload: the latest
// record (recordTimeOf) of its entries that stand for a record
// (AccrualFromRecord, AccrualAdopted), which the gate settles the upload's
// reservations by (settledBy, #3012). A ledger that couldn't be read holds
// none, and settles nothing; nor does an entry that names no location (#3044
// review, round 3).
func (m *Manager) uploadRecords() uploadRecords {
	b := m.accrualBook()
	b.mu.Lock()
	defer b.mu.Unlock()
	records := uploadRecords{}
	for i := range b.view.Entries {
		e := &b.view.Entries[i]
		if e.UploadID == "" || e.Location == "" || (e.Origin != AccrualFromRecord && e.Origin != AccrualAdopted) {
			continue
		}
		k, loc := uploadKey{e.Project, e.UploadID}, locationKey(e.Location)
		if records[k] == nil {
			records[k] = map[string]recordTime{}
		}
		if t := recordTimeOf(e); t.floor().After(records[k][loc].floor()) {
			t.location = e.Location // #3044 review, round 6: as the entry spells it
			records[k][loc] = t
		}
	}
	return records
}

// UploadRecord is a record of an upload in the budget ledger, as a hold of
// the upload is settled by it (BudgetHold.Recorded, CountedByRecord,
// RecordedListed): its upload, by project, id and location, and when it
// was made (#3044 review, round 3). The zero UploadRecord is none: a hold
// settled with it settles no reservation but its own.
type UploadRecord struct {
	// Project, UploadID and Location are the upload's, as the record names
	// it; Location in UploadLocation's form.
	Project, UploadID, Location string
	at                          recordTime
}

// holdMoments orders, within this process, what each hold takes in and
// when each hold's run begins its record (#3044 review, round 4): each
// takes the next of it (takenIn.at, BudgetHold.Recording), so one taken in
// before the record began is ordered before it. A logical clock, as no wall
// clock is, and as a monotonic one isn't either where it ticks coarsely, as
// Windows' does, so two readings a few milliseconds apart are equal. It is
// the package's one counter, shared by every hold of the process; it holds
// no other state, and only ever grows.
var holdMoments atomic.Uint64

// Found reports whether r is a record, not the zero UploadRecord.
func (r UploadRecord) Found() bool { return !r.at.at.IsZero() }

// recorded is where r's entry records the upload is stored, as it spells
// it, a rooted location's slash after its bucket kept (#3044 review, round
// 6): what a reconcile of it lists. Location where r doesn't say.
func (r UploadRecord) recorded() string { return cmp.Or(r.at.location, r.Location) }

// UploadRecord is the latest record of project's upload uploadID at
// location, s3://bucket/prefix, in the ledger as m last read it (#3044
// review, round 3): the one that settles most (uploadRecords). None, the
// zero UploadRecord, where it holds no record of the upload in that
// project at that location, or location is "": one of the same id under
// another project, or at another location, counts none of this upload.
func (m *Manager) UploadRecord(project, uploadID, location string) UploadRecord {
	if uploadID == "" || location == "" {
		return UploadRecord{}
	}
	loc := locationKey(location)
	t := m.uploadRecords()[uploadKey{project, uploadID}][loc]
	if t.at.IsZero() {
		return UploadRecord{}
	}
	return UploadRecord{Project: project, UploadID: uploadID, Location: loc, at: t}
}

// keptUntil is how long what r holds stays counted, its run having
// stopped: a left one's until, a held one's Keep; zero for a held one that
// holds no stored data. A reservation that takes r in keeps it as long
// (inheriting).
func (r budgetReservation) keptUntil() time.Time {
	if !r.Left.IsZero() {
		return r.until()
	}
	return r.Keep
}

// keptFor is r, written at now holding stored data no record counts,
// kept for it LeftReservationTTL from now, or as long as it already was.
// One that holds none is r.
func (r budgetReservation) keptFor(now time.Time) budgetReservation {
	if !r.Stored.IsZero() {
		r.Keep = latest(r.Keep, now.Add(LeftReservationTTL))
	}
	return r
}

// datedBeyond is, when r is dated past what a gate writes at now, the
// store's time, the latest date a gate gives one like it, and zero when r
// isn't (#3002): a gate dates a running upload's expiry ReservationTTL
// ahead, and a left one's expiry, and any Keep, LeftReservationTTL ahead,
// each from the store's time, so one dated past that, by more than
// reservationDateSlack, is damaged, or written by hand, or by a writer
// whose clock is ahead. Such a one was counted until its date, however far
// ahead, and the refusal it caused didn't name it. #3058 review: clocked
// is whether the store has a clock of its own; one that hasn't gives a
// day's slack (unclockedDateSlack), its writers' clocks being their own.
func (r budgetReservation) datedBeyond(now time.Time, clocked bool) time.Time {
	slack := reservationDateSlack
	if !clocked {
		slack = unclockedDateSlack
	}
	kept := now.Add(LeftReservationTTL + slack)
	held := now.Add(ReservationTTL + slack)
	switch {
	case r.Keep.After(kept), !r.Left.IsZero() && r.Expires.After(kept):
		return kept
	case r.Left.IsZero() && r.Expires.After(held):
		return held
	}
	return time.Time{}
}

// validate reports why r can't be counted, its loads aside (countable): no
// id or holder, or an expiry not after it was made, or before it was left.
func (r budgetReservation) validate() error {
	switch {
	case r.ID == "":
		return errors.New("it has no id")
	case r.Holder == "":
		return errors.New("it names no holder")
	case r.Made.IsZero() || !r.Expires.After(r.Made):
		return fmt.Errorf("it expires at %s, not after it was made, at %s", r.Expires.UTC().Format(time.RFC3339), r.Made.UTC().Format(time.RFC3339))
	case !r.Left.IsZero() && r.Left.Before(r.Made):
		return fmt.Errorf("it was left at %s, before it was made, at %s", r.Left.UTC().Format(time.RFC3339), r.Made.UTC().Format(time.RFC3339))
	case r.VolumeBytes < 0:
		return fmt.Errorf("a negative volume: %d bytes", r.VolumeBytes) // #2947
	}
	return nil
}

// errSharedReservationID is why a reservation whose id is another's that
// the gate counts can't be counted (judgeReservations, GateReservations).
var errSharedReservationID = errors.New("its id is another reservation's too")

// judgeReservations is, of rs at now, the store's time, those the gate
// counts, each with its loads as the gate counts them (judged), and the
// notes the gate gives of them: a left reservation that expired, which
// counts no longer, and so of a held one that was kept for its stored data
// (Keep); one with no expiry that can be read, which is left out too; one
// dated past what a gate writes (datedBeyond, #3002), which is counted as
// read, erring high, and marked so (beyond), with the command that
// releases it; and, when cost is set, as when a cost budget applies, a
// reservation counted high, which only a cost budget counts high (#2947).
// Each is judged on its own: one neither live nor kept is left out,
// whatever it holds, and so is dropped by the write that follows. One whose run stopped renewing
// it, which is kept, is counted, and marked stopped (#2880 review, round
// 15). A kept one that can't be counted at all is an error naming it, with
// the command that removes it; and so is one whose id is that of another
// it counts, with the command that removes both (#2988 review, round 2),
// and the renewal that replaces both.
//
// #2880 review: one with no expiry this cargoship can read is taken as
// expired. Every release writes format 1's expiry as RFC 3339, so one
// without it is damaged, not a later release's, and nothing could tell
// when it lapses: counted, it blocked every gate for good.
//
// #3002: clocked is whether the store has a clock of its own, which sets
// the slack datedBeyond gives a reservation's dates.
//
// #3012: one a record of its upload settles, of records (settledBy), is
// left out too, with a note, and dropped by the write that follows.
func judgeReservations(rs []budgetReservation, now time.Time, cost, clocked bool, records uploadRecords) ([]budgetReservation, []string, error) {
	var live []budgetReservation
	var notes []string
	seen := map[string]bool{}
	for _, r := range rs {
		switch {
		case r.Expires.IsZero():
			notes = append(notes, fmt.Sprintf("%s has no expiry this cargoship can read, so it is taken as expired: "+
				"the budget gate doesn't count it, and this gate's write drops it", r.name()))
			continue
		case !r.kept(now):
			switch {
			case r.bad != nil:
			case !r.Left.IsZero():
				notes = append(notes, fmt.Sprintf("%s, left at %s by a run that stored data no record counts, expired at %s, "+
					"so the budget gate no longer counts it: what that run stored, if it is still in S3, is counted by no record",
					r.name(), r.Left.UTC().Format(time.RFC3339), r.until().UTC().Format(time.RFC3339)))
			case !r.Keep.IsZero():
				// #2880 review, round 15: kept for its data as a left one is,
				// and dropped as one is.
				notes = append(notes, fmt.Sprintf("%s, whose run stored data no record counts and stopped renewing it at %s, "+
					"was kept for that data until %s, so the budget gate no longer counts it: what that run stored, if it is "+
					"still in S3, is counted by no record", r.name(), r.Expires.UTC().Format(time.RFC3339), r.until().UTC().Format(time.RFC3339)))
			}
			continue
		}
		r.stopped = r.stoppedAt(now)
		if at := r.settledBy(records, now); !at.IsZero() && r.bad == nil {
			notes = append(notes, fmt.Sprintf("%s, whose run stopped writing it at %s, is settled: a record of the upload made "+
				"since counts what it holds (at %s), so the budget gate no longer counts it, and this gate's write drops it",
				r.name(), r.lastWritten().UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339)))
			continue
		}
		r, err := r.judged()
		if err == nil && seen[r.ID] {
			// #2988 review, round 2: its release removes its twin too.
			return nil, nil, fmt.Errorf("%s can't be counted: %w; it doesn't expire until %s, so the gate can't leave it "+
				"out. A run in flight that holds that id writes its own in place of every reservation with it at its next "+
				"renewal, within 5 minutes, and the gate goes on; if the gate still refuses then, `%s` removes every reservation "+
				"with that id, not only this one. Either way, what the others' runs stored, if anything, is then counted by "+
				"no record, so check `cargoship budget status --global` first, which shows the runs that made them, and "+
				"whether they left them holding data they stored: once they are gone, for each of their uploads: %s", r.name(),
				errSharedReservationID, r.until().UTC().Format(time.RFC3339), r.releaseCommand(),
				ReleasedWaysText("", "", "")) // #2993
		}
		if err != nil {
			// #2988: what the release costs, and what to look at first.
			// Round 2: by its id, it removes those with it that can't be
			// counted, and no other (Manager.ReleaseReservations).
			what := "it, and any other with its id that can't be counted either, keeping each that can be"
			if r.ID == "" {
				what = "it, and every other that can't be counted"
			}
			return nil, nil, fmt.Errorf("%s can't be counted: %w; it doesn't expire until %s, so the gate can't leave it out. "+
				"`%s` removes %s; but if its run stored data, a record then counts none of that, so check "+
				"`cargoship budget status` first, which shows the run that made it, and whether that run left it holding data "+
				"it stored: once it is released: %s", r.name(), err, r.until().UTC().Format(time.RFC3339), r.releaseCommand(),
				what, ReleasedWaysText(r.Project, r.Location, r.UploadID)) // #2993
		}
		seen[r.ID] = true
		// #3002: counted as read, erring high, and named, so it can be
		// released: dropped, it would count none of what its run stored.
		if r.beyond = r.datedBeyond(now, clocked); !r.beyond.IsZero() {
			notes = append(notes, DatedBeyondText(gateReservationOf(r)))
		}
		if r.high && cost {
			notes = append(notes, fmt.Sprintf("%s holds a load in a storage class this cargoship doesn't price, or without its prices, "+
				"so it is counted high: at the highest storage price and the longest minimum storage duration this cargoship knows", r.name()))
		}
		live = append(live, r)
	}
	return live, notes, nil
}

// judged is r with its loads as the gate counts them (countable), each
// projected from when it was stored: its own StoredSince, or, when that is
// later or unset, when r's data began to be stored (storedFrom), or when r
// was made, whichever is earliest (#2880 review). A reservation's run
// stores from the gate on, and a left one's data stays stored, so a
// projection from now left out what it has cost since, which erred low.
// An error says why r can't be counted at all: it can't be read or
// validated (bad), or a load of it can't be counted.
func (r budgetReservation) judged() (budgetReservation, error) {
	if r.bad != nil {
		return r, r.bad
	}
	from := earliest(r.storedFrom(), r.Made)
	r.counted = make([][]NewUpload, 0, len(r.Loads))
	for i, alts := range r.Loads {
		if len(alts) == 0 {
			return r, fmt.Errorf("its load %d is in no class", i)
		}
		us := make([]NewUpload, 0, len(alts))
		for _, u := range alts {
			n, high, err := u.countable(r.Made)
			if err != nil {
				return r, fmt.Errorf("its load %d in %s: %w", i, termsafe.Line(string(u.Class)), err)
			}
			n.StoredSince = earliest(n.StoredSince, from)
			us, r.high = append(us, n), r.high || high
		}
		r.counted = append(r.counted, us)
	}
	return r, nil
}

// reservedIn is, of reserved, those a budget counts: the global budget,
// every project's; a project's, its own.
func reservedIn(reserved []budgetReservation, project string, global bool) []budgetReservation {
	var in []budgetReservation
	for _, r := range reserved {
		if global || r.Project == project {
			in = append(in, r)
		}
	}
	return in
}

// reservationDoc is the reservations document.
type reservationDoc struct {
	Format       int                 `json:"format"`
	Reservations []budgetReservation `json:"reservations,omitempty"`
}

// reservationsDocError is the error for a reservations document, where, that
// can't be used: a newer format's, or else one matching ErrBudgetStoreCorrupt,
// which says what deleting it costs.
func reservationsDocError(where string, err error) error {
	return &reservationsError{where: where, err: err, kind: reservationsDoc}
}

// reservationEntryError is the error for a reservation in the document at
// where that can't be counted, err, which names it and the release that
// removes it (judgeReservations, #2988): it matches ErrBudgetStoreCorrupt,
// but says nothing of deleting the document.
func reservationEntryError(where string, err error) error {
	return &reservationsError{where: where, err: err, kind: reservationsEntry}
}

// reservationsIOError is the error of a gate's read of the reservations at
// where, or, with write, of its write of its own there, that failed, err
// (#2988 review, round 2): S3's or the file system's failure, or S3's
// refusal, which matches errAccrualAccessDenied. One that is already a
// reservationsError, as a document read that can't be used is, is err.
func reservationsIOError(where string, write bool, err error) error {
	if errors.As(err, new(*reservationsError)) {
		return err
	}
	kind := reservationsRead
	if write {
		kind = reservationsWrite
	}
	return &reservationsError{where: where, err: err, kind: kind}
}

// reservationsKind is what of the budget gate's reservations failed.
type reservationsKind int

const (
	// reservationsDoc is their document, which can't be used.
	reservationsDoc reservationsKind = iota
	// reservationsEntry is one reservation in it, which can't be counted.
	reservationsEntry
	// reservationsRead is their read, which failed.
	reservationsRead
	// reservationsWrite is a gate's write of its own, which failed.
	reservationsWrite
)

// reservationsError is an error of the budget gate's reservations, at
// where (#2988), of kind: their document can't be used, err says why, or
// one reservation in it can't be counted; or, round 2, their read failed,
// or a gate's write of its own did. A document or a reservation that can't
// be used matches ErrBudgetStoreCorrupt, as the gate refuses on it as on a
// store that can't be read, but for a newer format's document, which
// matches errAccrualNewerFormat; a read or a write that failed matches what
// err does. It is no error of the accrual ledger's, which a refusal says
// (BudgetUnenforceableError): it named the ledger corrupt, or one that
// can't be used, whose remedy, moving it aside, loses its records.
type reservationsError struct {
	where string
	err   error
	kind  reservationsKind
}

// Error names the reservations, and, for a document that can't be read,
// what deleting it costs.
func (e *reservationsError) Error() string {
	switch {
	case e.kind == reservationsRead:
		return "read the budget gate's reservations: " + e.err.Error()
	case e.kind == reservationsWrite:
		return "write the budget gate's reservation: " + e.err.Error()
	case e.kind == reservationsEntry || errors.Is(e.err, errAccrualNewerFormat):
		return "budget gate reservations " + e.where + ": " + e.err.Error()
	}
	return fmt.Sprintf("budget gate reservations %s: %v (cargoship will not overwrite it. It holds only the budget gate's "+
		"reservations, none of the accrual ledger's records: those of uploads in flight, and of those whose runs stopped "+
		"before a record counted what they stored. Once no budget-checked upload is running against the store, it can be "+
		"deleted, and the next gate starts it afresh; but what each of those stopped runs stored is then counted by no "+
		"record, until its upload is resumed, or, for one that completed, `%s` is a dry run of its record, which writes "+
		"nothing: check that it reports the upload `adopted`, and nothing you don't expect, and then the same command with "+
		"--apply records it (it can't record one that didn't complete, which it reports `no_final_manifest`: `cargoship "+
		"budget release --help` says how to tell which). So copy it aside first: it names those uploads)", e.where, e.err,
		ReconcileDryRunCommand("", "")) // #2993; #3067: what to check in the dry run first, as AdoptText says
}

// Is reports whether target is ErrBudgetStoreCorrupt, which e matches for
// a document, unless it is a newer format's, or a reservation, that can't
// be used.
func (e *reservationsError) Is(target error) bool {
	return target == ErrBudgetStoreCorrupt && (e.kind == reservationsDoc || e.kind == reservationsEntry) &&
		!errors.Is(e.err, errAccrualNewerFormat)
}

// Unwrap is why: a newer format's matches errAccrualNewerFormat.
func (e *reservationsError) Unwrap() error { return e.err }

// newerReservationsError is a reservations document of format, which a
// newer cargoship wrote. It matches errAccrualNewerFormat, as the gate
// refuses on it as on a newer ledger, but names the reservations (#2988).
type newerReservationsError struct{ format int }

func (e newerReservationsError) Error() string {
	return fmt.Sprintf("a newer cargoship wrote them: format %d, and this cargoship reads format %d", e.format, reservationFormat)
}

// Is reports whether target is errAccrualNewerFormat.
func (e newerReservationsError) Is(target error) bool { return target == errAccrualNewerFormat }

// decodeReservationDoc parses a reservations document, of format 1 to
// reservationFormat. A reservation that can't be read or validated is kept,
// as read, with why (budgetReservation.bad), for judgeReservations to
// judge: only a document that can't be read at all is an error.
func decodeReservationDoc(data []byte) (reservationDoc, error) {
	var probe struct {
		Format *int `json:"format"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return reservationDoc{}, err
	}
	switch {
	case probe.Format == nil || *probe.Format < 1:
		return reservationDoc{}, errors.New(`it has no "format"`)
	case *probe.Format > reservationFormat:
		return reservationDoc{}, newerReservationsError{format: *probe.Format}
	}
	var raw struct {
		Format       int               `json:"format"`
		Reservations []json.RawMessage `json:"reservations"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return reservationDoc{}, err
	}
	d := reservationDoc{Format: raw.Format}
	for _, entry := range raw.Reservations {
		d.Reservations = append(d.Reservations, decodeReservation(entry))
	}
	return d, nil
}

// decodeReservation is one reservation of a document, as read: one that
// can't be read or validated says why (bad), with what of its id, upload,
// expiry and Keep can be read, to name it by and to tell whether it
// expired.
func decodeReservation(entry json.RawMessage) budgetReservation {
	var r budgetReservation
	if err := json.Unmarshal(entry, &r); err != nil {
		var named struct {
			ID       string `json:"id"`
			UploadID string `json:"upload_id"`
			Expires  string `json:"expires"`
			Keep     string `json:"keep"`
		}
		_ = json.Unmarshal(entry, &named) // what of it can be read
		r = budgetReservation{ID: named.ID, UploadID: named.UploadID, bad: err}
		if t, terr := time.Parse(time.RFC3339Nano, named.Expires); terr == nil {
			r.Expires = t
		}
		if t, terr := time.Parse(time.RFC3339Nano, named.Keep); terr == nil {
			r.Keep = t
		}
	} else if err := r.validate(); err != nil {
		r.bad = err
	}
	r.raw = slices.Clone(entry)
	return r
}

// encodeReservationDoc renders d, its reservations sorted by id, so an
// unchanged document is the same bytes.
func encodeReservationDoc(d reservationDoc) ([]byte, error) {
	d.Format = reservationFormat
	d.Reservations = slices.Clone(d.Reservations)
	slices.SortStableFunc(d.Reservations, func(a, b budgetReservation) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	return json.MarshalIndent(d, "", "  ")
}

// reservationRead is one read of the reservations: what they are, the token
// to write them back against, and the store's time at the read (an S3
// response's Date), zero when the store doesn't give one.
type reservationRead struct {
	doc   reservationDoc
	token Token
	now   time.Time
}

// reservationStore keeps a budget store's reservations. A save is a
// compare-and-swap against the token of the read it was made from: it fails
// with ErrBudgetStoreConflict if the reservations changed since.
type reservationStore interface {
	loadReservations(ctx context.Context) (reservationRead, error)
	saveReservations(ctx context.Context, d reservationDoc, tok Token) error
	// where names the document, for an error.
	where() string
}

// reservationViewer is a reservationStore whose load may write: an S3
// store's creates its reservations when S3 denies their read, as it does
// for an object that doesn't exist to credentials whose s3:ListBucket
// doesn't cover it (#2880 review, round 6). viewReservations reads them
// without writing, for a command that only reads them.
type reservationViewer interface {
	viewReservations(ctx context.Context) (reservationRead, error)
}

// reservationStorer is a BudgetStore that keeps the gate's reservations.
type reservationStorer interface {
	reservationStore() reservationStore
}

// reservationStoreFor is store's reservations, or nil for a store that
// keeps none (a test's): its gate then reserves nothing.
func reservationStoreFor(store BudgetStore) reservationStore {
	if s, ok := store.(reservationStorer); ok {
		return s.reservationStore()
	}
	return nil
}

// newReservationID is a random id for a hold or a Manager.
func newReservationID() string {
	var b [12]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read doesn't fail (Go 1.24)
	return hex.EncodeToString(b[:])
}

// holderID is m's holder id, made the first time it is asked for.
func (m *Manager) holderID() string {
	m.holderOnce.Do(func() { m.holder = newReservationID() })
	return m.holder
}

// storeNow is the store's time as m's accrual book reckons it: the time a
// reservation is made and expires by where the store's read gave none.
func (m *Manager) storeNow() time.Time {
	b := m.accrualBook()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.storeNowLocked()
}

// ReserveWindowBudgets is the budget gate CheckWindowBudgets is, made a cap
// across processes (#2880), for one upload: ReserveUploads with one
// request, whose volume is its loads' bytes. uploadID is the upload's when
// the gate knows it, as a resume does.
func (m *Manager) ReserveWindowBudgets(projectID, uploadID string, loads ...[]NewUpload) (*BudgetHold, error) {
	holds, err := m.ReserveUploads(projectID, HoldRequest{UploadID: uploadID, Loads: loads})
	if len(holds) == 0 {
		return nil, err
	}
	return holds[0], err
}

// HoldRequest is one upload a gate reserves for (ReserveUploads): what
// names it, and its loads.
type HoldRequest struct {
	// UploadID is the upload's when the gate knows it, as a resume does:
	// a reservation another gate made for the same upload, by a run that
	// died or left it, is replaced, not counted, and what that run stored
	// is this hold's to count. "" for an upload the pipeline names
	// (BudgetHold.Name).
	UploadID string
	// Series names the runs the upload is one of that each store again
	// what an earlier one of them left, as a ghostship writer's cycles of
	// one watch path do. What a failed one stored stays in S3, an upload of
	// its own, so a reservation of the series that a run left is counted,
	// not replaced, and the gate extends it to LeftReservationTTL from now
	// (#2880 review, round 3). "" for none.
	Series string
	// Loads are the upload's: each in each class it can land in, as
	// CheckWindowBudgets takes them. A load with a StoredSince is data
	// stored before the gate (a resume's earlier runs'): the hold counts
	// it as stored from the start.
	Loads [][]NewUpload
	// VolumeBytes is the upload's size as a volume quota counts it
	// (#2947): its files' size before compression, with what a resume's
	// earlier runs stored, whether or not the gate could price them, so an
	// upload it couldn't price, with no loads to reserve for a cost budget,
	// is still reserved for the volume quotas. Zero for the bytes its loads
	// are priced on, each load at its largest class's, which errs high by
	// an archive's allowance. A negative size refuses.
	VolumeBytes int64
}

// volume is q's size as a volume quota counts it (VolumeBytes).
func (q HoldRequest) volume() int64 {
	if q.VolumeBytes > 0 {
		return q.VolumeBytes
	}
	var n int64
	for _, alts := range q.Loads {
		var most int64
		for _, u := range alts {
			most = max(most, u.Bytes)
		}
		n += most
	}
	return n
}

// volumeGB is what a volume quota counts r at, in GB, as the records count
// theirs (#2947): its upload's size (VolumeBytes), or, for one with none,
// as a gate before v0.57.0 wrote, the bytes its loads were priced on, each
// load at its largest class's, which errs high by an archive's allowance.
// Its loads' bytes are judged (countable) first, so none is negative.
func (r budgetReservation) volumeGB() float64 {
	if r.VolumeBytes > 0 {
		return float64(r.VolumeBytes) / (1 << 30)
	}
	var gb float64
	for _, alts := range r.Loads {
		var most int64
		for _, u := range alts {
			most = max(most, u.Bytes)
		}
		gb += float64(most) / (1 << 30)
	}
	return gb
}

// ReserveUploads is the budget gate CheckWindowBudgets is, made a cap
// across processes (#2880), and the volume quotas' CheckProjectVolumeQuota
// is too (#2947). It checks the loads of every request together for
// projectID, and their volume (HoldRequest.VolumeBytes), with the
// reservations other gates hold counted, each in each budget and quota
// whose scope it falls in, and, when they pass and a cost budget or a
// volume quota applies, reserves them: a reservation, and a hold on it, for
// each request, in the order given. The caller ends each hold
// (BudgetHold.End) as its upload's command returns; until then the holds
// renew their reservations, together. An earlier reservation of
// m's that its run holds, and that stored nothing as far as the store and
// this process know, is replaced, and so are the reservations of the
// uploads the requests name (HoldRequest.UploadID) that their runs left,
// or stopped renewing (#2880 review, round 15), or that m made. One
// another Manager holds for such an upload is counted until it expires
// (#2880 review, round 6): its run may still be storing. The left
// reservations of a request's series, and those whose runs stopped
// renewing them, are counted, and extended (HoldRequest.Series). A
// reservation that holds stored data no record counts is counted, and
// kept, as long as a left one would be, its run's renewals stopping
// (budgetReservation.Keep, round 15).
//
// It re-reads the store after it reads the reservations, so a run whose
// record it doesn't see still has its reservation counted: a run records,
// then releases. A store that keeps no reservations (a test's) is checked
// as CheckProjectVolumeQuota and CheckWindowBudgets check it, with no hold.
// With no cost budget or volume quota to check there is no hold either.
// Reservations that can't be read or written refuse, as a
// *BudgetUnenforceableError, as a ledger that can't be used does, for a
// volume quota too (#2947), which refused nothing for them before; so does
// a kept reservation that can't be counted at all. A gate that returns no
// holds after a write of its that may have landed ends what the store
// holds of that write (endLanded).
func (m *Manager) ReserveUploads(projectID string, reqs ...HoldRequest) (holds []*BudgetHold, err error) {
	var loads [][]NewUpload
	var volumeGB float64
	for _, q := range reqs {
		if q.VolumeBytes < 0 {
			return nil, fmt.Errorf("budget gate: an upload of a negative volume, %d bytes", q.VolumeBytes)
		}
		loads = append(loads, q.Loads...)
		volumeGB += float64(q.volume()) / (1 << 30)
	}
	// check is the gate's check, with reserved, the reservations of other
	// gates it counts: the volume quotas (#2947), then the cost budgets,
	// as the volume quota was checked first before.
	check := func(reserved []budgetReservation) error {
		if err := m.checkVolumeQuotas(projectID, reserved, volumeGB); err != nil {
			return err
		}
		return m.checkWindowBudgets(projectID, reserved, loads)
	}
	// unenforceable is the refusal of reservations that can't be used:
	// the volume quota's, when no cost budget applies (#2947).
	unenforceable := func(err error) error {
		return &BudgetUnenforceableError{Err: err, VolumeQuota: !m.WindowBudgetsApply(projectID)}
	}
	rs := reservationStoreFor(m.store)
	if rs == nil || len(reqs) == 0 || !m.reservationsApply(projectID) {
		return nil, check(nil)
	}
	ctx := m.storeContext()
	host, _ := os.Hostname()
	fresh := make([]budgetReservation, len(reqs))
	for i, q := range reqs {
		reserved := make([][]reservedUpload, 0, len(q.Loads))
		for _, alts := range q.Loads {
			rl := make([]reservedUpload, 0, len(alts))
			for _, u := range alts {
				rl = append(rl, reservedOf(u))
			}
			if len(rl) > 0 {
				reserved = append(reserved, rl)
			}
		}
		fresh[i] = budgetReservation{ID: newReservationID(), Holder: m.holderID(), Project: projectID, UploadID: q.UploadID,
			Series: q.Series, Host: host, Loads: reserved, VolumeBytes: q.volume()}
	}
	// #2880 review, round 11: the ids of the reservations of the writes
	// that failed but may have landed, as one whose answer was lost, its
	// retry answered as a conflict: should the gate then refuse or give up,
	// they are ended. Round 12: or return no holds and no error, as once
	// its budgets are removed: every return without holds.
	landed := map[string]bool{}
	defer func() {
		if holds == nil && len(landed) > 0 {
			m.endLanded(rs, ctx, landed)
		}
	}()
	ids := make(map[string]bool, len(fresh))
	for _, mine := range fresh {
		ids[mine.ID] = true
	}
	// #3044 review, round 5: what each of mine took in, at the attempts
	// whose writes may have landed (took), which a landed copy of it holds.
	earlier := make([][]takenIn, len(fresh))
	for attempt := 0; ; attempt++ {
		// #2880 review, round 7: each attempt's from fresh, so what one
		// took of a reservation it replaced isn't kept by the next, whose
		// read may not have it. One that landed is in that read, as mine,
		// and is replaced, its marks taken in (round 13). No writer drops
		// it while it holds stored data (Keep, round 15), so what it took
		// in from a left one, gone with its write, stays counted.
		mines := slices.Clone(fresh)
		r, err := rs.loadReservations(ctx)
		if err != nil {
			// The ledger's own error (budgets read from the mirror while S3
			// can't be reached, say), or a refusal without the reservations
			// counted, says more than this one.
			if cerr := check(nil); cerr != nil {
				return nil, cerr
			}
			// #2988: which names them. Round 2: every read that failed, not
			// only one of a document that can't be used, which a refusal
			// called the accrual ledger's.
			return nil, unenforceable(reservationsIOError(rs.where(), false, err))
		}
		// After the reservations: a run records, then releases, so a run
		// whose reservation this read missed has its record in the next.
		if err := m.Reload(); err != nil {
			return nil, fmt.Errorf("budget gate: re-read the budget store: %w", err)
		}
		if !m.reservationsApply(projectID) {
			return nil, check(nil) // removed since
		}
		now := r.now
		if now.IsZero() {
			now = m.storeNow()
		}
		// What each of mine replaces of its upload's, it counts as its own:
		// from when that was stored, how its run ended, and for how long it
		// is kept. So it does what a write of mine that landed holds, by its
		// id, as read (#2880 review, round 13): the gate's own, which it
		// neither judges nor counts.
		same := make([]budgetReservation, len(mines))
		// #3044 review, round 3: and, of those each takes in that hold
		// stored data, the latest their runs may have stored it until
		// (storedUntil), which a record older than that doesn't count
		// (BudgetHold.CountedByRecord). Round 4: and whether each run had
		// stopped writing it (over): left, or not live as read; and a
		// landed write of mine, what an earlier attempt took in, or the
		// data its run stored before this gate. Round 5: that write's is
		// over only where all an earlier attempt took in was (earlier): what
		// it took in of a run still writing, which its copy now holds, that
		// run goes on storing.
		took := make([][]takenIn, len(mines))
		take := func(i int, r budgetReservation, over bool) {
			same[i] = same[i].inheriting(r)
			if !r.storedFrom().IsZero() {
				took[i] = append(took[i], takenIn{until: r.storedUntil(), over: over, early: true})
			}
		}
		var others []budgetReservation
		for _, r := range r.doc.Reservations {
			if !ids[r.ID] {
				others = append(others, r)
				continue
			}
			for i, mine := range mines {
				if r.ID == mine.ID {
					take(i, r, !slices.ContainsFunc(earlier[i], func(t takenIn) bool { return !t.over }))
				}
			}
		}
		live, notes, err := judgeReservations(others, now, m.WindowBudgetsApply(projectID), !r.now.IsZero(),
			m.uploadRecords()) // #3012: the ledger just read
		if err != nil {
			// #2988: a refusal on the ledger, or without the reservations
			// counted, first, as for reservations that can't be read; so
			// this one's saying the ledger is fine is so.
			if cerr := check(nil); cerr != nil {
				return nil, cerr
			}
			return nil, unenforceable(reservationEntryError(rs.where(), err))
		}
		keep := slices.DeleteFunc(live, func(r budgetReservation) bool {
			replaced := false
			for i, mine := range mines {
				switch mine.replaces(r) {
				case replacedSame:
					take(i, r, !r.Left.IsZero() || !r.live(now))
					replaced = true
				case replacedHeld:
					// #2880 review, round 3: not one this process knows
					// stored data, whose mark the store missed.
					replaced = replaced || !m.storing.has(r.ID)
				}
			}
			return replaced
		})
		if err := check(keep); err != nil {
			return nil, err
		}
		for i, r := range keep {
			if slices.ContainsFunc(mines, func(mine budgetReservation) bool { return mine.keepsCounted(r) }) {
				keep[i] = r.extended(now.Add(LeftReservationTTL))
			}
		}
		for i := range mines {
			mines[i].Made, mines[i].Expires = now, now.Add(ReservationTTL)
			mines[i] = mines[i].inheriting(same[i])
			mines[i].Stored = earliest(mines[i].Stored, storedSince(reqs[i].Loads))
			mines[i] = mines[i].keptFor(now) // round 15
		}
		err = rs.saveReservations(ctx, reservationDoc{Reservations: append(keep, mines...)}, r.token)
		if err == nil {
			for _, mine := range mines {
				if !mine.Stored.IsZero() {
					m.storing.add(mine.ID)
				}
			}
			holds := newHoldGroup(rs, ctx, m.storeNow, m.logger.Warn, reservationRenewEvery, mines, notes, &m.storing)
			for i, h := range holds {
				h.g.mu.Lock()
				h.taken = took[i]
				h.g.mu.Unlock()
			}
			return holds, nil
		}
		if !deniedWrite(err) {
			for i, mine := range mines {
				landed[mine.ID] = true
				earlier[i] = append(earlier[i], took[i]...)
			}
		}
		if !errors.Is(err, ErrBudgetStoreConflict) || attempt+1 >= reservationAttempts || ctx.Err() != nil {
			// #2988 review, round 2: the ledger was read, and checked, above.
			return nil, unenforceable(reservationsIOError(rs.where(), true, err))
		}
		waitReservation(ctx, attempt)
	}
}

// reservationsApply reports whether the gate reserves for projectID: a
// cost budget applies, or a volume quota does (#2947).
func (m *Manager) reservationsApply(projectID string) bool {
	return m.WindowBudgetsApply(projectID) || m.VolumeQuotasApply(projectID)
}

// endLanded ends what the store holds of landed, the ids of the
// reservations of a gate's writes that failed but may have landed (#2880
// review, round 11), the gate having returned no holds after them: S3
// answers the SDK's retry of a PUT that landed, its answer lost, with 412.
// A reservation the store has is ended (round 12): one holding stored data
// no record counts, a run of its upload's, which it took in from a left
// reservation it replaced or its loads hold from before the gate, is left,
// lasting LeftReservationTTL from the store's time, so the data stays
// counted, erring high, and the rest are removed. One the store doesn't
// have was never written, and what its write would have replaced is still
// there: no writer drops one that holds stored data as a dead run's before
// it is left (Keep, round 15), however long the gate's attempts ran, or
// whatever another writer's clock says, short of LeftReservationTTL. One
// that went another way, released (`budget release`) or replaced by a
// resume of its upload, which counts what it held, errs high, if at all. A
// write that fails is warned of, and what the store holds then lapses as
// it does.
func (m *Manager) endLanded(rs reservationStore, ctx context.Context, landed map[string]bool) {
	g := &holdGroup{store: rs, ctx: ctx, now: m.storeNow}
	err := g.rewrite(nil, func(in []budgetReservation, now time.Time) []budgetReservation {
		var out []budgetReservation
		for _, r := range in {
			switch {
			case !landed[r.ID]:
				out = append(out, r)
			case !r.Stored.IsZero():
				// The gate's own, written by this process, so nothing of it
				// is another release's to keep (raw).
				r.raw = nil
				r.Left, r.Expires = now, now.Add(LeftReservationTTL)
				r.Keep = latest(r.Keep, r.Expires)
				out = append(out, r)
			}
		}
		return out
	}, nil)
	if err != nil {
		m.logger.Warn("budget gate: the reservations its failed write may have made couldn't be ended; they lapse as the store holds them",
			"error", err)
	}
}

// storedSince is the earliest StoredSince of loads: when data they hold,
// stored before the gate, was first stored; zero for none.
func storedSince(loads [][]NewUpload) time.Time {
	var t time.Time
	for _, alts := range loads {
		for _, u := range alts {
			t = earliest(t, u.StoredSince)
		}
	}
	return t
}

// replacement is how a gate's new reservation replaces another (replaces).
type replacement int

const (
	// replacedNot: it doesn't; the gate counts the other.
	replacedNot replacement = iota
	// replacedSame: the other holds for the same data, its upload's, which
	// the new one's run stores, or resumes storing, and its run left it or
	// was its Manager's: the new one counts what the other's run stored as
	// its own.
	replacedSame
	// replacedHeld: the other is an earlier one of its Manager's, which its
	// run holds and which stored nothing as far as the store says, as a
	// ghostship cycle's after one whose release failed. The gate replaces
	// it only when this process doesn't know it to be storing either
	// (storingHolds).
	replacedHeld
)

// replaces is how mine, a gate's new reservation, replaces r, as judged:
// one of its upload's that its run left, or stopped renewing (stopped,
// #2880 review, round 15), or that its holder's Manager made; or an
// earlier one of its holder's that its run still holds and that stored
// nothing as far as the store says. A held one that stored data is left to
// expire, erring high. So is a held one of its upload's that another
// Manager made (#2880 review, round 6): its run may still be storing, on
// another host, and was left uncounted until its next renewal. A resume
// soon after its run died counts both until the dead run's expires, within
// ReservationTTL, erring high; once it has, and is kept for the data it
// holds, the resume's next renewal replaces it (renew). One of mine's
// series that a run left isn't replaced (#2880 review, round 3): it holds
// for a failed cycle's own upload, which stays in S3 (keepsCounted).
func (mine budgetReservation) replaces(r budgetReservation) replacement {
	switch {
	case mine.UploadID != "" && r.UploadID == mine.UploadID && (!r.Left.IsZero() || r.stopped || r.Holder == mine.Holder):
		return replacedSame
	case r.Holder == mine.Holder && r.Left.IsZero() && r.Stored.IsZero():
		return replacedHeld
	}
	return replacedNot
}

// keepsCounted reports whether r, as judged, is a reservation of mine's
// series that a run left (#2880 review, round 3), or stopped renewing with
// data stored (stopped, round 15): a failed cycle's, or one whose run
// completed with no record counting it. What its run stored is still in
// S3, an upload of its own, which the series' later cycles don't store
// again under it and its writer can't delete, so the gate counts it and
// extends it (extended), erring high, for as long as the series runs.
func (mine budgetReservation) keepsCounted(r budgetReservation) bool {
	return mine.Series != "" && r.Series == mine.Series && (!r.Left.IsZero() || r.stopped)
}

// inheriting is r with what of other, a reservation of its upload that it
// replaces, its run's: when its data began to be stored, and how its run
// ended, completed with no record (Completed, Location), with no source
// to resume from (NoResume), or refused (Refused). Not StateRemoved
// (#2880 review, round 6): r's run resumes other's upload, from what S3
// holds of it, so that a resume can, and what r's own run's cleanup
// removes says whether one still can. And for how long what other holds is
// kept (keptUntil, #2880 review, round 15): r keeps it as long, should its
// own run stop.
func (r budgetReservation) inheriting(other budgetReservation) budgetReservation {
	r.Stored = earliest(r.Stored, other.storedFrom())
	r.Keep = latest(r.Keep, other.keptUntil())
	r.Completed = earliest(r.Completed, other.Completed)
	r.Location = cmp.Or(r.Location, other.Location)
	r.NoResume = r.NoResume || other.NoResume
	r.Refused = r.Refused || other.Refused
	return r
}

// extended is r counted until until, when that is later than it is: a
// left one expires then, and a held one, whose run stopped renewing it
// (stopped, #2880 review, round 15), is kept until then, its expiry, which
// says its run no longer renews it, as it was. One as read is written back
// as read, with that field changed, so a field a later release added
// stays.
func (r budgetReservation) extended(until time.Time) budgetReservation {
	field, at := "expires", &r.Expires
	if r.Left.IsZero() {
		field, at = "keep", &r.Keep
	}
	if !until.After(*at) {
		return r
	}
	*at = until
	if r.raw == nil {
		return r
	}
	var fields map[string]json.RawMessage
	v, err := json.Marshal(until)
	if err != nil || json.Unmarshal(r.raw, &fields) != nil {
		r.raw = nil
		return r
	}
	fields[field] = v
	if raw, err := json.Marshal(fields); err == nil {
		r.raw = raw
	} else {
		r.raw = nil
	}
	return r
}

// waitReservation backs off before attempt+1, as a merged save does, cut
// short when ctx ends.
func waitReservation(ctx context.Context, attempt int) {
	t := time.NewTimer(mergeSaveDelay(attempt))
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// storeContext is the context m's store makes its requests under: an S3
// store's, the one it was opened under, or context.Background().
func (m *Manager) storeContext() context.Context {
	if s, ok := m.store.(*s3Store); ok && s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// holdState is where a hold is in its lifecycle (#2880 review). A hold
// starts reserved, or storing when its upload holds data stored before the
// gate; it is storing once its run stored data (Stored), and settled once a
// record counts that data or none of it is left (Recorded, Cleared). It
// ends (End) released, unless it is storing: then its reservation is left.
type holdState int

const (
	// holdReserved: the gate let the upload through, and S3 holds nothing
	// of it, as far as is known.
	holdReserved holdState = iota
	// holdStoring: S3 holds data of the upload that no record counts.
	holdStoring
	// holdSettled: a record counts what the upload stored, or none of it
	// is left.
	holdSettled
)

// BudgetHold is a gate's reservation of what it let through for one upload
// (#2880), from ReserveUploads or ReserveWindowBudgets. It renews the
// reservation, with the others its gate made, until it ends (End). A nil
// hold, a gate that reserved nothing, ends as a no-op.
type BudgetHold struct {
	g *holdGroup
	// notes are what the gate said of the reservations it counted (Notes),
	// the same for each hold of a gate.
	notes []string
	// id, series and project are res's, which never change, read without
	// g.mu (#2880 review, round 10): a renewal writes res under it.
	id, series, project string

	// The rest is guarded by g.mu.
	res   budgetReservation
	state holdState
	ended bool
	// unanswered is set once h's run sent a write it never got an answer
	// to (SentUnanswered).
	unanswered bool
	// unsettledInStore is set once settle's write of h's reservation
	// failed (#2880 review, round 17): the store may then still hold it as
	// kept for stored data, which release's error says.
	unsettledInStore bool
	// endBy, when not zero, is when h's final writes must end by (EndBy,
	// #2991), unless the end of a record gave them longer: endAfter past
	// its group's recordEnd (#2989 review, round 3). recordEnded is set
	// once a record of h's upload ended (recordEndedLocked).
	endBy       time.Time
	endAfter    time.Duration
	recordEnded bool
	// settleBy is what of its upload's other reservations its record
	// settles once h is settled (settle, #3044 review).
	settleBy holdSettle
	// taken is the reservations h took in that held stored data, at its
	// gate, at a renewal, or at its own Name or Stored mark (#3044 review,
	// round 4): a record, or a listing, that may be older than what one
	// holds doesn't count it (settlesOwnLocked). ownStored is set once h's
	// run stored data (Stored).
	taken     []takenIn
	ownStored bool
	// uncounted is set once a record of h's upload didn't settle it
	// (Recorded, CountedByRecord): it holds what may have been stored after
	// that record (Uncounted, #3044 review, round 4).
	uncounted bool
	// apart is set, with apartRec, once the record of h's upload, complete,
	// that its run made or found didn't settle it, and isn't one of h's
	// upload in its project at its location: one under another project, at
	// another location, or none the run could read (RecordedApart, #3044
	// review, round 6).
	apart    bool
	apartRec UploadRecord
	// recordFrom is when h's run began its record of its upload, as
	// holdMoments orders it (Recording, #3044 review, round 5); zero before
	// it did.
	recordFrom uint64
	// waiting is how many of h's calls wait for a write of its group in
	// flight to end (holdGroup.lockWrites).
	waiting int
}

// holdGroup is the holds one gate made, which renew their reservations
// together, in one write, so they don't race each other's.
type holdGroup struct {
	store reservationStore
	// ctx is the store's context: the renewals and the releases run under
	// it, without its cancellation, each bounded by reservationCallBound.
	ctx context.Context
	// now is the store's time where a read gives none.
	now func() time.Time
	// logger warns of a renewal that failed.
	logger func(msg string, args ...any)
	// renewEvery is how often it renews; a test's may be shorter.
	renewEvery time.Duration
	// settling, when not nil, runs as a hold's settle has decided to write
	// its reservation, holding writing, just before it writes: a test's
	// runs the hold's End there (#2880 review, round 18). nil otherwise.
	settling func()
	// storing is its Manager's record of the holds that are storing.
	storing *storingHolds
	// writing orders g's writes (rewrite), each with what it tells g's
	// holds once it is written (#2880 review, round 6): a hold's Expires,
	// Keep and Left are the store's, as g last wrote them, not what a write that
	// failed would have made them. A hold's End and Unrecorded take it too
	// (#2880 review, round 10), and its settle (round 17), so they see the
	// state a write in flight leaves its hold in (renew); and its Release
	// (round 18). settle holds it through its own write (renewLocked).
	writing sync.Mutex

	mu      sync.Mutex
	holds   []*BudgetHold
	stopped bool
	stop    chan struct{}
	done    chan struct{}
	// inflight cuts the read or write in flight short (callContext, #2991);
	// nil while none is. final is the hold whose final write it is, which
	// that hold's EndBy deadline cuts short; marking is set while it is a
	// hold's Stored or Name mark, which no deadline cuts (EndBy). A write
	// that is neither, a renewal, is cut short for a hold that waits for it
	// past its deadline.
	inflight context.CancelCauseFunc
	final    *BudgetHold
	marking  bool
	// recordEnd is when a record of one of its holds' uploads last ended,
	// zero before one did: each hold's final writes are cut no sooner than
	// its endAfter past it (BudgetHold.endsAt, #2989 review, round 4).
	recordEnd time.Time
}

// storingHolds is the reservations of a Manager's holds that are storing,
// as this process knows it (#2880 review, round 3): a later gate of the
// Manager doesn't replace one as one that stored nothing (replacedHeld),
// even where the store says so, as when the write of its mark failed.
type storingHolds struct {
	mu  sync.Mutex
	ids map[string]bool
}

// add records that reservation id's hold is storing. A nil s does nothing.
func (s *storingHolds) add(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids == nil {
		s.ids = map[string]bool{}
	}
	s.ids[id] = true
}

// has reports whether reservation id's hold is known to be storing; false
// for a nil s.
func (s *storingHolds) has(id string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ids[id]
}

// newHoldGroup is the holds of res, a gate's reservations as it wrote them,
// renewing every renewEvery from now on. A reservation with data stored
// before the gate (Stored) starts storing. storing is the gate's Manager's
// record of its storing holds.
func newHoldGroup(store reservationStore, ctx context.Context, now func() time.Time, logger func(string, ...any),
	renewEvery time.Duration, res []budgetReservation, notes []string, storing *storingHolds) []*BudgetHold {
	g := &holdGroup{store: store, ctx: ctx, now: now, logger: logger, renewEvery: renewEvery, storing: storing}
	for _, r := range res {
		h := &BudgetHold{g: g, notes: notes, id: r.ID, series: r.Series, project: r.Project, res: r, state: holdReserved}
		if !r.Stored.IsZero() {
			h.state = holdStoring
		}
		g.holds = append(g.holds, h)
	}
	g.start()
	return slices.Clone(g.holds)
}

// start renews g's holds every renewEvery until each has ended.
func (g *holdGroup) start() {
	g.stop, g.done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(g.done)
		t := time.NewTicker(g.renewEvery)
		defer t.Stop()
		for {
			select {
			case <-g.stop:
				return
			case <-t.C:
				if err := g.renew(); err != nil {
					expires, until := g.expires(), g.countedUntil()
					g.logger("budget gate: this upload's reservation couldn't be renewed; other gates count it until it expires, "+
						"or, while it holds data stored that no record counts, until it is no longer kept for that data",
						"expires", expires.UTC().Format(time.RFC3339), "counted_until", until.UTC().Format(time.RFC3339), "error", err)
				}
			}
		}
	}()
}

// expires is when the first of g's held reservations lapses unless
// renewed.
func (g *holdGroup) expires() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	var t time.Time
	for _, h := range g.holds {
		if !h.ended {
			t = earliest(t, h.res.Expires)
		}
	}
	return t
}

// countedUntil is until when the first of g's held reservations is
// counted unless renewed: its expiry, or later, while it is kept for the
// stored data it holds (budgetReservation.until, #2880 review, round 15).
func (g *holdGroup) countedUntil() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	var t time.Time
	for _, h := range g.holds {
		if !h.ended {
			t = earliest(t, h.res.until())
		}
	}
	return t
}

// stopRenewing stops g's renewals once none of its holds is held, waiting
// for one in flight.
func (g *holdGroup) stopRenewing() {
	g.mu.Lock()
	for _, h := range g.holds {
		if !h.ended {
			g.mu.Unlock()
			return
		}
	}
	first := !g.stopped
	g.stopped = true
	g.mu.Unlock()
	if first {
		close(g.stop)
		<-g.done
	}
}

// Notes is what the gate said of the reservations it counted, for its
// output: a left reservation that expired, one with no expiry it could
// read, and one counted high. nil for a nil h.
func (h *BudgetHold) Notes() []string {
	if h == nil {
		return nil
	}
	return h.notes
}

// Expires is when h's reservation lapses unless renewed, as the store holds
// it: a renewal or a leave whose write failed leaves it as it was (#2880
// review, round 6). Zero for a nil h.
func (h *BudgetHold) Expires() time.Time {
	if h == nil {
		return time.Time{}
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.res.Expires
}

// CountedUntil is when other gates stop counting h's reservation, as the
// store holds it, should it not be written again: when it expires, or,
// while it holds data stored that no record counts, when it is no longer
// kept for that data, LeftReservationTTL after its last write (#2880
// review, round 15). Zero for a nil h.
func (h *BudgetHold) CountedUntil() time.Time {
	if h == nil {
		return time.Time{}
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.res.until()
}

// ID is h's reservation's own id, which `budget release` takes; "" for a
// nil h.
func (h *BudgetHold) ID() string {
	if h == nil {
		return ""
	}
	return h.id
}

// Gated is when h's gate let its run through, as the store's clock gave it
// (its reservation's Made): its run stores nothing before then, and the
// gate counts what it stores from then (#3011), so a record of the run
// books its storage from then (ClassUsage.StoredFrom). Not when the data
// its reservation holds for began to be stored (Stored), which a resume's,
// or one that replaced a left reservation, took in from an earlier run.
// Zero for a nil h.
func (h *BudgetHold) Gated() time.Time {
	if h == nil {
		return time.Time{}
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.res.Made
}

// StoredBefore is when the data h's reservation took in from before its
// run began to be stored, as the store's clock gave it: its Stored, where
// that is before h's gate (Made), as for a resume's, which inherits it from
// the reservation its interrupted run left, or takes it from the upload's
// state. h's gate counted that data from then, so a resume's record books
// what the interrupted runs stored from no later (#3011 review, round 2).
// Zero for none, or a nil h.
func (h *BudgetHold) StoredBefore() time.Time {
	if h == nil {
		return time.Time{}
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	if s := h.res.Stored; !s.IsZero() && s.Before(h.res.Made) {
		return s
	}
	return time.Time{}
}

// UploadID is the upload h's reservation names; "" for none, or a nil h.
func (h *BudgetHold) UploadID() string {
	if h == nil {
		return ""
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.res.UploadID
}

// Series is the series h's reservation is of (HoldRequest.Series); "" for
// none, or a nil h.
func (h *BudgetHold) Series() string {
	if h == nil {
		return ""
	}
	return h.series
}

// Name names h's reservation for uploadID, the upload the pipeline made,
// just before its run starts, and writes it at once, so a resume of the
// upload, should the run stop, replaces it; should the run die, the resume
// counts it until it expires, and then replaces it, once it is kept for
// data stored (#2880 review, round 15). A left reservation of the upload is replaced,
// and what its run stored is h's to count. "" and a nil h do nothing.
func (h *BudgetHold) Name(uploadID string) error {
	if h == nil || uploadID == "" {
		return nil
	}
	h.g.mu.Lock()
	if h.ended || h.res.UploadID == uploadID {
		h.g.mu.Unlock()
		return nil
	}
	h.res.UploadID = uploadID
	h.g.mu.Unlock()
	return h.g.mark(h)
}

// Stored marks that h's run stored data in S3 (the pipeline's result says
// so, pipeline.Result.StoredData): from now on h ends by leaving its
// reservation (End) unless a record counts that data (Recorded) or none of
// it is left (Cleared). Its data is taken as stored from when the gate let
// it through, which errs early. The mark is written at once (#2880 review,
// round 3), so a later gate, should h's run die or its End fail, doesn't
// take the reservation for one that stored nothing; a write that fails is
// the error, and h is storing all the same: this process counts it so, and
// its End leaves the reservation. A nil h, and a settled or ended one, do
// nothing.
func (h *BudgetHold) Stored() error {
	if h == nil {
		return nil
	}
	h.g.mu.Lock()
	if h.ended || h.state == holdSettled {
		h.g.mu.Unlock()
		return nil
	}
	was := h.state
	h.state, h.ownStored = holdStoring, true
	h.res.Stored = earliest(h.res.Stored, h.res.Made)
	h.g.mu.Unlock()
	h.g.storing.add(h.id)
	if was == holdStoring {
		return nil // its gate wrote it storing
	}
	if err := h.g.mark(h); err != nil {
		return fmt.Errorf("mark this upload's budget reservation as holding stored data (this process counts it so, and leaves "+
			"it as the command returns): %w", err)
	}
	return nil
}

// Unrecorded marks that h's run completed, having stored all of its
// upload, and that no record counts it: the record failed, retried (#2880
// review, round 3). h, storing, ends by leaving its reservation, marked
// completed, which no resume settles: `budget reconcile --adopt` records
// the upload, from location, s3://bucket/prefix, where it is stored, and
// `budget release` then removes the reservation. The mark is written at
// once; a write that fails is the error, and h is marked all the same. A
// nil h, and a settled or ended one, do nothing. So does one still
// reserved (#2880 review, round 7): its run stored nothing, and no run
// before it left data it counts (Stored), so it is released as it ends.
func (h *BudgetHold) Unrecorded(location string) error {
	if h == nil {
		return nil
	}
	h.lockAfterWrites()
	if !h.ended {
		h.recordEndedLocked() // #2989 review, round 3: the mark is tried, past EndBy's deadline
	}
	if h.ended || h.state != holdStoring {
		h.unlockAfterWrites()
		return nil
	}
	h.res.Stored = earliest(h.res.Stored, h.res.Made)
	h.res.Completed = earliest(h.res.Completed, h.g.now())
	h.res.Location = cmp.Or(location, h.res.Location)
	h.unlockAfterWrites()
	h.g.storing.add(h.id)
	if err := h.g.renewFor(h); err != nil {
		const what = "mark this upload's budget reservation as a completed upload's that no record counts"
		if errors.Is(err, errEndBound) {
			return h.cutShort(what, true, err)
		}
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// Unresumable marks that h's upload can't be resumed, should its run stop
// with data stored: its source is gone, as a migration's extracted files
// are without --keep-temp (#2880 review, round 3). location is where the
// upload is stored, s3://bucket/prefix: the ways on its reservation gives,
// once left, are to delete what it stored there and release it. The mark is
// written with the reservation's next write (Name, a renewal, End). A nil h
// does nothing.
func (h *BudgetHold) Unresumable(location string) {
	if h == nil {
		return
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	h.res.NoResume = true
	h.res.Location = cmp.Or(location, h.res.Location)
}

// Refused marks that a check refused h's upload's version, should its run
// have stored data (#2880 review, round 4): the version it builds on changed
// while it ran, or another upload took its version number. Its local resume
// state is marked refused, or removed, so no resume completes the upload,
// and the ways on its reservation gives, once left, are those of one that
// can't be resumed (Unresumable): delete what it stored under location,
// s3://bucket/prefix, and release it. The mark is written with the
// reservation's next write. A nil h does nothing.
func (h *BudgetHold) Refused(location string) {
	if h == nil {
		return
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	h.res.NoResume, h.res.Refused = true, true
	h.res.Location = cmp.Or(location, h.res.Location)
}

// ResumeStateRemoved marks that h's run failed and its failure's cleanup
// removed the upload's local resume state (#2880 review, round 6), as a fresh
// run's does (pipeline.Result.ResumeStateRemoved): no resume continues the
// upload, and S3 may still hold some of what the run sent. The ways on its
// reservation gives, once left, are to see what is stored
// (CheckUploadCommand), delete it if it isn't wanted, and then release it,
// never a resume. location is where the upload is stored,
// s3://bucket/prefix. The mark is written with the reservation's next
// write. A nil h does nothing.
func (h *BudgetHold) ResumeStateRemoved(location string) {
	if h == nil {
		return
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	h.res.StateRemoved = true
	h.res.Location = cmp.Or(location, h.res.Location)
}

// StateRemoved reports whether h's run's failure cleanup removed its
// upload's local resume state (ResumeStateRemoved); false for a nil h.
func (h *BudgetHold) StateRemoved() bool {
	if h == nil {
		return false
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.res.StateRemoved
}

// Completed reports whether h's run completed with no record counting it
// (Unrecorded); false for a nil h.
func (h *BudgetHold) Completed() bool {
	if h == nil {
		return false
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return !h.res.Completed.IsZero()
}

// Resumable reports whether h's upload can be resumed, as far as h knows
// (Unresumable, Refused, ResumeStateRemoved); true for a nil h.
func (h *BudgetHold) Resumable() bool {
	if h == nil {
		return true
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return !h.res.NoResume && !h.res.StateRemoved
}

// VersionRefused reports whether a check refused h's upload's version
// (Refused); false for a nil h.
func (h *BudgetHold) VersionRefused() bool {
	if h == nil {
		return false
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.res.Refused
}

// Location is where h's upload is stored, as its run gave it (Unrecorded,
// Unresumable, Refused); "" for none, or a nil h.
func (h *BudgetHold) Location() string {
	if h == nil {
		return ""
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.res.Location
}

// Project is the project h's gate checked; "" for none, or a nil h.
func (h *BudgetHold) Project() string {
	if h == nil {
		return ""
	}
	return h.project
}

// Recorded marks that rec, the record h's run made of its upload once it
// completed, counts what the upload stored: h then ends by releasing its
// reservation, which is written at once as one that holds no data no record
// counts (settle), and its release drops the upload's other reservations
// rec settles (holdSettle). It reports whether h is settled: not when h
// took in a reservation of the upload whose run may have stored since rec
// was made (#3044 review, round 3), which rec counts none of, so h is left
// as it is, holding it, erring high (Uncounted). #3044 review, round 4: one
// whose run had stopped writing it, left or no longer renewed, as h took it
// in, at its gate or after it but before h's run began rec (Recording, round
// 5), rec counts; one still held, by the store's clock (settlesOwnLocked). A
// nil h does nothing, and reports true.
func (h *BudgetHold) Recorded(rec UploadRecord) bool { return h.settle(settleRecorded, rec) }

// Recording marks that h's run begins its record of its upload now, which
// it then gives to Recorded (#3044 review, round 5): that record counts
// what h's renewals took in before now, in this process's order of them
// (holdMoments), of runs that had stopped writing it, and not what they
// take in after now. Only its first call marks h, which errs high for a
// run that records again. A nil h does nothing.
func (h *BudgetHold) Recording() {
	if h == nil {
		return
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	if h.recordFrom == 0 {
		h.recordFrom = holdMoments.Add(1)
	}
}

// CountedByRecord marks that rec, a record of h's upload another run made,
// counts what the upload stored, h's run having found it completed (#3044
// review, round 3), as Recorded does, and reports whether h is settled. Not
// when rec isn't a record of h's upload, in its project, at its location;
// nor when h's run stored data (Stored), or h took in, at its gate, a
// renewal or a mark, a reservation of the upload whose run may have stored
// since rec was made, by the store's clock, or rec's time isn't known: rec
// counts none of that, so h is left as it is, holding it, erring high
// (Uncounted). A nil h does nothing, and reports true.
func (h *BudgetHold) CountedByRecord(rec UploadRecord) bool { return h.settle(settleCounted, rec) }

// RecordedListed marks that rec, the record h's run made of what a listing
// found of h's upload in S3, counts it: h then ends by releasing its
// reservation, as after Recorded, unless its run sent a write S3 never
// answered as stored (SentUnanswered), which S3 may store after the listing
// (#2880 review, round 8): h is then left as it is. #3044 review, round 4:
// nor when h took in a reservation of the upload that its run may have
// stored under after the listing began: one taken in after its gate, which
// may be after the listing, or one still held as its gate took it in. A nil
// h does nothing.
func (h *BudgetHold) RecordedListed(rec UploadRecord) { h.settle(settleListed, rec) }

// Cleared marks that a listing found none of what h's upload stored left in
// S3: it was all deleted, so h ends by releasing its reservation, as after
// a record. Not when its run sent a write S3 never answered as stored
// (SentUnanswered), which S3 may store after the listing and the delete
// (#2880 review, round 8); nor when h took in a reservation of the upload
// whose run may have stored under it after the listing began, as
// RecordedListed (#3044 review, round 4): h is then left as it is. No
// record dates the listing, so it settles no other reservation of the
// upload. A nil h does nothing.
func (h *BudgetHold) Cleared() { h.settle(settleCleared, UploadRecord{}) }

// Uncounted reports whether a record of h's upload, its run's own or one it
// found, didn't settle h (Recorded, CountedByRecord), as h holds what a run
// of the upload may have stored after that record (#3044 review, round 4):
// h, storing, is then left as its command returns, at that record's
// location (Location), with the reconcile that counts what it holds and
// then `budget release` as the way on (RecountText, round 5), not a resume:
// the upload is complete, and its resume state gone. False for a nil h.
func (h *BudgetHold) Uncounted() bool {
	if h == nil {
		return false
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.uncounted
}

// RecordedApart reports whether the record that h's run made, or found, of
// its upload, complete, settled none of h, as no record of the upload in
// h's project at its location: one under another project, at another
// location, or none the run could read (the zero UploadRecord), and that
// record (#3044 review, round 6). Recorded, by a run whose record isn't
// one, settles h only where h took in nothing that run's record must
// count; CountedByRecord, never. Its end's way on is RecordApartText, not a
// resume, as the upload is complete. False for a nil h, and for one a
// record of its upload marked Uncounted.
func (h *BudgetHold) RecordedApart() (UploadRecord, bool) {
	if h == nil {
		return UploadRecord{}, false
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.apartRec, h.apart && !h.uncounted
}

// takenIn is a reservation of its upload that a hold took in, holding
// stored data, as a record, or a listing, of the upload is judged to count
// it by (settlesOwnLocked, #3044 review, round 4).
type takenIn struct {
	// until is the latest its run may have stored what it holds
	// (storedUntil), by the store's clock.
	until time.Time
	// over is set when its run had stopped writing it as it was taken in:
	// it was left, or no longer live as read, or it is a landed write of
	// the gate's own. What it holds was all stored by then: a run that
	// only stopped renewing, and goes on storing, writes its own again
	// with what it holds, which counts it.
	over bool
	// early is set for one taken in at the hold's gate, before its run
	// began, or at its own Name or Stored mark, which its run makes before
	// it records or lists its upload, once the run that stored it returns.
	// at is when this process took it in, as holdMoments orders it, for the
	// rest, a renewal's, which may be after either.
	early bool
	at    uint64
}

// settleKind is what settles a hold (settle).
type settleKind int

const (
	// settleRecorded: a record its run made of its completed upload
	// (Recorded).
	settleRecorded settleKind = iota
	// settleListed: a record its run made of what a listing found of its
	// upload (RecordedListed).
	settleListed
	// settleCounted: a record of its upload another run made
	// (CountedByRecord).
	settleCounted
	// settleCleared: a listing found none of its upload left (Cleared).
	settleCleared
)

// recordOfLocked reports whether rec is a record of h's upload (#3044
// review, round 3): of its id, in its project, at its location where h
// names one. The caller holds h.g.mu.
func (h *BudgetHold) recordOfLocked(rec UploadRecord) bool {
	return rec.Found() && h.res.UploadID != "" && rec.UploadID == h.res.UploadID && rec.Project == h.project &&
		(h.res.Location == "" || locationKey(h.res.Location) == rec.Location)
}

// settlesOwnLocked reports whether kind, with rec, settles h's own
// reservation (settle): rec counts, or the listing found gone, all of what
// it holds. Not, by a listing, when h's run sent a write S3 never answered
// (#2880 review, round 8). #3044 review, round 3: nor when h took in what
// another run of its upload may have stored since rec was made, or since
// the listing; and, for a record another run made, not when h's run stored
// data, which may be after it too. Round 4: each of what h took in is
// judged so, whatever took it in (counts). The caller holds h.g.mu.
func (h *BudgetHold) settlesOwnLocked(kind settleKind, rec UploadRecord) bool {
	switch kind {
	case settleListed, settleCleared:
		if h.unanswered {
			return false
		}
	case settleCounted:
		if !h.recordOfLocked(rec) || h.ownStored {
			return false
		}
	}
	return !slices.ContainsFunc(h.taken, func(t takenIn) bool { return !h.countsLocked(kind, rec, t) })
}

// countsLocked reports whether kind, with rec, counts what t, a reservation
// h took in, holds (#3044 review, round 4). Its run stored all it holds by
// then when it had stopped writing it as h took it in (over). h's run
// records its upload, or lists it, after its gate and its marks (early),
// and this process orders the rest (holdMoments), which no clock's step,
// skew or coarse tick moves. So its own record (Recorded), and its listing, count
// one taken in so early; that record, one a renewal took in before its run
// began it (Recording, #3044 review, round 5): not before the latest record
// this process made of the upload, which may be another run's, made after
// that renewal took in what h's own record doesn't count. A record dated after when t's run
// may have stored until (storedUntil), by the store's clock, as early as
// the record's time allows (recordTime.floor), counts it too: one another
// run made (CountedByRecord) is ordered only so. A listing has no such
// time: the record of one was made after it, so neither counts the rest.
// The caller holds h.g.mu.
func (h *BudgetHold) countsLocked(kind settleKind, rec UploadRecord, t takenIn) bool {
	if kind != settleCounted && t.over && t.early {
		return true
	}
	if (kind != settleRecorded && kind != settleCounted) || !h.recordOfLocked(rec) {
		return false
	}
	if kind == settleRecorded && t.over && h.recordFrom != 0 && t.at < h.recordFrom {
		return true
	}
	return rec.at.floor().After(t.until)
}

// settlesLocked is what rec, by kind, settles of the other reservations of
// h's upload (holdSettle, #3044 review, round 3): those a record of h's
// upload made when rec was settles (settledBy), at rec's location. None by
// a listing that found nothing left, nor by a record that isn't one of h's
// upload (recordOfLocked), or whose time or location isn't known. The
// caller holds h.g.mu.
func (h *BudgetHold) settlesLocked(kind settleKind, rec UploadRecord) holdSettle {
	if kind == settleCleared || !h.recordOfLocked(rec) {
		return holdSettle{}
	}
	return holdSettle{project: h.project, upload: rec.UploadID, location: rec.Location, floor: rec.at.floor()}
}

// settle marks h settled by kind, with rec, the record that counts its
// upload (Recorded, CountedByRecord, RecordedListed, Cleared), where that
// settles its own reservation (settlesOwnLocked), and reports whether h is
// settled, or ended. What else of its upload it settles, its release drops
// (settlesLocked).
//
// #2880 review, round 16: a hold that settles holds no stored data that no
// record counts, so its reservation, should it hold stored data or a Keep,
// is written at once without either (renew): should its process die before
// End, or End's release fail, it lapses at its expiry, as one that stored
// nothing does, and isn't kept, and counted beside the record, as one with
// data no record counts. Each place a hold settles counts, or found gone,
// all of what its upload stored: a resume's record counts the whole upload,
// its earlier runs' data that the hold took in included (#1438, #2199), and
// a listing lists the whole upload. A hold whose record failed doesn't
// settle (Unrecorded). A write that fails is warned of: the store then
// holds the reservation as it last wrote it, which release's error says.
//
// #2880 review, round 17: settle decides whether to write once no write of
// h's group is in flight (lockAfterWrites), so it sees what such a write
// leaves h holding: a renewal begun while h was reserved takes in a left
// reservation's stored data, and is written kept for it. It is called with
// neither of the group's locks held.
//
// #2880 review, round 18: and it holds writing from that decision until
// its write is done, and its outcome marked (unsettledInStore), so no End
// or Release, which take writing first too, ends h between the two: one
// that did was released, or failed to be, beside the store's kept copy,
// and the renewal then skipped h, ended, so wrote nothing and failed
// nothing.
func (h *BudgetHold) settle(kind settleKind, rec UploadRecord) bool {
	if h == nil {
		return true
	}
	h.g.lockWrites(h, false) // #2991: a final write, which h's EndBy bounds
	h.g.mu.Lock()
	if !h.ended {
		h.recordEndedLocked() // #2989 review, round 3: its write is tried, past EndBy's deadline
	}
	was := h.state
	if !h.ended && was != holdSettled {
		if h.settlesOwnLocked(kind, rec) {
			h.state, h.settleBy = holdSettled, h.settlesLocked(kind, rec)
		} else if kind == settleRecorded || kind == settleCounted {
			if h.recordOfLocked(rec) {
				// #3044 review, round 4. Round 5: at the record's location,
				// which its end's way on reconciles (RecountText). Round 6:
				// as the record's entry spells it, which, for a rooted one,
				// is the root the reconcile lists, as its key isn't.
				h.uncounted = true
				h.res.Location = rec.recorded()
			} else {
				// #3044 review, round 6: the upload is complete, and this is
				// no record of it in h's project at its location, so h's end
				// says so (RecordApartText), not to resume it.
				h.apart, h.apartRec = true, rec
			}
		}
	}
	settled := h.ended || h.state == holdSettled
	write := was != holdSettled && h.state == holdSettled &&
		(was == holdStoring || !h.res.Stored.IsZero() || !h.res.Keep.IsZero())
	h.g.mu.Unlock()
	if !write {
		h.g.unlockWrites()
		return settled
	}
	if h.g.settling != nil {
		h.g.settling()
	}
	err := h.g.renewLocked(nil) // h isn't ended: End and Release wait for writing
	h.g.mu.Lock()
	h.unsettledInStore = err != nil
	h.g.mu.Unlock()
	h.g.unlockWrites()
	if err != nil && h.g.logger != nil {
		h.g.logger("budget gate: this upload's reservation couldn't be marked as one a record counts; should its release fail "+
			"too, other gates may count it until \"counted_until\"", "counted_until", h.CountedUntil().UTC().Format(time.RFC3339),
			"error", err)
	}
	return true
}

// SentUnanswered marks that h's run sent a write of its upload that S3
// never answered as stored (#2880 review, round 8), as one whose answer was
// lost, or that timed out or was cancelled. S3 may store such a write after
// any listing of what the upload stored, so neither Cleared nor
// RecordedListed then releases h's reservation. Its run marks h storing
// (Stored) too, as S3 may hold data of it. A nil h does nothing.
func (h *BudgetHold) SentUnanswered() {
	if h == nil {
		return
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	h.unanswered = true
}

// Unanswered reports whether h's run sent a write S3 never answered as
// stored (SentUnanswered); false for a nil h.
func (h *BudgetHold) Unanswered() bool {
	if h == nil {
		return false
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	return h.unanswered
}

// End ends h as the command, or the cycle, that gated returns. A hold whose
// upload S3 holds nothing of, or whose data a record counts or is gone,
// releases its reservation. One that is storing, its run stopped, failed,
// or its record did, leaves it (#2880 review), erring high: it is no longer
// renewed, and lasts LeftReservationTTL, unless a gate for its upload, or
// of its series, replaces it or `budget release` removes it; End returns
// true. A leave whose write fails is the error, and the reservation then
// lapses as its last renewal holds it (Expires). A nil h, and an ended one,
// do nothing.
func (h *BudgetHold) End() (left bool, err error) {
	if h == nil {
		return false, nil
	}
	h.lockAfterWrites()
	ended, storing := h.ended, h.state == holdStoring
	h.ended = true
	h.unlockAfterWrites()
	if ended {
		return false, nil
	}
	h.g.stopRenewing()
	if !storing {
		return false, h.release()
	}
	return true, h.leave()
}

// Release removes h's reservation and ends h, whatever its upload stored:
// End releases it only once nothing is left uncounted. It is safe to call
// more than once, and on a nil h. When it fails, the reservation stays
// until it expires (Expires), and the error says so.
func (h *BudgetHold) Release() error {
	if h == nil {
		return nil
	}
	h.lockAfterWrites() // #2880 review, round 18: not while a settle writes
	ended := h.ended
	h.ended = true
	h.unlockAfterWrites()
	if ended {
		return nil
	}
	h.g.stopRenewing()
	return h.release()
}

// holdSettle is what a settled hold's record settles of the other
// reservations of its upload (#3044 review): its upload, by project, id and
// location, and the earliest its record may have been made, by the store's
// clock (recordTime.floor, round 3). Zero for a hold not settled, or one
// settled by a listing that found nothing left, or by no record of its
// upload whose time and location are known: it settles nothing but its own
// reservation.
type holdSettle struct {
	project, upload, location string
	floor                     time.Time
}

// settledLocked is what h's record settles (holdSettle). The caller holds
// h.g.mu.
func (h *BudgetHold) settledLocked() holdSettle {
	if h.state != holdSettled {
		return holdSettle{}
	}
	return h.settleBy
}

// settles reports whether, at now, the store's time, the settled hold's
// record s settles r, as settledBy does a ledger's (#3044 review): r is a
// reservation of its upload, at its location (ofUpload), that a record may
// settle (settleable), and the record was made after r's run last wrote it,
// or, for a completed upload's, after r was made (settledFrom), by the
// store's clock, as early as the record's time allows (round 3). A run that
// left one after the record may hold what it stored since, beside the run
// that recorded it.
func (s holdSettle) settles(r budgetReservation, now time.Time) bool {
	return !s.floor.IsZero() && r.settleable(now) && r.ofUpload(s.project, s.upload, s.location) && s.floor.After(r.settledFrom())
}

// release removes h's reservation, which h has ended. #3012: and, once a
// record counts h's upload, or a listing found none of it left (settled),
// each reservation of the upload that its record settles (settles), as h's
// settle's renewal drops them (renewLocked): what they hold is counted, or
// gone. One that turned so since that renewal, as a completed upload's
// that a resume left once h's run had recorded it (#2965), was kept, and
// counted beside the record, for 7 days.
func (h *BudgetHold) release() error {
	id := h.id
	h.g.mu.Lock()
	settled := h.settledLocked()
	h.g.mu.Unlock()
	err := h.g.rewrite(h, func(rs []budgetReservation, now time.Time) []budgetReservation {
		return slices.DeleteFunc(rs, func(r budgetReservation) bool { return r.ID == id || settled.settles(r, now) })
	}, nil)
	if errors.Is(err, errEndBound) {
		return h.cutShort("release this upload's budget reservation", false, err)
	}
	if err != nil {
		h.g.mu.Lock()
		unsettled, expires, until := h.state == holdSettled && h.unsettledInStore, h.res.Expires, h.res.until()
		h.g.mu.Unlock()
		if unsettled && until.After(expires) {
			// #2880 review, round 16: its settle's write failed too, so the
			// store may still hold it as kept for data no record counts;
			// only once settle tried that write (round 17).
			return fmt.Errorf("release this upload's budget reservation (a record counts what its run stored, but the store may "+
				"still hold the reservation as kept for that data, so other gates may count it until %s; `%s` removes it): %w",
				until.UTC().Format(time.RFC3339), ReleaseCommand(h.id), err)
		}
		return fmt.Errorf("release this upload's budget reservation (other gates count it until %s): %w",
			until.UTC().Format(time.RFC3339), err)
	}
	return nil
}

// leave leaves h's reservation, which h has ended: marked left at the
// store's time and expiring LeftReservationTTL after it (End). h takes the
// left one's expiry once it is written (#2880 review, round 6): until then
// the store holds it as a running upload's, which lapses ReservationTTL
// after its last renewal, and a leave that fails says so.
func (h *BudgetHold) leave() error {
	id := h.id
	var left budgetReservation
	err := h.g.rewrite(h, func(rs []budgetReservation, now time.Time) []budgetReservation {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		left = h.res
		// #2880 review, round 11: with what a write of h's that landed,
		// its answer lost, holds that h doesn't (renew).
		if i := slices.IndexFunc(rs, func(r budgetReservation) bool { return r.ID == id }); i >= 0 {
			left = left.inheriting(rs[i])
		}
		left.Left, left.Expires = now, now.Add(LeftReservationTTL)
		left.Keep = latest(left.Keep, left.Expires) // round 15
		left.Stored = earliest(left.Stored, left.Made)
		return append(slices.DeleteFunc(rs, func(r budgetReservation) bool { return r.ID == id }), left)
	}, func(landed bool) {
		if !landed {
			return
		}
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		h.res.Left, h.res.Expires, h.res.Keep, h.res.Stored = left.Left, left.Expires, left.Keep, left.Stored
	})
	if errors.Is(err, errEndBound) {
		return h.cutShort("leave this upload's budget reservation for its resume", true, err)
	}
	if err != nil {
		return fmt.Errorf("leave this upload's budget reservation for its resume (other gates count it until %s instead): %w",
			h.CountedUntil().UTC().Format(time.RFC3339), err)
	}
	return nil
}

// EndBy bounds h's final writes by deadline (#2991): the mark a record
// makes (Recorded, RecordedListed, Cleared) or its failure does
// (Unrecorded), and End's or Release's release or leave, with any renewal
// of h's group that one of them waits for. A write still in flight at
// deadline is cut short, and one begun after it is cut at once, so a run
// stopped by a signal, or whose cost record ran out of its bound, ends
// within the bound, where each write waited reservationCallBound for a
// store that didn't answer. A cut write errs high: End releases or leaves
// by what h knows, never by the cut, so a cut leave is never a release,
// and the store holds the reservation as it last wrote it, counted until
// CountedUntil, which the write's error says, with the `budget release`
// that removes it. Stored's and Name's marks aren't cut: a cut Stored would
// leave the store holding the reservation as one that stored nothing, which
// lapses at its expiry while S3 holds the run's data, erring low. The
// earliest deadline given stands.
//
// #2989 review, round 3: a record's end, as it marks h, gives the writes
// that follow it after from then, should the deadline leave them less: the
// mark, and the release or leave, share that bound. A record that ended
// near the deadline, or past it, had them cut at once, untried. Once one
// landed, so a cut settle left the store keeping the reservation for the
// data the record counts, counted twice for a week; once one ran out of
// its bound, so a cut Unrecorded left the store holding the reservation as
// a running upload's, which a later gate's refusal sends to a resume, not
// to `budget reconcile --adopt`. Each is tried for after, and still cut,
// erring high, should the store not answer within it. The longest after
// given stands, and a deadline given after a record's end doesn't take its
// bound back.
//
// #2989 review, round 4: a record's end gives that bound to every hold of
// h's group, one gate's, not only to its own: a create upload of several
// directories ends each directory's hold as its record ends, but those of
// the directories a signal kept from starting end as the run returns,
// after the last record, and their releases were cut untried past the
// deadline. The bound runs from the group's latest record's end. A nil h,
// and a zero deadline, do nothing.
func (h *BudgetHold) EndBy(deadline time.Time, after time.Duration) {
	if h == nil || deadline.IsZero() {
		return
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	h.endAfter = max(h.endAfter, after)
	if h.endBy.IsZero() || deadline.Before(h.endBy) {
		h.endBy = deadline
	}
	h.g.cutLocked()
	time.AfterFunc(time.Until(h.endsAt()), h.g.cut)
}

// recordEndedLocked marks that a record of h's upload ended, as it first
// marks h (settle, Unrecorded): the final writes of every hold of h's
// group are then cut no sooner than its endAfter from then (EndBy, #2989
// review, rounds 3 and 4). A mark of h again, as an upload's caller
// repeats its record's, doesn't move it. Its caller holds g.mu.
func (h *BudgetHold) recordEndedLocked() {
	if h.recordEnded {
		return
	}
	h.recordEnded = true
	h.g.recordEnd = time.Now()
	for _, o := range h.g.holds {
		if !o.endBy.IsZero() {
			time.AfterFunc(time.Until(o.endsAt()), h.g.cut)
		}
	}
}

// endsAt is when h's final writes are cut short (EndBy): its deadline, or
// endAfter past its group's latest record's end, whichever is later; zero
// for none. Its caller holds g.mu.
func (h *BudgetHold) endsAt() time.Time {
	if h.endBy.IsZero() || h.g.recordEnd.IsZero() {
		return h.endBy
	}
	return latest(h.endBy, h.g.recordEnd.Add(h.endAfter))
}

// due reports whether h's final writes are past when they are cut short
// (endsAt); its caller holds g.mu.
func (h *BudgetHold) due() bool {
	at := h.endsAt()
	return !at.IsZero() && !time.Now().Before(at)
}

// cutShort is err, the failure of what, a final write of h's reservation,
// when h's EndBy deadline cut it short (#2991). It says that the store may
// still hold the reservation as it last wrote it, never released, until
// when other gates count it, and that `budget release`, with the
// reservation's own id, removes it: by its upload's id, one the store still
// holds as a running upload's is kept. uncounted is set when h holds data
// stored that no record counts, which is to be counted or deleted first.
func (h *BudgetHold) cutShort(what string, uncounted bool, err error) error {
	then := "`" + ReleaseCommand(h.id) + "` removes it"
	if uncounted {
		then = "once what its run stored is counted, or deleted, " + then
	}
	return fmt.Errorf("%s was cut short, as the run ran out of time to end (after a stop signal, or a cost record that ran "+
		"out of its own): the store may still hold this upload's budget reservation as it last wrote it, never released, "+
		"and other gates count it until %s; %s: %w", what, h.CountedUntil().UTC().Format(time.RFC3339), then, err)
}

// renew writes the reservations of g's held holds again, each expiring
// ReservationTTL from the store's time, and drops the expired reservations
// of runs that held them. One another gate dropped as expired, a renewal
// that came too late, is put back: the upload is running, so a later gate
// must count it. A left reservation of a held hold's upload, which its run
// resumes, is replaced, and what it holds for is the hold's to count; so
// is a held one whose run stopped renewing it, kept for the data it holds
// (#2880 review, round 15), as a dead run's that a resume began beside is.
// A held hold's reservation that holds stored data, and isn't settled, is
// kept for it LeftReservationTTL from the store's time (Keep, round 15),
// so it lasts as long as a left one would, should its run die. A settled
// one's is written with neither stored data nor Keep (round 16): a record
// counts what it held, so it lapses at its expiry. The holds
// take their new expiry and Keep once they are written (#2880 review, round 6),
// and what they take in from a left one once the write may have landed
// (#2880 review, round 10): one the store refused leaves it there, counting
// what it holds, and the hold as it was.
//
// #2880 review, round 11: and what an attempt took in stays taken in, for
// the attempts after it and for the holds, as that attempt's write may
// have landed though it failed. So does what the store's copy of a hold's
// own reservation holds that the hold doesn't: only the hold writes its
// id, so that copy is a write of its that landed, whose answer was lost.
func (g *holdGroup) renew() error { return g.renewAs(nil, nil) }

// mark is renew for h's Stored or Name mark, which no hold's EndBy
// deadline cuts short (#2991).
func (g *holdGroup) mark(h *BudgetHold) error { return g.renewAs(nil, h) }

// renewFor is renew for h's final write, Unrecorded's mark, which h's EndBy
// deadline bounds (#2991).
func (g *holdGroup) renewFor(h *BudgetHold) error { return g.renewAs(h, nil) }

// renewAs is renew as a write for final, a hold whose final write it is,
// or for marked, a hold whose mark it is (lockWrites, renewLocked).
func (g *holdGroup) renewAs(final, marked *BudgetHold) error {
	g.lockWrites(final, marked != nil)
	defer g.unlockWrites()
	return g.renewLocked(marked)
}

// renewLocked is renew, its caller holding g.writing (#2880 review, round
// 18): settle, which writes a settled hold's reservation before an End or
// Release can end it. With every hold of g ended there is nothing to renew,
// and it reads nothing (#2991): a renewal that began as End ended the last
// of them waited on the store, and End's stopRenewing waits for it.
//
// #3044 review, round 3: what each hold takes in (taken) is marked with
// when it may have been stored until (storedUntil). Round 4: and as one
// whose run had stopped writing it, as all it takes in but its own copy is
// left or stopped (over); for marked, the hold whose Name or Stored mark it
// is, as taken in before its run records or lists its upload, which it
// does once the run that stored it returns, as at its gate (early); for
// the rest, as by a renewal, when this process took it in (holdMoments),
// which a record this process makes of the upload after that counts it by
// (settlesOwnLocked).
func (g *holdGroup) renewLocked(marked *BudgetHold) error {
	g.mu.Lock()
	held := slices.ContainsFunc(g.holds, func(h *BudgetHold) bool { return !h.ended })
	g.mu.Unlock()
	if !held {
		return nil
	}
	var renewed map[*BudgetHold]budgetReservation
	taken := map[*BudgetHold][]budgetReservation{}
	return g.rewriteLocked(func(rs []budgetReservation, now time.Time) []budgetReservation {
		g.mu.Lock()
		defer g.mu.Unlock()
		renewed = map[*BudgetHold]budgetReservation{}
		for _, h := range g.holds {
			if h.ended {
				continue
			}
			id, upload, res, settled := h.id, h.res.UploadID, h.res, h.settledLocked()
			rs = slices.DeleteFunc(rs, func(r budgetReservation) bool {
				if r.ID == id {
					if !res.inheriting(r).sameMarks(res) {
						taken[h] = takeIn(taken[h], r)
					}
					return true
				}
				if h.state == holdSettled {
					return settled.settles(r, now) // #3044 review
				}
				if upload == "" || r.UploadID != upload || (r.Left.IsZero() && !r.stoppedAt(now)) {
					return false
				}
				if t := r.storedFrom(); !t.IsZero() {
					taken[h] = takeIn(taken[h], r)
				}
				return true
			})
			for _, r := range taken[h] {
				res = res.inheriting(r)
			}
			res.Expires = now.Add(ReservationTTL)
			if h.state == holdSettled {
				res.Stored, res.Keep = time.Time{}, time.Time{} // round 16
			} else {
				res = res.keptFor(now)
			}
			renewed[h] = res
			rs = append(rs, res)
		}
		return rs
	}, func(landed bool) {
		at := holdMoments.Add(1) // after the read that found each over: #3044 review, round 4
		g.mu.Lock()
		defer g.mu.Unlock()
		for h, in := range taken {
			for _, r := range in {
				h.res = h.res.inheriting(r)
				if r.ID != h.id && !r.storedFrom().IsZero() {
					h.taken = append(h.taken, takenIn{until: r.storedUntil(), over: true, early: h == marked, at: at})
				}
			}
			if !h.res.Stored.IsZero() && h.state != holdSettled {
				h.state = holdStoring
				g.storing.add(h.id)
			}
		}
		// After what was taken in (round 16): a settled hold's Keep is the
		// none it was written with, not one its own copy held.
		if landed {
			for h, res := range renewed {
				h.res.Expires, h.res.Keep = res.Expires, res.Keep
			}
		}
	})
}

// takeIn is in with r, by its id: one already in it takes what r holds
// too.
func takeIn(in []budgetReservation, r budgetReservation) []budgetReservation {
	for i := range in {
		if in[i].ID == r.ID {
			in[i] = in[i].inheriting(r)
			return in
		}
	}
	return append(in, r)
}

// sameMarks reports whether r and other hold the same of what inheriting
// takes in: when data began to be stored, and how the run ended.
func (r budgetReservation) sameMarks(other budgetReservation) bool {
	return r.Stored.Equal(other.Stored) && r.Completed.Equal(other.Completed) && r.Location == other.Location &&
		r.NoResume == other.NoResume && r.Refused == other.Refused
}

// callContext is a context for one of g's reads or writes: g's, without its
// cancellation, bounded by reservationCallBound. Its caller holds g.writing.
// #2991: and cut short, with errEndBound as its cause, at the EndBy deadline
// of the hold whose final write it is, or of one that waits for it, a
// renewal (cut); at once, when that has passed.
func (g *holdGroup) callContext() (context.Context, context.CancelFunc) {
	bounded, cancel := context.WithTimeout(context.WithoutCancel(g.ctx), reservationCallBound)
	ctx, cut := context.WithCancelCause(bounded)
	g.mu.Lock()
	g.inflight = cut
	g.cutLocked()
	g.mu.Unlock()
	return ctx, func() {
		g.mu.Lock()
		g.inflight = nil
		g.mu.Unlock()
		cut(nil)
		cancel()
	}
}

// cut cuts the read or write of g's in flight short, when a hold's EndBy
// deadline calls for it (cutLocked).
func (g *holdGroup) cut() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cutLocked()
}

// cutLocked cuts the read or write of g's in flight short, with errEndBound,
// once the deadline of the hold whose final write it is has passed, or, for
// a renewal, that of a hold that waits for it: a hold's mark isn't cut
// (EndBy). Its caller holds g.mu.
func (g *holdGroup) cutLocked() {
	switch {
	case g.inflight == nil || g.marking:
	case g.final != nil:
		if g.final.due() {
			g.inflight(errEndBound)
		}
	case slices.ContainsFunc(g.holds, func(h *BudgetHold) bool { return h.waiting > 0 && h.due() }):
		g.inflight(errEndBound)
	}
}

// lockWrites takes g.writing for a write for final, the hold whose final
// write it is, which its EndBy deadline bounds (#2991), or, with mark, for
// a hold's mark, or else for a renewal: unlockWrites undoes it. While final
// waits for the write in flight, that write, a renewal's, is cut short
// once final's deadline has passed (cutLocked).
func (g *holdGroup) lockWrites(final *BudgetHold, mark bool) {
	if final != nil {
		g.mu.Lock()
		final.waiting++
		g.cutLocked()
		g.mu.Unlock()
	}
	g.writing.Lock()
	g.mu.Lock()
	if final != nil {
		final.waiting--
	}
	g.final, g.marking = final, mark
	g.mu.Unlock()
}

// unlockWrites undoes lockWrites.
func (g *holdGroup) unlockWrites() {
	g.mu.Lock()
	g.final, g.marking = nil, false
	g.mu.Unlock()
	g.writing.Unlock()
}

// rewrite writes the reservations as with makes them of the store's,
// without the expired ones of runs that held them that hold no stored data
// (Keep, #2880 review, round 15), against the read it made them from,
// again from a fresh read when another writer got in first. A left
// reservation that expired is left for a gate to drop, which says so
// (judgeReservations), and so is a held one kept for its stored data once
// that has passed, and one with no expiry it can read.
// Every reservation with doesn't change is written back as it was read.
// Once the store holds what with made, wrote, when not nil, tells g's
// holds, with landed true, before another of g's writes begins
// (holdGroup.writing); and so it does, with landed false, once a write
// that failed may have landed (#2880 review, round 10): any that the store
// didn't deny (deniedWrite), a conflict too (round 11), as S3 answers the
// SDK's retry of a PUT that landed, its answer lost, with 412. The rewrite
// then ends with landed false however it ends, as a read that fails after
// such a write does.
//
// final is the hold whose final write it is, which its EndBy deadline
// bounds (#2991), nil for none.
func (g *holdGroup) rewrite(final *BudgetHold, with func(rs []budgetReservation, now time.Time) []budgetReservation,
	wrote func(landed bool)) error {
	g.lockWrites(final, false)
	defer g.unlockWrites()
	return g.rewriteLocked(with, wrote)
}

// rewriteLocked is rewrite, its caller holding g.writing (renewLocked).
func (g *holdGroup) rewriteLocked(with func(rs []budgetReservation, now time.Time) []budgetReservation,
	wrote func(landed bool)) error {
	ctx, cancel := g.callContext()
	defer cancel()
	mayHave := false // a write of an attempt that failed may have landed
	failed := func(err error) error {
		if wrote != nil && mayHave {
			wrote(false)
		}
		if errors.Is(context.Cause(ctx), errEndBound) {
			return fmt.Errorf("%w: %w", errEndBound, err) // #2991
		}
		return err
	}
	for attempt := 0; ; attempt++ {
		r, err := g.store.loadReservations(ctx)
		if err != nil {
			return failed(fmt.Errorf("read %s: %w", g.store.where(), err))
		}
		now := r.now
		if now.IsZero() {
			now = g.now()
		}
		keep := slices.DeleteFunc(slices.Clone(r.doc.Reservations), func(res budgetReservation) bool {
			return !res.Expires.IsZero() && !res.live(now) && res.Left.IsZero() && res.Keep.IsZero()
		})
		keep = with(keep, now)
		held := slices.EqualFunc(keep, r.doc.Reservations, func(a, b budgetReservation) bool {
			return a.ID == b.ID && a.Expires.Equal(b.Expires) && a.Keep.Equal(b.Keep) && a.UploadID == b.UploadID && a.Left.Equal(b.Left) &&
				a.Stored.Equal(b.Stored) && a.VolumeBytes == b.VolumeBytes &&
				a.Completed.Equal(b.Completed) && a.Location == b.Location && a.NoResume == b.NoResume &&
				a.Refused == b.Refused && a.StateRemoved == b.StateRemoved
		})
		if !held { // else nothing to write: the store holds it
			err = g.store.saveReservations(ctx, reservationDoc{Reservations: keep}, r.token)
			mayHave = mayHave || (err != nil && !deniedWrite(err))
		}
		if err == nil {
			if wrote != nil {
				wrote(true)
			}
			return nil
		}
		if !errors.Is(err, ErrBudgetStoreConflict) || attempt+1 >= reservationAttempts || ctx.Err() != nil {
			return failed(fmt.Errorf("write %s: %w", g.store.where(), err))
		}
		waitReservation(ctx, attempt)
	}
}

// deniedWrite reports whether err, a write of the reservations', is the
// store denying it (errAccrualAccessDenied), so that nothing of it was
// written (#2880 review, round 10). Any other failure may have landed, as
// one whose answer was lost: a conflict too (round 11), which S3 answers
// the SDK's retry of a PUT that landed with.
func deniedWrite(err error) bool {
	return errors.Is(err, errAccrualAccessDenied)
}

// lockAfterWrites locks h's group once no write of it is in flight
// (holdGroup.writing), so h's state is what the last write left it in
// (renew). It waits as for h's final write (holdGroup.lockWrites, #2991):
// End's, Release's and Unrecorded's. unlockAfterWrites undoes it.
func (h *BudgetHold) lockAfterWrites() {
	h.g.lockWrites(h, false)
	h.g.mu.Lock()
}

// unlockAfterWrites undoes lockAfterWrites.
func (h *BudgetHold) unlockAfterWrites() {
	h.g.mu.Unlock()
	h.g.unlockWrites()
}

// ReleasedReservation is a reservation ReleaseReservations removed.
type ReleasedReservation struct {
	// ID is the reservation's, and UploadID its upload's ("" for none).
	ID, UploadID string
	// Project is the project it was checked against ("" for none), and
	// Host the host whose gate made it.
	Project, Host string
	// Made is when it was made, Left when its run left it (zero while a
	// run held it), and Expires when it would have expired.
	Made, Left, Expires time.Time
	// Countable is set on one a release kept because, though it has the
	// own id given, as one the release removed that can't be counted
	// does, it can be (#2988 review, round 2): a running upload's, it may
	// be, and a gate counts it as before.
	Countable bool
}

// ReleaseReservations removes, from the budget gate's reservations, those
// that id names (#2880 review): the reservation a run left when it stopped
// before a record counted what it stored, once that data is deleted or
// counted otherwise, or one that can't be counted. It returns them, and,
// as kept, those it names that it keeps. An id that is a reservation's own
// names those with that own id, and no other, though its upload's id be id
// too (#2988 review, round 2): of them, when one that is counted can't be,
// those that can't be, and it keeps each that can be (Countable), as a
// running upload's twin may be; otherwise every one, which no gate can
// tell apart. Naming a held one's own id removes it all the same, and
// other gates then leave that upload out until its next renewal puts it
// back. Any other id is an upload's: it names that upload's reservations,
// and keeps those a run still holds (round 7): live, and not left, as a
// running resume's is, which counts what the upload stored. A store that
// keeps no reservations has none to remove.
func (m *Manager) ReleaseReservations(id string) (released, kept []ReleasedReservation, err error) {
	if id == "" {
		return nil, nil, nil
	}
	return m.releaseWhere(func(rs []budgetReservation, now time.Time) func(budgetReservation) releaseChoice {
		own, refused := false, false
		for _, r := range rs {
			if r.ID == id {
				own = true
				// As judgeReservations refuses for it.
				_, err := r.judged()
				refused = refused || (err != nil && !r.Expires.IsZero() && r.kept(now))
			}
		}
		return func(r budgetReservation) releaseChoice {
			switch {
			case own && r.ID != id, !own && r.UploadID != id:
				return releaseNot
			case own && refused:
				if _, err := r.judged(); err != nil {
					return releaseGone
				}
				return releaseCountable
			case own:
				return releaseGone
			case r.Left.IsZero() && r.live(now):
				return releaseHeld
			}
			return releaseGone
		}
	})
}

// ReleaseUnreadableReservations removes, from the budget gate's
// reservations, each one that can't be counted at all (#2880 review): one
// that can't be read, or holds a load that can't be counted, whatever it
// is named by, or whether it is named at all. A gate refuses while one is
// counted (live, or kept), and one that names neither an id nor an upload
// can't be removed by ReleaseReservations.
func (m *Manager) ReleaseUnreadableReservations() ([]ReleasedReservation, error) {
	released, _, err := m.releaseWhere(func([]budgetReservation, time.Time) func(budgetReservation) releaseChoice {
		return func(r budgetReservation) releaseChoice {
			if _, err := r.judged(); err != nil {
				return releaseGone
			}
			return releaseNot
		}
	})
	return released, err
}

// releaseChoice is what a release does with a reservation it read.
type releaseChoice int

const (
	// releaseNot is one it doesn't name: kept, and not returned.
	releaseNot releaseChoice = iota
	// releaseGone is one it removes.
	releaseGone
	// releaseHeld is one of the upload it names that a run holds: kept.
	releaseHeld
	// releaseCountable is one with the own id it names that can be
	// counted, where another with that id can't be: kept.
	releaseCountable
)

// releaseWhere removes, from the budget gate's reservations, those that
// choose, given all of them as read and the store's time, says go. It
// returns those it removed, and those it named but kept.
func (m *Manager) releaseWhere(choose func(rs []budgetReservation, now time.Time) func(budgetReservation) releaseChoice) (
	released, kept []ReleasedReservation, err error) {
	rs := reservationStoreFor(m.store)
	if rs == nil {
		return nil, nil, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.storeContext()), reservationCallBound)
	defer cancel()
	for attempt := 0; ; attempt++ {
		r, err := rs.loadReservations(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", rs.where(), err)
		}
		now := r.now
		if now.IsZero() {
			now = m.storeNow()
		}
		choice := choose(r.doc.Reservations, now)
		var keep []budgetReservation
		released, kept = nil, nil
		for _, res := range r.doc.Reservations {
			c := choice(res)
			if c == releaseNot {
				keep = append(keep, res)
				continue
			}
			it := ReleasedReservation{ID: res.ID, UploadID: res.UploadID, Project: res.Project, Host: res.Host,
				Made: res.Made, Left: res.Left, Expires: res.Expires, Countable: c == releaseCountable}
			if c != releaseGone {
				keep = append(keep, res)
				kept = append(kept, it)
				continue
			}
			released = append(released, it)
		}
		if len(released) == 0 {
			return nil, kept, nil
		}
		err = rs.saveReservations(ctx, reservationDoc{Reservations: keep}, r.token)
		if err == nil {
			return released, kept, nil
		}
		if !errors.Is(err, ErrBudgetStoreConflict) || attempt+1 >= reservationAttempts || ctx.Err() != nil {
			return nil, nil, fmt.Errorf("write %s: %w", rs.where(), err)
		}
		waitReservation(ctx, attempt)
	}
}

// RemovedResumeState is an upload whose local resume state `cargoship
// resume clean` removes (MarkResumeStatesRemoved), as its state names it:
// its id; its project, when the state records the upload's settings
// (ProjectKnown); where the state says it is stored, in UploadLocation's
// form ("" not known, as for a state that can't be read); and when its
// first run started (zero not known).
type RemovedResumeState struct {
	UploadID     string
	Project      string
	ProjectKnown bool
	Location     string
	Started      time.Time
}

// marks reports whether s, a removed state, can be that of r, a
// reservation of its host's (MarkResumeStatesRemoved, #3046 review): of its
// upload, in its project when s records it, at its location when both name
// one, and made no earlier than ReservationTTL before s's first run
// started, the slack the gate gives a writer's clock: a reservation's time
// is the store's, and a state's its host's. A state that records no
// project, as one resumed with --project does (round 3), matches on its
// upload, host and location alone.
func (s RemovedResumeState) marks(r budgetReservation) bool {
	return r.UploadID != "" && r.UploadID == s.UploadID && (!s.ProjectKnown || r.Project == s.Project) &&
		(r.Location == "" || s.Location == "" || r.Location == s.Location) &&
		(s.Started.IsZero() || !r.Made.Before(s.Started.Add(-ReservationTTL)))
}

// ResumeStatesMarked is what MarkResumeStatesRemoved found of the states it
// was given (#3046 review, round 3).
type ResumeStatesMarked struct {
	// Marked is the reservations it marked, each a run on the host left.
	Marked []MarkedReservation
	// Held is the reservations of the states' uploads that a run on the
	// host holds, renewing them or having stopped (a run that crashed, or
	// can't reach the store), kept for what it stored. Each says to resume
	// its upload, and its run may still be storing, so its state is to be
	// kept: no reservation of its upload is marked.
	Held []MarkedReservation
}

// MarkedReservation is a reservation MarkResumeStatesRemoved marked, or
// found held (ResumeStatesMarked).
type MarkedReservation struct {
	// ID is the reservation's own; UploadID its upload's.
	ID, UploadID string
	// Stopped is set for a held one whose run stopped renewing it.
	Stopped bool
	// Until is when a held one stops being counted unless it is written
	// again: its expiry, or how long it is kept for what its run stored.
	Until time.Time
	// Location is set where the mark recorded the state's location.
	Location bool
	// host and made tell a marked one apart from a twin with its ids, and a
	// write of it, as a renewal makes, changes neither (#3046 review, round
	// 5): its run's, as twins are different runs'. made is zero for a held
	// one.
	host string
	made time.Time
	// location is the location the mark recorded, where it did (Location).
	location string
	// before is the reservations with its ids that were marked before it
	// was, as their own runs' cleanup marks them: their marks aren't its.
	before []budgetReservation
}

// is reports whether res is the reservation x marked (MarkedReservation.made).
func (x MarkedReservation) is(res budgetReservation) bool {
	return !x.made.IsZero() && res.bad == nil && res.ID == x.ID && res.UploadID == x.UploadID && res.Host == x.host &&
		res.Made.Equal(x.made)
}

// markedBefore reports whether res is one of the reservations with x's ids
// that were marked before x was (MarkedReservation.before).
func (x MarkedReservation) markedBefore(res budgetReservation) bool {
	return slices.ContainsFunc(x.before, func(b budgetReservation) bool { return b.Host == res.Host && b.Made.Equal(res.Made) })
}

// MarkedUploads is the upload ids of the reservations m marked, each once.
func (m ResumeStatesMarked) MarkedUploads() []string {
	var ids []string
	for _, r := range m.Marked {
		if !slices.Contains(ids, r.UploadID) {
			ids = append(ids, r.UploadID)
		}
	}
	return ids
}

// HeldUpload reports whether a reservation of upload id is held
// (ResumeStatesMarked.Held).
func (m ResumeStatesMarked) HeldUpload(id string) bool {
	return slices.ContainsFunc(m.Held, func(r MarkedReservation) bool { return r.UploadID == id })
}

// MarkResumeStatesRemoved marks, among the budget gate's reservations, those
// of uploads whose local resume states, states, `cargoship resume clean` on
// host removes (#3004) as reservations whose upload's resume state is gone
// (StateRemoved): their ways on are then to see what is stored, delete it,
// and release them, never a resume, which fails with no state to load.
//
// #3046 review: it marks only what can be told to be a removed state's,
// since a mark makes the ways on a delete, and another machine may still
// hold a state of the upload, which resumes it there:
//   - a reservation a run on host left, by host's own name: not one that
//     names no host, nor any when host is "". A machine is told apart by its
//     hostname, so machines that share one, as containers can, are taken
//     as one;
//   - of a state's upload (RemovedResumeState.marks): in its project, when
//     the state records it, at its location when both name one, and made no
//     earlier than ReservationTTL before its first run started;
//   - left (Left), not one whose run only stopped renewing it, which may
//     still be storing, nor one a run holds, which its next write puts back
//     as it holds it;
//   - one a resume could finish: not a completed upload's, nor one already
//     marked as no resume finishes (NoResume, StateRemoved).
//
// Round 3: a state whose upload has a reservation a run on host holds, or
// stopped renewing and is kept for what it stored (Held), is the caller's
// to keep: that reservation says to resume the upload, which a run that
// crashed is most often left to. None of its upload's reservations is
// marked then.
//
// The mark records the state's location where the reservation names none,
// so its ways on name the upload's own URL. Each is written back as read,
// with the mark, so a field a later release added stays. A store that
// keeps no reservations has none to mark, and a call with no host marks
// none.
func (m *Manager) MarkResumeStatesRemoved(host string, states ...RemovedResumeState) (ResumeStatesMarked, error) {
	rs := reservationStoreFor(m.store)
	if rs == nil || len(states) == 0 || host == "" {
		return ResumeStatesMarked{}, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.storeContext()), reservationCallBound)
	defer cancel()
	for attempt := 0; ; attempt++ {
		r, err := rs.loadReservations(ctx)
		if err != nil {
			return ResumeStatesMarked{}, fmt.Errorf("read %s: %w", rs.where(), err)
		}
		now := r.now
		if now.IsZero() {
			now = m.storeNow()
		}
		var out ResumeStatesMarked
		of := func(res budgetReservation) int {
			if res.bad != nil || res.Host != host || !res.Completed.IsZero() || res.NoResume || res.StateRemoved {
				return -1
			}
			return slices.IndexFunc(states, func(s RemovedResumeState) bool { return s.marks(res) })
		}
		for _, res := range r.doc.Reservations {
			if res.Left.IsZero() && res.kept(now) && of(res) >= 0 {
				out.Held = append(out.Held, MarkedReservation{ID: res.ID, UploadID: res.UploadID, Stopped: res.stoppedAt(now),
					Until: res.until()})
			}
		}
		keep := slices.Clone(r.doc.Reservations)
		for i, res := range keep {
			j := of(res)
			if j < 0 || res.Left.IsZero() || out.HeldUpload(res.UploadID) {
				continue
			}
			keep[i] = res.withField("state_removed", true)
			keep[i].StateRemoved = true
			mark := MarkedReservation{ID: res.ID, UploadID: res.UploadID, host: res.Host, made: res.Made}
			if res.Location == "" && states[j].Location != "" {
				keep[i] = keep[i].withField("location", states[j].Location)
				keep[i].Location = states[j].Location
				mark.Location, mark.location = true, states[j].Location
			}
			for _, o := range r.doc.Reservations {
				if o.bad == nil && o.ID == res.ID && o.UploadID == res.UploadID && o.StateRemoved {
					mark.before = append(mark.before, budgetReservation{Host: o.Host, Made: o.Made})
				}
			}
			out.Marked = append(out.Marked, mark)
		}
		if len(out.Marked) == 0 {
			return out, nil
		}
		err = rs.saveReservations(ctx, reservationDoc{Reservations: keep}, r.token)
		if err == nil {
			return out, nil
		}
		if !errors.Is(err, ErrBudgetStoreConflict) || attempt+1 >= reservationAttempts || ctx.Err() != nil {
			return ResumeStatesMarked{}, fmt.Errorf("write %s: %w", rs.where(), err)
		}
		waitReservation(ctx, attempt)
	}
}

// ErrMarkNotCleared is UnmarkResumeStatesRemoved's error of a mark it
// couldn't find to clear, while a reservation with its ids is still marked
// (#3046 review, round 5).
var ErrMarkNotCleared = errors.New("a mark on a budget reservation couldn't be found to clear")

// UnmarkResumeStatesRemoved clears the marks MarkResumeStatesRemoved made,
// marked, of the states `resume clean` couldn't remove after all (#3046
// review, round 3): their reservations say to resume their uploads again,
// which their states are there for. It clears the location a mark recorded
// too, if it is still that. A reservation since released, or whose mark
// was cleared otherwise, is left as it is. Each is written back as read,
// without the mark.
//
// Round 4: a mark is cleared only from the reservation it was made on, each
// once: the store can hold twins with one id, and one its own run's cleanup
// marked (BudgetHold.ResumeStateRemoved) was cleared with it, saying to
// resume an upload with no state. Round 5: that reservation is the one with
// its ids, its host, and when it was made, which tell twins apart, and
// which a write of it, as a renewal makes, doesn't change; one written
// since matched none, its mark stayed, and nothing said so. A mark with no
// such reservation, while one with its ids that wasn't marked before it is
// still marked, is left, and the error names it (ErrMarkNotCleared), so a
// false mark is never silent. Round 6: one whose reservation is gone, with
// no other's mark left over, has nothing to clear, and is no error.
func (m *Manager) UnmarkResumeStatesRemoved(marked ...MarkedReservation) error {
	rs := reservationStoreFor(m.store)
	if rs == nil || len(marked) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.storeContext()), reservationCallBound)
	defer cancel()
	for attempt := 0; ; attempt++ {
		r, err := rs.loadReservations(ctx)
		if err != nil {
			return fmt.Errorf("read %s: %w", rs.where(), err)
		}
		keep := slices.Clone(r.doc.Reservations)
		used := make([]bool, len(keep))
		changed := false
		var unfound []MarkedReservation
		for _, x := range marked {
			if x.made.IsZero() {
				continue
			}
			i := -1
			for k, res := range keep {
				if !used[k] && x.is(res) {
					i = k
					break
				}
			}
			if i < 0 {
				unfound = append(unfound, x)
				continue
			}
			used[i] = true
			res := keep[i]
			if !res.StateRemoved {
				continue
			}
			keep[i] = res.withoutField("state_removed")
			keep[i].StateRemoved = false
			if x.Location && res.Location == x.location {
				keep[i] = keep[i].withoutField("location")
				keep[i].Location = ""
			}
			changed = true
		}
		// Round 6: once the marks found are cleared, and past each
		// reservation another of marked was made on, which isn't one left
		// over: a twin it clears was found still marked, before it was.
		var lost []string
		for _, x := range unfound {
			for k, res := range keep {
				if used[k] || res.bad != nil || res.ID != x.ID || res.UploadID != x.UploadID || !res.StateRemoved ||
					x.markedBefore(res) || slices.ContainsFunc(marked, func(o MarkedReservation) bool { return o.is(res) }) {
					continue
				}
				lost = append(lost, fmt.Sprintf("reservation %s of upload %s, made at %s", termsafe.Line(res.ID),
					termsafe.Line(res.UploadID), res.Made.UTC().Format(time.RFC3339)))
				break
			}
		}
		if !changed {
			return lostMarks(lost)
		}
		err = rs.saveReservations(ctx, reservationDoc{Reservations: keep}, r.token)
		if err == nil {
			return lostMarks(lost)
		}
		if !errors.Is(err, ErrBudgetStoreConflict) || attempt+1 >= reservationAttempts || ctx.Err() != nil {
			return fmt.Errorf("write %s: %w", rs.where(), err)
		}
		waitReservation(ctx, attempt)
	}
}

// lostMarks is UnmarkResumeStatesRemoved's error of the reservations lost
// names, each still marked as having no resume state where the mark it
// clears isn't found (ErrMarkNotCleared); nil for none.
func lostMarks(lost []string) error {
	if len(lost) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s is still marked as having no resume state, but isn't the reservation the mark was made on, "+
		"which is gone, or was written again by another run in its place; so it says no resume can finish its upload, and "+
		"to delete what it stored and release it", ErrMarkNotCleared, strings.Join(lost, "; "))
}

// withoutField is r, as read, without its JSON field, so a write puts back
// what a later release added (withField).
func (r budgetReservation) withoutField(field string) budgetReservation {
	if r.raw == nil {
		return r
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(r.raw, &fields) != nil {
		r.raw = nil
		return r
	}
	delete(fields, field)
	raw, err := json.Marshal(fields)
	if err != nil {
		r.raw = nil
		return r
	}
	r.raw = raw
	return r
}

// withField is r, as read, with its JSON field set to v, so a write puts
// back what a later release added; one this process made, or whose raw
// can't be patched, is written from its fields, which the caller sets too.
func (r budgetReservation) withField(field string, v any) budgetReservation {
	if r.raw == nil {
		return r
	}
	var fields map[string]json.RawMessage
	value, err := json.Marshal(v)
	if err != nil || json.Unmarshal(r.raw, &fields) != nil {
		r.raw = nil
		return r
	}
	fields[field] = value
	raw, err := json.Marshal(fields)
	if err != nil {
		r.raw = nil
		return r
	}
	r.raw = raw
	return r
}

// GateReservations is the budget gate's reservations that projectID's cost
// budget and volume quota count, or, with global, the global budget's and
// volume ceiling's (#2947): those uploads in flight hold, those runs left
// with data no record counts (#2880 review), and those whose runs stopped
// renewing them, kept for such data (GateReservation.Stopped, round 15),
// oldest first. One that can't be counted at all is listed whatever its
// project, by what of it can be read, with why (Unreadable): every gate
// refuses while it is counted; so is one whose id is that of one before it
// that is counted (SharedID, #2988 review, round 2). A store that keeps no
// reservations has none. It writes nothing (reservationViewer).
func (m *Manager) GateReservations(projectID string, global bool) ([]GateReservation, error) {
	rs := reservationStoreFor(m.store)
	if rs == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(m.storeContext()), reservationCallBound)
	defer cancel()
	load := rs.loadReservations
	if v, ok := rs.(reservationViewer); ok {
		load = v.viewReservations // it only reads them
	}
	r, err := load(ctx)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", rs.where(), err)
	}
	now := r.now
	if now.IsZero() {
		now = m.storeNow()
	}
	var out []GateReservation
	seen := map[string]bool{} // as judgeReservations sees them
	records := m.uploadRecords()
	for _, res := range r.doc.Reservations {
		if res.Expires.IsZero() || !res.kept(now) {
			continue
		}
		res.stopped = res.stoppedAt(now)
		if res.bad == nil && !res.settledBy(records, now).IsZero() {
			continue // #3012: a record counts what it holds, and the gate doesn't
		}
		_, jerr := res.judged()
		shared := jerr == nil && seen[res.ID] // #2988 review, round 2
		if jerr == nil && !shared {
			seen[res.ID] = true
		}
		if jerr == nil && !shared && !global && res.Project != projectID {
			continue
		}
		if jerr == nil && !shared {
			res.beyond = res.datedBeyond(now, !r.now.IsZero()) // #3002
		}
		g := gateReservationOf(res)
		switch {
		case shared:
			g.Unreadable, g.SharedID = errSharedReservationID.Error(), true
		case jerr != nil:
			g.Unreadable, g.VolumeGB = jerr.Error(), 0 // its loads aren't judged
		}
		out = append(out, g)
	}
	slices.SortStableFunc(out, func(a, b GateReservation) int { return a.Made.Compare(b.Made) })
	return out, nil
}
