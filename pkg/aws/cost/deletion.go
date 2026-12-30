package cost

// A delete's closes (#1473, #1444 §1.3): `delete`, `dataset prune`,
// `scuttle`, `ghostship scuttle --purge-data`, and `balance --execute` for
// the chunks it vacated (rebalance.go), record what S3 confirmed they deleted
// of an upload as closes of the upload's accrual entries, dated at the
// store's clock (cmd/cargoship/cmd/deletion_accrual.go):
//   - a deletion S3 confirmed of every object of the upload under its
//     location closes each of the upload's open entries there whole, in any
//     class or project, whatever a reconcile measured of them: nothing of
//     the upload is left there;
//   - one that deleted only some (a prune, or a delete that failed part-way)
//     closes, in each class, what is open of the entry beyond what the
//     deletion says is still stored there, and the entry accrues on that.
//     Data S3 didn't confirm deleted is never closed.
//
// Deleting data before its class's minimum storage duration books the rest
// of the minimum at the deletion, at the entry's frozen rates (timeline).
//
// A partial deletion closes by content, not by time (#1913 review). An entry
// whose open size is measured, as a listing measures it, is closed down to
// what the deletion left, and not at all when it is already no more than
// that: a reconcile that listed what the deletion left already corrected it,
// or another deletion of the same objects already closed them (two prunes
// at once each report the objects deleted, since S3's DeleteObjects reports
// a key already gone as deleted). Closing what the deletion gives as deleted
// again would count it twice, booking its early deletion again. An entry a
// reconcile or a balance opened at or after the deletion is left too: the
// listing it was opened from saw what the deletion left. An entry on its raw size, which no
// listing or deletion has measured yet, is closed as the deletion gives.
//
// Entries are matched by the upload's ID only. An entry recorded under
// another location is another copy's, and is left, and then so is an entry
// that records no location, since which copy it stands for can't be told.
// A partial deletion closes only entries it can tell apart, dividing what it
// deleted and left by class and cohort (cohort.go): a balance's chunks are
// its entry's, the rest the upload's own. When two open entries of the
// upload are in one class and cohort, or its open entries are in more
// than one project, which of them stands for the data deleted can't be told,
// so none of them is closed. An entry left open errs high. A later `budget
// reconcile` corrects one with no location once it is matched to one
// location: one that holds its upload, or, named by a --location, the one
// the upload's other open entries are recorded under (#1926, #1969). Not the
// entries a partial deletion left as ambiguous, for sharing a cohort, or as
// mixed_projects: reconcile can't tell them apart either (shared_class,
// mixed_projects). While any of the upload's data is listed there they stay
// open, erring high, until a deletion of all of it closes them, or a
// reconcile finds none of it stored (gone).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
)

// AccrualDeletion is what S3 confirmed deleted of one upload under one
// location, for RecordDeletion.
type AccrualDeletion struct {
	// UploadID is the upload deleted. Its entries are matched by it.
	UploadID string `json:"upload_id"`
	// Location is the s3://bucket/prefix it was deleted under
	// (UploadLocation). An entry recorded under another location isn't
	// closed.
	Location string `json:"location"`
	// Reason is what deleted it: CloseDelete, ClosePrune, CloseScuttle or
	// CloseRebalance.
	Reason CloseReason `json:"reason"`
	// By names the writer that deleted it.
	By string `json:"by,omitempty"`
	// Whole is S3 confirming every one of the upload's objects under
	// Location deleted. Each of its open entries there is closed whole.
	Whole bool `json:"whole,omitempty"`
	// Classes is what a deletion that isn't whole confirmed deleted, and what
	// is still stored, by the storage class S3 lists the objects in
	// (STANDARD for none). A class it deleted nothing in is left out.
	//
	// It counts the upload's data objects only, as a reconcile's listing
	// does (ListedUpload.Data): not its final manifest, a partial manifest
	// (manifest.partial*) or a compaction's copy of a manifest
	// (*.pre-compact.bak), at the upload's root. A count with them in would
	// leave the entry open on objects its listing doesn't count.
	Classes map[string]DeletedClass `json:"classes,omitempty"`
	// Chunks is, for a deletion that isn't whole, the upload's data objects
	// named as `balance --execute` names the chunks it writes, in a class
	// Classes gives: each it deleted, and each still stored, as a subset of
	// what Classes counts. Those of a balance's cohort are closed against
	// its entry (AccrualEntry.Chunks), and the rest against the upload's
	// entry of its own data (cohort.go).
	Chunks []DeletedChunk `json:"chunks,omitempty"`
}

// DeletedChunk is a balance chunk a deletion deleted (Deleted), or left.
type DeletedChunk struct {
	ListedChunk
	Deleted bool `json:"deleted,omitempty"`
}

// DeletedClass is what a deletion confirmed deleted of an upload's data
// objects in one storage class, and what is still stored there, as a
// listing, or the deletion's own count of what it didn't delete, gives
// them.
type DeletedClass struct {
	DeletedBytes     int64 `json:"deleted_bytes"`
	DeletedObjects   int64 `json:"deleted_objects"`
	RemainingBytes   int64 `json:"remaining_bytes"`
	RemainingObjects int64 `json:"remaining_objects"`
	// Raw is the bytes being the data's raw bytes, not what S3 stores of
	// it: a resume's, of a class it recorded on its raw size, which nothing
	// measured (#2115 review). The close is then in raw bytes
	// (AccrualClose.Raw), and leaves its entry on the size it was on. A
	// listing's sizes can't be raw, so a deletion that gives Raw names no
	// balance chunks.
	Raw bool `json:"raw,omitempty"`
}

// DeletionCode says what a deletion did to an entry, or why it left it.
// The codes are stable.
type DeletionCode string

// What a deletion does to an entry of the upload (#1473).
const (
	// DeletionClosed closes the entry whole.
	DeletionClosed DeletionCode = "closed"
	// DeletionPartial closes what was deleted of the entry's class.
	DeletionPartial DeletionCode = "partial"
	// DeletionElsewhere leaves an entry recorded under another location.
	DeletionElsewhere DeletionCode = "elsewhere"
	// DeletionAmbiguous leaves, for a partial deletion, the entries of a class
	// two open entries of the upload are in; and, for any deletion, an entry
	// with no location when the upload is also recorded under another.
	DeletionAmbiguous DeletionCode = "ambiguous"
	// DeletionMixedProjects leaves, for a partial deletion, the upload's open
	// entries when they are in more than one project.
	DeletionMixedProjects DeletionCode = "mixed_projects"
	// DeletionBadLocation leaves an entry whose location isn't an
	// s3://bucket/prefix, which can't be compared.
	DeletionBadLocation DeletionCode = "bad_location"
	// DeletionMeasured leaves, for a partial deletion, an entry whose size
	// already holds the deletion: what is open of it is measured and no more
	// than what the deletion left (a reconcile listed it after, or another
	// deletion of the same objects closed them), or a reconcile opened it at
	// or after the deletion. Closing it again would count the deletion twice
	// (#1892 and #1913 reviews).
	DeletionMeasured DeletionCode = "measured"
)

// DeletionClose is a close a deletion wrote, or would write, to an entry.
type DeletionClose struct {
	Code     DeletionCode `json:"code"`
	Project  string       `json:"project"`
	UploadID string       `json:"upload_id"`
	Class    string       `json:"class"`
	EntryID  string       `json:"entry_id"`
	CloseID  string       `json:"close_id"`
	// DeletedBytes and DeletedObjects are what it closed: the entry's open
	// size for a whole close.
	DeletedBytes   int64 `json:"deleted_bytes"`
	DeletedObjects int64 `json:"deleted_objects"`
	// RemainingBytes and RemainingObjects are what a partial close leaves
	// stored.
	RemainingBytes   int64 `json:"remaining_bytes,omitempty"`
	RemainingObjects int64 `json:"remaining_objects,omitempty"`
	// EarlyDeletion is the rest of the class's minimum storage duration the
	// close books, if the data was deleted before it ended.
	EarlyDeletion pricelist.Amount `json:"early_deletion,omitzero"`

	// chargedAt is when the ledger dates EarlyDeletion: the close's time, or
	// its entry's start or where it accrues from, when either is later
	// (timeline). An entry dated by this host's clock can start after a
	// deletion the store's clock dates (#2122 review).
	chargedAt time.Time
}

// DeletionSkip is an open entry of the upload a deletion left open, and why.
type DeletionSkip struct {
	Code     DeletionCode `json:"code"`
	Project  string       `json:"project"`
	UploadID string       `json:"upload_id"`
	Location string       `json:"location,omitempty"`
	Class    string       `json:"class"`
	EntryID  string       `json:"entry_id"`
	Reason   string       `json:"reason"`
}

// DeletionReport is what RecordDeletion did.
type DeletionReport struct {
	// At is when the closes are dated: the store's time.
	At time.Time `json:"at"`
	// Closed is the closes, by class.
	Closed []DeletionClose `json:"closed"`
	// Skipped is the upload's open entries it left open.
	Skipped []DeletionSkip `json:"skipped"`
	// Untracked is the classes a partial deletion deleted data in that no
	// open entry of the upload under its location is in.
	Untracked []string `json:"untracked"`
	// Written is whether the closes were saved.
	Written bool `json:"written"`
}

// validate returns d's location in UploadLocation's form and its classes
// by the name S3 lists them by, or why d can't be recorded.
func (d AccrualDeletion) validate() (string, map[string]DeletedClass, error) {
	if d.UploadID == "" {
		return "", nil, errors.New("record a deletion: no upload ID")
	}
	loc, err := canonicalLocation(d.Location)
	switch {
	case err != nil:
		return "", nil, fmt.Errorf("record the deletion of upload %q: %w", d.UploadID, err)
	case loc == "":
		return "", nil, fmt.Errorf("record the deletion of upload %q: no location", d.UploadID)
	}
	switch d.Reason {
	case CloseDelete, ClosePrune, CloseScuttle, CloseRebalance:
	default:
		return "", nil, fmt.Errorf("record the deletion of upload %q: %q isn't a reason a deletion closes for", d.UploadID, d.Reason)
	}
	switch {
	case d.Whole && len(d.Classes) > 0:
		return "", nil, fmt.Errorf("record the deletion of upload %q: a whole deletion gives no classes", d.UploadID)
	case !d.Whole && len(d.Classes) == 0:
		return "", nil, fmt.Errorf("record the deletion of upload %q: it deleted nothing", d.UploadID)
	}
	classes := make(map[string]DeletedClass, len(d.Classes))
	for name, c := range d.Classes {
		class := normClass(name)
		switch _, dup := classes[class]; {
		case dup:
			return "", nil, fmt.Errorf("record the deletion of upload %q: class %s is given twice", d.UploadID, class)
		case c.DeletedBytes < 0 || c.DeletedObjects < 0 || c.RemainingBytes < 0 || c.RemainingObjects < 0:
			return "", nil, fmt.Errorf("record the deletion of upload %q: class %s has a negative size", d.UploadID, class)
		case c.DeletedBytes <= 0 && c.DeletedObjects <= 0:
			return "", nil, fmt.Errorf("record the deletion of upload %q: class %s: nothing deleted", d.UploadID, class)
		case c.Raw && len(d.Chunks) > 0:
			return "", nil, fmt.Errorf("record the deletion of upload %q: class %s: a deletion in raw bytes names no balance chunks", d.UploadID, class)
		}
		classes[class] = c
	}
	if d.Whole && len(d.Chunks) > 0 {
		return "", nil, fmt.Errorf("record the deletion of upload %q: a whole deletion gives no chunks", d.UploadID)
	}
	if why := d.chunksWithin(classes); why != "" {
		return "", nil, fmt.Errorf("record the deletion of upload %q: %s", d.UploadID, why)
	}
	return loc, classes, nil
}

// chunksWithin reports why d's chunks aren't a subset of classes, what it
// deleted and left by class, or "".
func (d AccrualDeletion) chunksWithin(classes map[string]DeletedClass) string {
	deleted, left := map[string]ListedClass{}, map[string]ListedClass{}
	var gone, kept []ListedChunk
	for _, c := range d.Chunks {
		class := normClass(c.Class)
		if _, ok := classes[class]; !ok {
			return fmt.Sprintf("balance chunk %d is in %s, which the deletion gives nothing of", c.ID, class)
		}
		lc := c.ListedChunk
		lc.Class = class
		if c.Deleted {
			gone = append(gone, lc)
		} else {
			kept = append(kept, lc)
		}
	}
	for class, c := range classes {
		deleted[class] = ListedClass{Bytes: c.DeletedBytes, Objects: c.DeletedObjects}
		left[class] = ListedClass{Bytes: c.RemainingBytes, Objects: c.RemainingObjects}
	}
	if why := chunksWithin(deleted, gone); why != "" {
		return "of what it deleted, " + why
	}
	if why := chunksWithin(left, kept); why != "" {
		return "of what it left, " + why
	}
	return ""
}

// deletionID is the id of a close a deletion writes: a hash of what it
// closes and when, so a re-plan of the same deletion writes the same id.
func deletionID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{"deletion"}, parts...), "\x00")))
	return hex.EncodeToString(sum[:16])
}

// openedSince reports whether a reconcile or a balance opened e at or after
// at, from a listing made then: when it was opened (recordedAt), which for
// an adoption dated from its earliest object's LastModified is after its
// Start (#3011 review, round 2), and so for one dated from its first
// sighting, a move dated before its snapshot, and an --attribute entry
// (#3065), which a reconcile opens from its listing too. A re-attribute's
// continuation was opened as the entry it continues was (listedFrom), and
// keeps its record (continuation), so a deletion dated before that listing
// leaves it as it leaves the entry (#3088 review, round 6).
func (e *AccrualEntry) openedSince(at time.Time, byID map[string]*AccrualEntry) bool {
	_, listed := e.listedFrom(byID)
	return listed && !e.recordedAt().Before(at)
}

// listedFrom is the entry a reconcile's or a balance's listing opened that
// e stands for, following a re-attribute's continuation (Hand.Entry) through
// byID, the ledger's entries by id, to the entry it continues, and so on
// (#3088 review, round 6); and whether there is one. It is nil and true
// where a link isn't in byID, as when settlement dropped the entry a
// continuation continues: e is then taken to be opened by a listing, which
// errs high, since a deletion dated before its record is left for a
// reconcile to measure rather than closing what a listing may have seen.
func (e *AccrualEntry) listedFrom(byID map[string]*AccrualEntry) (*AccrualEntry, bool) {
	seen := map[string]bool{}
	for {
		switch {
		case e.openedByAListing() || e.Origin == AccrualRebalanced:
			return e, true
		case e.Origin != AccrualByHand || e.Hand.Op != HandReattribute || seen[e.ID]:
			return nil, false // seen: a cycle, which no save writes
		}
		seen[e.ID] = true
		x, ok := byID[e.Hand.Entry]
		if !ok {
			return nil, true
		}
		e = x
	}
}

// ledgerEntriesByID is l's entries by id, the first of each (live).
func ledgerEntriesByID(l *AccrualLedger) map[string]*AccrualEntry {
	byID := make(map[string]*AccrualEntry, len(l.Entries))
	for i := range l.Entries {
		if _, ok := byID[l.Entries[i].ID]; !ok {
			byID[l.Entries[i].ID] = &l.Entries[i]
		}
	}
	return byID
}

// openedBy says what opened e, for a deletion's skip (openedSince): a
// reconcile or a balance, a reconcile's --attribute (#3065), or, for a
// re-attribute's continuation, what opened the entry it continues (#3088
// review, round 6).
func openedBy(e *AccrualEntry, byID map[string]*AccrualEntry) string {
	by := func(x *AccrualEntry) string {
		if x.Origin == AccrualByHand {
			return "a reconcile's --attribute"
		}
		return "a " + string(x.Origin)
	}
	x, _ := e.listedFrom(byID)
	switch x {
	case e:
		return by(e) + " opened it"
	case nil:
		return "it continues an entry settlement has dropped, taken to be opened by a listing"
	}
	return "it continues an entry " + by(x) + " opened, and was opened"
}

// deletedOf is what a partial deletion that says c of e's class closes of
// e, as it is open: for an entry measured as a listing measures it, what is
// open of it beyond what c leaves, in each dimension, with what c leaves no
// more than what is open; for one on its raw size, which nothing has measured
// yet, c as given. none is true when nothing of e is beyond what c leaves:
// a reconcile or another deletion already closed it (#1913 review). A
// deletion in raw bytes (Raw) is c as given too: its sizes can't be compared
// with what is open of a measured entry, so its close takes its share
// (AccrualClose.split).
func (e *AccrualEntry) deletedOf(c DeletedClass) (d DeletedClass, none bool) {
	if !e.measured() || c.Raw {
		return c, false
	}
	bytes, objects, _ := e.openSize()
	d = DeletedClass{
		DeletedBytes: max(bytes-c.RemainingBytes, 0), DeletedObjects: max(objects-c.RemainingObjects, 0),
		RemainingBytes: min(c.RemainingBytes, bytes), RemainingObjects: min(c.RemainingObjects, objects),
	}
	return d, d.DeletedBytes == 0 && d.DeletedObjects == 0
}

// earlyDeletionBooked is every early-deletion charge e books.
func (e *AccrualEntry) earlyDeletionBooked() pricelist.Amount {
	_, charges := e.timeline()
	var a pricelist.Amount
	for _, c := range charges {
		a = a.Plus(c.amount)
	}
	return a
}

// planDeletion returns l with d's closes at at, and the report of them. It
// changes nothing in l.
func planDeletion(l AccrualLedger, d AccrualDeletion, at time.Time) (AccrualLedger, DeletionReport, error) {
	loc, classes, err := d.validate()
	if err != nil {
		return AccrualLedger{}, DeletionReport{}, err
	}
	if at.IsZero() {
		return AccrualLedger{}, DeletionReport{}, fmt.Errorf("record the deletion of upload %q: no time", d.UploadID)
	}
	at = at.UTC()
	out := l.clone()
	rep := DeletionReport{At: at, Closed: []DeletionClose{}, Skipped: []DeletionSkip{}, Untracked: []string{}}
	skip := func(e *AccrualEntry, code DeletionCode, reason string) {
		rep.Skipped = append(rep.Skipped, DeletionSkip{
			Code: code, Project: e.Project, UploadID: e.UploadID, Location: e.Location,
			Class: e.listedClass(), EntryID: e.ID, Reason: reason,
		})
	}

	var matched, unlocated []int
	elsewhere := false
	for _, i := range out.live() {
		e := &out.Entries[i]
		if e.UploadID != d.UploadID || e.Origin == AccrualCarried {
			continue
		}
		if _, _, open := e.openSize(); !open {
			continue
		}
		key, err := canonicalLocation(e.Location)
		switch {
		case err != nil:
			skip(e, DeletionBadLocation, err.Error())
		case key != "" && key != loc:
			skip(e, DeletionElsewhere, fmt.Sprintf("it is recorded under %q, not %q, so it stands for another copy", key, loc))
			elsewhere = true
		case key == "":
			unlocated = append(unlocated, i)
		default:
			matched = append(matched, i)
		}
	}
	if elsewhere {
		for _, i := range unlocated {
			skip(&out.Entries[i], DeletionAmbiguous, "it records no location, and the upload is also recorded under another location, so which copy it stands for can't be told")
		}
	} else {
		matched = append(matched, unlocated...)
	}
	if d.Whole {
		// S3 confirmed nothing of the upload is left under loc, so every entry
		// standing for it there is closed, whichever stands for what, in any
		// class or project: left open, they would accrue for ever, since a
		// reconcile can't tell them apart either (#1913 review, I-2).
		for _, i := range matched {
			e := &out.Entries[i]
			bytes, objects, _ := e.openSize()
			closeEntry(e, d, loc, at, AccrualClose{Whole: true}, &rep, DeletionClose{Code: DeletionClosed, DeletedBytes: bytes, DeletedObjects: objects})
		}
		if err := out.Validate(); err != nil {
			return AccrualLedger{}, DeletionReport{}, fmt.Errorf("record the deletion of upload %q: %w", d.UploadID, err)
		}
		return out, rep, nil
	}
	projects := map[string]bool{}
	for _, i := range matched {
		projects[out.Entries[i].Project] = true
	}
	if len(projects) > 1 {
		names := slices.Sorted(maps.Keys(projects))
		for _, i := range matched {
			skip(&out.Entries[i], DeletionMixedProjects, fmt.Sprintf("the upload's open entries are in more than one project (%s), so which stands for the data deleted can't be told", strings.Join(quoteAll(names), ", ")))
		}
		return out, rep, nil
	}

	// What was deleted is divided among the entries by class and cohort
	// (cohort.go): a balance's chunks are its entry's, the rest the upload's
	// own.
	entries := make([]*AccrualEntry, 0, len(matched))
	for _, i := range matched {
		entries = append(entries, &out.Entries[i])
	}
	parts := splitDeletion(classes, d.Chunks, cohortRanges(entries))
	byID := ledgerEntriesByID(&out)
	byGroup := map[classCohort][]int{}
	for _, i := range matched {
		e := &out.Entries[i]
		k := classCohort{class: e.listedClass(), cohort: e.cohort()}
		byGroup[k] = append(byGroup[k], i)
	}
	for _, k := range slices.SortedFunc(maps.Keys(byGroup), compareClassCohort) {
		is := byGroup[k]
		if len(is) > 1 {
			for _, i := range is {
				skip(&out.Entries[i], DeletionAmbiguous, fmt.Sprintf("%d open entries of the upload are in %s, so which stands for the data deleted can't be told", len(is), k))
			}
			continue
		}
		e := &out.Entries[is[0]]
		given, deleted := parts[k]
		if !deleted {
			continue
		}
		if e.openedSince(at, byID) {
			skip(e, DeletionMeasured, fmt.Sprintf("%s at %s, at or after this deletion, from a listing that saw what the deletion left",
				openedBy(e, byID), e.recordedAt().UTC().Format(time.RFC3339)))
			continue
		}
		c, none := e.deletedOf(given)
		switch {
		case none:
			bytes, objects, _ := e.openSize()
			skip(e, DeletionMeasured, fmt.Sprintf("what is open of it, %d bytes in %d objects, is no more than the deletion left, so a reconcile or another deletion already closed what it deleted", bytes, objects))
		case c.RemainingBytes <= 0 && c.RemainingObjects <= 0:
			closeEntry(e, d, loc, at, AccrualClose{Whole: true}, &rep, DeletionClose{Code: DeletionClosed, DeletedBytes: c.DeletedBytes, DeletedObjects: c.DeletedObjects})
		default:
			closeEntry(e, d, loc, at, AccrualClose{
				StoredBytes: c.DeletedBytes, Objects: c.DeletedObjects, RemainingBytes: c.RemainingBytes, RemainingObjects: c.RemainingObjects,
				Raw: c.Raw,
			}, &rep, DeletionClose{
				Code: DeletionPartial, DeletedBytes: c.DeletedBytes, DeletedObjects: c.DeletedObjects,
				RemainingBytes: c.RemainingBytes, RemainingObjects: c.RemainingObjects,
			})
		}
	}
	for _, k := range slices.SortedFunc(maps.Keys(parts), compareClassCohort) {
		if _, ok := byGroup[k]; !ok && !slices.Contains(rep.Untracked, k.class) {
			rep.Untracked = append(rep.Untracked, k.class)
		}
	}
	if err := out.Validate(); err != nil {
		return AccrualLedger{}, DeletionReport{}, fmt.Errorf("record the deletion of upload %q: %w", d.UploadID, err)
	}
	return out, rep, nil
}

// splitDeletion divides classes, what a deletion gives by class, by cohort:
// chunks, the balance chunks among it, that a range of rs holds are their
// cohort's, deleted or left, and the rest the upload's own. A part nothing
// was deleted of is left out.
func splitDeletion(classes map[string]DeletedClass, chunks []DeletedChunk, rs []ChunkRange) map[classCohort]DeletedClass {
	parts := make(map[classCohort]DeletedClass, len(classes))
	for class, c := range classes {
		parts[classCohort{class: class}] = c
	}
	for _, ch := range chunks {
		class := normClass(ch.Class)
		k := cohortOf(rs, ch.ID)
		if _, given := classes[class]; !given || k == "" {
			continue
		}
		mine, theirs := parts[classCohort{class: class}], parts[classCohort{class: class, cohort: k}]
		if ch.Deleted {
			mine.DeletedBytes, mine.DeletedObjects = mine.DeletedBytes-ch.Bytes, mine.DeletedObjects-1
			theirs.DeletedBytes, theirs.DeletedObjects = theirs.DeletedBytes+ch.Bytes, theirs.DeletedObjects+1
		} else {
			mine.RemainingBytes, mine.RemainingObjects = mine.RemainingBytes-ch.Bytes, mine.RemainingObjects-1
			theirs.RemainingBytes, theirs.RemainingObjects = theirs.RemainingBytes+ch.Bytes, theirs.RemainingObjects+1
		}
		parts[classCohort{class: class}], parts[classCohort{class: class, cohort: k}] = mine, theirs
	}
	for k, c := range parts {
		if c.DeletedBytes <= 0 && c.DeletedObjects <= 0 {
			delete(parts, k)
		}
	}
	return parts
}

// closeEntry appends c, a close of e for d at at, to e, and reports it as
// ch. A re-pricing at or after a close that ends e is dropped
// (dropRepricingsPastClose).
func closeEntry(e *AccrualEntry, d AccrualDeletion, loc string, at time.Time, c AccrualClose, rep *DeletionReport, ch DeletionClose) {
	before := e.earlyDeletionBooked()
	c.ID = deletionID(e.ID, loc, string(d.Reason), at.Format(time.RFC3339Nano))
	c.At, c.Reason, c.By = at, d.Reason, d.By
	e.Closes = append(e.Closes, c)
	e.dropRepricingsPastClose()
	var after pricelist.Amount
	ch.chargedAt = at
	_, charges := e.timeline()
	for _, x := range charges {
		after = after.Plus(x.amount)
		if x.close == c.ID {
			ch.chargedAt = x.at
		}
	}
	ch.Project, ch.UploadID, ch.Class, ch.EntryID, ch.CloseID = e.Project, e.UploadID, e.listedClass(), e.ID, c.ID
	ch.EarlyDeletion = pricelist.NewAmount(after.ListCost-before.ListCost, after.NetCost-before.NetCost)
	rep.Closed = append(rep.Closed, ch)
}

// quoteAll is each of ss quoted (%q).
func quoteAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = fmt.Sprintf("%q", s)
	}
	return out
}

// recordDeletion writes d's closes (savePlannedLocked), dated at the
// store's time, planned again on each fresh read of the store, so an entry
// another writer closed meanwhile isn't closed again. It refuses a ledger
// that can't be used.
func (b *accrualBook) recordDeletion(ctx context.Context, d AccrualDeletion) (DeletionReport, error) {
	if _, _, err := d.validate(); err != nil {
		return DeletionReport{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.unusableLocked(); err != nil {
		return DeletionReport{}, fmt.Errorf("record the deletion of upload %q: the accrual ledger can't be used: %w", d.UploadID, err)
	}
	at := b.storeNowLocked()
	var rep DeletionReport
	wrote, _, err := b.savePlannedLocked(ctx, func(l AccrualLedger) (AccrualLedger, bool, error) {
		planned, r, err := planDeletion(l, d, at)
		rep = r
		return planned, len(r.Closed) > 0, err
	})
	if err != nil {
		return DeletionReport{}, fmt.Errorf("record the deletion of upload %q: %w", d.UploadID, err)
	}
	rep.Written = wrote
	return rep, nil
}

// RecordDeletion records d, what S3 confirmed a delete, prune or scuttle
// deleted of an upload, as closes of the upload's accrual entries (#1473),
// dated at the budget store's time, and saved with a compare-and-swap, as
// every save is. Give only what S3 confirmed: a delete that failed part-way
// gives Classes, with the objects it couldn't delete as remaining, never
// Whole. The report says what it closed and what it left open, and why.
// It changes nothing when no open entry of the upload can be told apart.
func (m *Manager) RecordDeletion(ctx context.Context, d AccrualDeletion) (DeletionReport, error) {
	return m.accrualBook().recordDeletion(ctx, d)
}

// BudgetOverrun is a cost budget whose window has accrued more than its limit
// once amounts were booked in it.
type BudgetOverrun struct {
	// Project is the project whose budget it is, "" for the global budget.
	Project string
	// Limit is the budget's cost limit.
	Limit float64
	// Booked is what was booked in its window.
	Booked pricelist.Amount
	// Accrued is what its window has accrued, Booked included, as `budget
	// status` gives it just after the latest booking (#2122).
	Accrued pricelist.Amount
	// Crossed is Booked taking it over: the window had accrued no more than
	// the limit without it.
	Crossed bool
}

// Booking is an amount just booked in the accrual ledger for a project, at
// the time the ledger dates it, such as a deletion's early deletion.
type Booking struct {
	Project string
	At      time.Time
	Amount  pricelist.Amount
}

// EarlyDeletionBookings is the early deletion r booked, by project, for
// BudgetOverruns, each at the time the ledger dates it: the deletion's, or
// its entry's start when that is later (#2122 review). Dated at the
// deletion's, a charge on an entry that started after it was outside the
// window judged for it. A close r doesn't hold that time of, as one read
// from JSON, is at the deletion's.
func (r DeletionReport) EarlyDeletionBookings() []Booking {
	out := make([]Booking, 0, len(r.Closed))
	for _, c := range r.Closed {
		at := c.chargedAt
		if at.IsZero() {
			at = r.At
		}
		out = append(out, Booking{Project: c.Project, At: at, Amount: c.EarlyDeletion})
	}
	return out
}

// BudgetOverruns is the cost budgets that bookings leave over their limits.
// Each budget is judged as `budget status` gives it, on net cost, in its
// window: a project's with a cost limit that was booked in, then the global
// one, with every project's. Only what was booked in the budget's window
// counts, as only that is in its window's total: a fixed window that has
// ended, or hasn't started, holds none of it, and isn't judged (#1941 review
// r3). Each window is the one that holds the latest booking, totalled just
// past it, or the one that holds now, to now, when that is later, so it
// holds the bookings it judges (#2122). A booking is at the time the ledger
// dates it (DeletionReport.EarlyDeletionBookings). A budget without a cost
// limit, or booked nothing in its window, isn't judged. It refuses
// nothing: a caller warns of them (#1941 review, Q1), and the budget gate
// refuses the uploads after (#1475).
func (m *Manager) BudgetOverruns(bookings []Booking) []BudgetOverrun {
	projects := map[string]bool{}
	var latest time.Time
	for _, b := range bookings {
		projects[b.Project] = true
		if b.At.After(latest) {
			latest = b.At
		}
	}
	book := m.accrualBook()
	var out []BudgetOverrun
	for _, p := range slices.Sorted(maps.Keys(projects)) {
		pb, ok := m.ProjectBudget(p)
		if !ok || pb.MaxBudget <= 0 {
			continue
		}
		// #2122: the window as budget status gives it (GetProjectBudgetStatus),
		// totalled just past the bookings, so it holds them (windowAfter).
		w, accrued := book.windowAfter(pb.BudgetPeriod, p, false, latest)
		if o, over := overrunOf(p, pb.MaxBudget, accrued, bookedIn(w, bookings, p)); over {
			out = append(out, o)
		}
	}
	if gb := m.config.GlobalBudget; len(projects) > 0 && gb != nil && limitSet(gb.MaxBudget) {
		w, accrued := book.windowAfter(nil, "", true, latest) // GetGlobalTeamBudgetStatus's
		if o, over := overrunOf("", gb.MaxBudget, accrued, bookedIn(w, bookings, "")); over {
			out = append(out, o)
		}
	}
	return out
}

// bookedIn is what bookings booked in w for project, or for every project
// when project is "" (the global budget's).
func bookedIn(w *BudgetWindowStatus, bookings []Booking, project string) pricelist.Amount {
	var sum pricelist.Amount
	for _, b := range bookings {
		if (project == "" || b.Project == project) && w.holds(b.At) {
			sum = sum.Plus(b.Amount)
		}
	}
	return sum
}

// holds reports whether w's window holds t, by its UTC day: a lifetime
// window holds every time, and an unknown one (or none) none.
func (w *BudgetWindowStatus) holds(t time.Time) bool {
	switch {
	case w == nil || w.Type == WindowUnknown:
		return false
	case w.Type == WindowLifetime:
		return true
	}
	day := t.UTC().Format(time.DateOnly)
	return w.Start <= day && day <= w.End
}

// overrunOf is project's budget, of cost limit limit, whose window has
// accrued accrued (nil when that can't be said), as an overrun of booked,
// what was booked in its window, and whether it is one: booked something,
// and its window's accrued total over its cost limit.
func overrunOf(project string, limit float64, accrued *pricelist.Amount, booked pricelist.Amount) (BudgetOverrun, bool) {
	if booked.NetCost <= 0 || limit <= 0 || accrued == nil || !overLimit(accrued.NetCost, limit) { // as the gate judges it (#3066)
		return BudgetOverrun{}, false
	}
	return BudgetOverrun{
		Project: project, Limit: limit, Booked: booked, Accrued: *accrued,
		Crossed: !overLimit(accrued.NetCost-booked.NetCost, limit),
	}, true
}
