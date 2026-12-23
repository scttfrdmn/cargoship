package cost

// `budget reconcile` (#1477, #1444 §4.2): the accrual ledger checked against
// an S3 listing of where its uploads are stored, so deletions, lifecycle
// transitions and stored sizes that changed outside CargoShip show up in it.
// It writes what it finds at T, the snapshot (the store's time before the
// listing began), as closes, re-pricings and new entries, never as a
// rewrite of history:
//   - an upload whose objects are all gone is closed whole at T. It left at
//     some time before T, so closing at T counts its storage to T, erring
//     high; before its class's minimum it makes no difference (§1.3). Not
//     while another location listed holds it that none of its open entries
//     is recorded under: it may have been moved there (moved). With --adopt,
//     a moved upload's entries are closed whole at T and its data adopted
//     where it is now, at T, as S3 bills a move: a copy there, with its own
//     minimum, and a delete here (#1979);
//   - an entry none of whose upload is in its class now is closed whole at T,
//     which books the rest of the class's minimum, as S3 bills a transition;
//     and the upload's data in a class no entry of it has opens a reconcile
//     entry there at T, at the current price;
//   - an entry whose upload stores another size in its class is corrected to
//     the size listed (a partial close at T): a measured entry's shrink is
//     booked as deleted, early deletion with it; a raw-basis entry (#1702)
//     is measured from T on, its past left as recorded;
//   - an entry with no location is matched by its upload ID to where its
//     upload's other open entries are recorded and to the locations listed
//     that hold its upload. Matched to one that holds it, or that a location
//     given by hand names, it is given that location, and reconciled with
//     the upload's entries there, as one (#1926); matched to more than one,
//     it is left open (ambiguous), and to one only by where its upload's
//     other entries are recorded, open too (not_found);
//   - an entry whose data didn't change, priced otherwise at T by the AWS
//     Price List or a price override, is re-priced from T on (#1883,
//     accrual_reprice.go): one entry with a dated rate, not a close and a
//     new entry, which would charge its minimum twice. The fallback table
//     never re-prices one.
//
// The plan is a pure function of the ledger and the listings (planReconcile),
// so a save re-plans on each fresh read of the store: a concurrent reconcile
// or delete is seen, never counted twice.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	pricelist "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
)

// manifestOnlyAt is why an entry of upload, whose manifest is stored at key
// with nothing else under its root there, is left as booked
// (ReconcileManifestOnly). A direct upload before v0.31.0 stored its files at
// <prefix>/<path>, outside the root. #2110, item 4: under a prefix that
// cleans to the bucket root, as x/.. and . do, a direct upload before v0.52.0
// stored them under the bucket root's uploads/<id>/, where nothing tells them
// from a bucket-root upload's (manifest.CleanedPrefix names no root there),
// so no reader takes them for its own, nor does reconcile, and it counts
// none of them. The entry counts them as booked, which is right while they
// are stored.
func manifestOnlyAt(key, upload string) string {
	root := "uploads/" + upload + "/"
	if bucket, prefix, err := ParseLocation(key); err == nil && prefix != "" && path.Clean(prefix) == "." {
		return fmt.Sprintf("its manifest is stored but nothing else is under %q: a direct upload before v0.52.0 to a prefix "+
			"that cleans to the bucket root, as %q does, stored its files at the bucket root, under %q, where nothing tells "+
			"them from a bucket-root upload's, so reconcile counts none of them, and leaves the entry as booked", root, prefix,
			"s3://"+bucket+"/"+root)
	}
	return fmt.Sprintf("its manifest is stored but nothing else is under %q: a direct upload before v0.31.0 stored its files "+
		"at <prefix>/<path>, outside it, so reconcile can't tell whether its data is gone", root)
}

// rootDetour is why upload's data under listing li, a bucket root, has no
// final manifest there, when another listing of the run, under a prefix of
// that bucket that cleans to the bucket root, holds the upload's final
// manifest (manifestOnlyAt, #2110 item 4), or "". Those are the files a
// direct upload before v0.52.0 to that prefix stored at the bucket root,
// perhaps their only copies, and not those of an upload still running, or
// interrupted, as unready says of data with no final manifest (#2442
// review, Important 1). They are counted no more than before: reconcile
// counts none of them, and adopts none.
func (p *reconcilePlan) rootDetour(li int, upload string) string {
	bucket, prefix, err := ParseLocation(p.keys[li])
	if err != nil || prefix != "" {
		return ""
	}
	for lj, key := range p.keys {
		b, pre, err := ParseLocation(key)
		if lj == li || err != nil || b != bucket || pre == "" || path.Clean(pre) != "." || !p.req.Listings[lj].Uploads[upload].Manifest {
			continue
		}
		root := "uploads/" + upload + "/"
		return fmt.Sprintf("it has no final manifest here, but its upload's is stored under %q: a direct upload before v0.52.0 "+
			"to a prefix that cleans to the bucket root, as %q does, stored its files here, under %q; these may be its only "+
			"copies, and reconcile neither counts nor adopts them", key+"/"+root, pre, "s3://"+bucket+"/"+root)
	}
	return ""
}

// DefaultReconcileMinAge is how long before the snapshot an upload must have
// been recorded, and its entries closed, for reconcile to judge it: another
// writer's clock can be behind the store's, and an upload recorded since the
// listing began may have been stored while it ran, so the listing can miss
// some or all of it.
const DefaultReconcileMinAge = 15 * time.Minute

// ListedClass is what a listing found of an upload in one storage class: the
// bytes and the number of its data objects, and when they were written.
type ListedClass struct {
	Bytes   int64 `json:"bytes"`
	Objects int64 `json:"objects"`
	// Oldest and Newest are the earliest and latest LastModified of its
	// objects; zero where the listing gives none. Where an upload was moved
	// to, they are when its copy there, in this class, began and ended: a
	// move deletes each object once it is copied. A move is dated from those
	// of the classes it adopts (planMoves, #1979 review, rounds 2 and 3).
	Oldest time.Time `json:"oldest,omitzero"`
	Newest time.Time `json:"newest,omitzero"`
}

// ListedUpload is what a listing of a location found under one upload's
// roots (<prefix>/uploads/<id>/, and the form a writer before #1012 used).
type ListedUpload struct {
	// Data is its data objects, every object under its roots but its
	// manifests, partial manifests and compaction backups, by the storage
	// class S3 lists them in, STANDARD for an object it lists with none.
	Data map[string]ListedClass `json:"data,omitempty"`
	// Manifest is whether a final manifest of it is stored.
	Manifest bool `json:"manifest,omitempty"`
	// Other counts its objects that are neither data nor a final manifest (a
	// partial manifest).
	Other int64 `json:"other,omitempty"`
	// Newest is the latest LastModified of its objects.
	Newest time.Time `json:"newest,omitzero"`
	// Rebalance is its data objects named as `balance --execute` names the
	// chunks it writes, a subset of Data: each is counted in the cohort of
	// the open entry whose range holds it, and the rest in its upload's own
	// entry (cohort.go).
	Rebalance []ListedChunk `json:"rebalance,omitempty"`
	// Small is, of each class of Data, what the listing counted there, and
	// of it the objects under 128 KB (#2275): a listing gives each object's
	// size. It is kept apart from Data, whose classes reconcile divides
	// (splitListed) and sums (claimed) in place, and an entry reconcile opens
	// takes it only when it opens one for a class's whole data, as listed
	// (listedSmall). nil, or a class it doesn't hold, is a listing that
	// didn't count them, whose entries are billed on the objects' average
	// size.
	Small map[string]ListedSmall `json:"small,omitempty"`
	// Unmeasured, when it isn't "", is why the listing counts none of its
	// data, as the lister says: it found some, but can't count it whole, so
	// a count would book the rest deleted. Its entries are skipped as
	// ReconcileManifestOnly, with it as the reason (#2106 review round 2),
	// and so are those recorded where none of it is stored (heldUnmeasured).
	Unmeasured string `json:"unmeasured,omitempty"`
	// CountedAt, when it isn't "", is the location whose listing counts the
	// upload's data stored here that Counted holds, by class, which is left
	// out of Data, as the upload's open entries recorded there stand for it
	// too (#2480): a direct upload before v0.52.0 to a prefix path.Join
	// changes stored its files under the prefix cleaned, here. An entry of
	// it here, in a class Counted holds, that then finds none, or less, of
	// its data here is closed, or cut to what is listed, as
	// ReconcileCountedTwice, not as data gone or deleted.
	CountedAt string                 `json:"counted_at,omitempty"`
	Counted   map[string]ListedClass `json:"counted,omitempty"`
	// CountedBeside is each of the upload's objects beside its files/ under
	// the prefix cleaned, CountedAt, which the listing there counts in its
	// entry, and the listing here leaves out (#2768). Counted is then what
	// of them an entry here is known to count (besideCounted): the listing
	// record's measure of it counted them (ListingMeasure.Beside), and it
	// still holds. A cut of that entry by them is a count made twice, not
	// data deleted. The #2787 review: an entry here that counted at least
	// what is stored here and them was taken to count them, but one that
	// never booked them does once some of its upload's data here is
	// deleted, and that deletion was closed as a count made twice, with no
	// early deletion, which erred low. A cut by those no measure shows it
	// counted is booked as deleted, with its early deletion, which errs high.
	CountedBeside []ListedNested `json:"counted_beside,omitempty"`
	// FilesAt, when it isn't "", is the location whose listing counts the
	// files a direct upload before v0.52.0 to this location, a prefix
	// path.Join changes, stored under the prefix cleaned, there, with the
	// upload's entry recorded there; they are left out of Data, as the
	// upload's entries here stand for its own data here alone (#2457,
	// #2480). Its manifest here is then no sign that its data may be
	// elsewhere (ReconcileManifestOnly): where nothing else of it is
	// stored here, its entries here are closed as gone, as its own data
	// was deleted (#2539). The listing record keeps it
	// (ListingUpload.FilesAt), so a later run decides alike.
	FilesAt string `json:"files_at,omitempty"`
	// Nested is each object the listing found under the upload's root that
	// is an object of an upload stored inside that root, at a location the
	// run listed, whose open entry there counts it: it is left out of Data,
	// and counted in the listing of that location (#2694). An entry of the
	// upload that counted them too, as one a reconcile measured while the
	// nested upload was storing them, before its entry was recorded, did, is
	// cut by them as a count made twice where the listing record proves it
	// counted them (ReconcileNestedCounted, #2729), and otherwise as by data
	// deleted, with its early deletion, once, which errs high; its reason
	// names them (nestedNote).
	Nested []ListedNested `json:"nested,omitempty"`
	// Within is each object counted in Data that is under the root of an
	// upload stored inside the upload's root: no open entry of that upload
	// at a location the run listed claims it, so it is the upload's, as a
	// build before v0.55.0 counted every such object (#2729). A run with
	// --apply records, of each entry whose open size is then what the
	// listing measured of its class, those it counted in that class
	// (ListingMeasure), so that a later run that leaves them out (Nested)
	// knows the entry counted them. Each names the upload whose root it is
	// under, nested deepest, at that upload's location.
	Within []ListedNested `json:"within,omitempty"`
	// Beside is each object counted in Data in the upload's root under the
	// prefix path.Join cleans this location's to, beside its files/: a
	// direct upload's file from v0.31.0 to v0.43.x that its manifest records
	// there (#2768 review). A run with --apply records, of each entry whose
	// open size is then what the listing measured of its class, those it
	// counted in that class (ListingMeasure.Beside), so that a later run
	// whose listing leaves them to the prefix cleaned's (CountedBeside)
	// knows the entry counted them. Each names the upload and the prefix
	// cleaned's location.
	Beside []ListedNested `json:"beside,omitempty"`
}

// ListedNested is one object of ListedUpload.Nested, or of Within: the
// upload nested in the listed one's root whose object it is, at Location,
// the class S3 lists it in, and its size.
type ListedNested struct {
	Upload   string `json:"upload"`
	Location string `json:"location"`
	Class    string `json:"class"`
	Bytes    int64  `json:"bytes"`
	// Object is the object as listed (ObjectIdentity): its key, ETag, size
	// and LastModified, hashed, so a later listing tells it from another
	// written since at the same key (#2729). "" matches none.
	Object string `json:"object,omitempty"`
}

// ObjectIdentity is an object as a listing finds it (ListedNested.Object):
// its key, ETag, size and LastModified, hashed. A write to the key since,
// or a copy over it, gives another LastModified, and so another identity:
// S3 Replication keeps the LastModified of what it copies, but a copy of
// what was there, as it was, is that object as listed, and a listing can't
// tell the two apart, as it can't tell a deletion from a write beside it
// of as much.
func ObjectIdentity(key, etag string, size int64, modified time.Time) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"object", key, etag, strconv.FormatInt(size, 10),
		modified.UTC().Format(time.RFC3339Nano)}, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// ListedSmall is, of one class of an upload's data a listing found
// (ListedUpload.Small, #2275), the objects it counted, their bytes, and of
// them those under 128 KB, which S3 bills at the class's minimum.
type ListedSmall struct {
	Objects int64                        `json:"objects"`
	Bytes   int64                        `json:"bytes"`
	Small   pricingfallback.SmallObjects `json:"small"`
}

// Add counts an object of size in s.
func (s *ListedSmall) Add(size int64) {
	s.Objects++
	s.Bytes += size
	s.Small.Add(size)
}

// Held reports whether the listing found u stored: data it counts, or data
// it found but counts none of (Unmeasured), which may be all of it. A
// manifest, partial manifest or backup alone isn't the upload stored (#1969
// review, round 3). Every reader of whether a listing holds an upload asks
// it: the planner's holders and the listing record took an upload left
// unmeasured, with no Data, for none of it stored there, so an entry of it
// recorded elsewhere was closed gone, and a later run dated the upload's
// absence there from the run that left it unmeasured (#2106 delta review).
func (u ListedUpload) Held() bool {
	return len(u.Data) > 0 || u.Unmeasured != ""
}

// ReconcileListing is what a listing of one location found.
type ReconcileListing struct {
	// Location is the location listed, s3://bucket[/prefix].
	Location string `json:"location"`
	// Region is the bucket's region, which an entry reconcile opens there is
	// priced in when no entry of its upload names one.
	Region string `json:"region,omitempty"`
	// BucketMissing is S3 answering that the bucket doesn't exist
	// (NoSuchBucket). That alone never closes anything: a wrong endpoint can
	// answer it for a bucket that exists (ReconcileRequest.BucketsGone).
	BucketMissing bool `json:"bucket_missing,omitempty"`
	// Uploads is what it found, by upload ID.
	Uploads map[string]ListedUpload `json:"-"`
	// Nested is, by upload ID, the objects found under the root of an
	// upload it found nothing else of, none in Uploads, that are those of
	// uploads nested in that root (ListedUpload.Nested, #2694): the reason
	// an entry of it closed as gone gives names them, as stored.
	Nested map[string][]ListedNested `json:"-"`
}

// ReconcileRequest is what a reconcile checks the ledger against.
type ReconcileRequest struct {
	// Project limits it to one project's entries; "" is every project's.
	// Its Listings are every project's locations all the same, so that it
	// judges the project's entries as a run of every project does (#1969
	// review, round 4): it changes only them, and adopts only the data
	// they, or the project's run, may stand for.
	Project string
	// At is the snapshot: the store's time before the listings began.
	At time.Time
	// MinAge is how long before At an upload must have been recorded, and its
	// entries closed, to be judged (DefaultReconcileMinAge).
	MinAge time.Duration
	// Listings is each location listed: every open entry's location, in
	// any project, and Given.
	Listings []ReconcileListing
	// Given is the locations named by hand (--location). An entry with no
	// location is matched by its upload ID to every location listed; one
	// matched only by where its upload's other entries are recorded is
	// reconciled there only when one of these names it.
	Given []string
	// BucketsGone names the buckets the user confirmed are gone
	// (--bucket-gone): only then is an entry in a bucket S3 says doesn't
	// exist closed.
	BucketsGone []string
	// Adopt opens entries in Project for the data found under a location
	// that no open entry stands for (P9). It needs Project. It is also the
	// confirmation that moves Project's moved uploads: their entries are
	// closed, and their data adopted where it is now (ReconcileMovedClosed,
	// ReconcileMovedOpened, #1979).
	Adopt bool
	// MovedAt dates, by upload ID, a move this run finds made by S3
	// Replication (ReconcileReplica), which its listing can't date: TIME,
	// when the copy where the upload is now was made (--moved-at
	// UPLOAD=TIME, #1979 review, round 3). The data there is opened from
	// TIME, and the entries the move closes are closed then, or where a later
	// snapshot saw them stored. It needs Adopt. Each upload must be such a
	// move that the run books, and each TIME no earlier than the latest Start
	// of the entries the move closes, nor later than At (ErrMovedAt). Or the
	// data may be such a copy of what entries of the upload elsewhere, all
	// closed, stood for (closedReplicaOf): it is opened from TIME, which is
	// then no earlier than their latest close, to which their storage is
	// booked (point 3).
	MovedAt map[string]time.Time
	// Unlisted is the locations a run with Project couldn't list, S3
	// denying it, where only other projects' open entries are recorded:
	// one of its project's uploads may have been moved there, so none of
	// its entries is closed as gone, or bucket_gone, or in a move, while one
	// is (ReconcileUnlisted, #1969 review, round 4). A run of every project,
	// and one denied a location its project's entries name, lists it or
	// stops.
	Unlisted []string
	// Attribute opens, in Project, by hand, data this run reports counted
	// by no project's budget, since whose it is can't be told (uncounted,
	// #1979 review, round 4, F4): each upload's data in a class, from its
	// At (--attribute UPLOAD:CLASS=TIME, #2036). It needs Adopt and Note.
	// Each TIME is no earlier than the latest close, or record, of the
	// entries the data may be a copy of, to which their storage is booked,
	// and no later than the snapshot that first listed the data so
	// (AccrualLedger.Sightings), or At; the data adoptable, as untracked
	// data is; and its upload not one MovedAt dates (ErrAttribute).
	Attribute []ReconcileAttribute
	// Note is why Attribute is given (validateNote), which each entry it
	// opens records (AccrualHand). It is given with Attribute, and only
	// with it.
	Note string
	// Start is how the run began (StartReconcile), before any of Listings:
	// the listing record as the store held it then, which bounds a move
	// made by S3 Replication (#2066 review, M1). A request without one is
	// bounded by no listing, and still records its own.
	Start ReconcileStart
	// listed is the listing record (ListingRecord), by location: Start's.
	// A move made by S3 Replication to a location a recorded listing found
	// none of the upload at is bounded by it (bounded, #2029).
	listed map[string]ListingRecord
}

// ReconcileStart is how a reconcile began (StartReconcile): its snapshot,
// on the budget store's clock, and the listing record as the store held it
// then. The record is read before any of the run's listings begins, so each
// listing it bounds a move by was made, and recorded, before the run's own.
// One recorded after the run listed a location could have found none of an
// upload whose copy the run found there, deleted between the two listings,
// and date that copy after it was made, which errs low (#2066 review, M1).
type ReconcileStart struct {
	// At is the snapshot (ReconcileSnapshot), which the request's At is.
	At     time.Time
	listed map[string]ListingRecord
	unread error // why the record couldn't be read, or nil
}

// ReconcileAttribute is one --attribute UPLOAD:CLASS=TIME: upload UploadID's
// data in Class, as S3 lists it, is the run's project's from At.
type ReconcileAttribute struct {
	UploadID string
	Class    string
	At       time.Time
}

// arg is a as --attribute gives it.
func (a ReconcileAttribute) arg() string {
	return a.UploadID + ":" + a.Class + "=" + a.At.UTC().Format(time.RFC3339)
}

// ReconcileCode says what reconcile did, or would do, with an entry or an
// upload, for scripts (--json). The codes are stable.
type ReconcileCode string

// What reconcile changes.
const (
	// ReconcileGone is an entry closed whole because none of its upload's
	// objects is stored where it is recorded, nor under another location
	// listed that none of its upload's open entries is recorded under
	// (ReconcileMoved).
	ReconcileGone ReconcileCode = "gone"
	// ReconcileBucketGone is an entry closed whole in a bucket S3 says
	// doesn't exist, which the user confirmed (BucketsGone).
	ReconcileBucketGone ReconcileCode = "bucket_gone"
	// ReconcileClassClosed is an entry closed whole because none of its
	// upload's data is in its class now (a lifecycle transition).
	ReconcileClassClosed ReconcileCode = "class_closed"
	// ReconcileClassOpened is an entry opened for an upload's data in a class
	// none of its entries has.
	ReconcileClassOpened ReconcileCode = "class_opened"
	// ReconcileResized is an entry corrected to the size its upload stores
	// in its class.
	ReconcileResized ReconcileCode = "resized"
	// ReconcileNestedCounted is an entry cut, or closed, by the objects of
	// uploads stored inside its upload's root that the listing leaves out
	// of its upload's (ListedUpload.Nested), where the listing record proves
	// it counted them (ListingMeasure, #2729): a run with --apply measured
	// it, as its listing counted them then, and it was neither cut nor
	// raised since. Their entries count them, and they are still stored, so
	// it is a count made twice, not data deleted: closed as a duplicate's
	// (AccrualClose.Duplicate), it books no early deletion. What else it
	// counts is judged as any entry's is, on the same run.
	ReconcileNestedCounted ReconcileCode = "nested_counted"
	// ReconcileLocated is an entry with no location given the one location
	// its upload was matched to by its upload ID, where its upload's other
	// open entries are recorded or a location listed holds it: one that
	// holds it, or that a location given names.
	ReconcileLocated ReconcileCode = "located"
	// ReconcileAdopted is an entry opened for data no open entry stood for
	// (Adopt).
	ReconcileAdopted ReconcileCode = "adopted"
	// ReconcileMovedClosed is, in a run with Adopt, an entry of an upload
	// moved outside CargoShip (ReconcileMoved) closed whole: S3 bills a move
	// as a copy to the new location and a delete at the old one once each
	// object is copied, so the entry is closed when the move ended, and the
	// rest of its minimum is booked there (#1979, closeMoved). So is an
	// entry of the upload with no location, when the new location is the
	// one listed that holds any of it.
	ReconcileMovedClosed ReconcileCode = "moved_closed"
	// ReconcileMovedOpened is an entry opened, in the run's project, for a
	// moved upload's data where it is now, in the run that closes its
	// entries (ReconcileMovedClosed), at that location's region, from when
	// its copy there in its class began (ListedClass.Oldest), with a minimum
	// of its own. With the close, the move is counted high by at most the
	// dearer of the two rates over it, and low only if the old copy outlived
	// it and every snapshot that saw it (#1979 review, round 2). A move made
	// by S3 Replication isn't dated so (ReconcileReplica). Where the upload's
	// entries are in more than one project, only the data that is the run's
	// project's by its class is opened (owner).
	ReconcileMovedOpened ReconcileCode = "moved_opened"
	// ReconcileRepriced is an entry whose data didn't change re-priced from
	// the snapshot on (#1883): the AWS Price List, or a price override,
	// prices it otherwise than the rate in force, or the contract pricing
	// changed its net price. Its past keeps the rate it accrued at.
	ReconcileRepriced ReconcileCode = "repriced"
	// ReconcileCountedTwice is an entry closed whole, or cut to what is
	// listed, because its upload's data where it is recorded is counted by
	// the upload's open entries at another location listed, which stand
	// for it too (ListedUpload.CountedAt, #2480). A direct upload before
	// v0.52.0 to a prefix path.Join changes stored its files under the
	// prefix cleaned, and a reconcile before v0.54.0 with Adopt opened a
	// second entry of them where the manifest is (#2110), so the two
	// counted them twice. None of that data was deleted: the close is a
	// correction, at the snapshot, as each reconcile close is, that ends a
	// count, not data (AccrualClose.Duplicate), so it books no early
	// deletion; only what the entry counted beyond what is counted there
	// is closed as any reconcile close is, with its early deletion (#2496
	// review). So is an entry of an upload's record beside one reconcile
	// opened in its class, at its location, while it had no location, which
	// counts at least all of that class listed there: the two count the
	// same data, and it is closed up to what that one counts (countedBeside,
	// #2532).
	ReconcileCountedTwice ReconcileCode = "counted_twice"
)

// Why reconcile leaves an entry, or an upload, as it is.
const (
	// ReconcileBucketNotFound is an entry in a bucket S3 says doesn't exist,
	// which BucketsGone doesn't name: left open, and unreconciled.
	ReconcileBucketNotFound ReconcileCode = "bucket_not_found"
	// ReconcileRecent is an upload recorded, or an entry of it closed, within
	// MinAge of the snapshot.
	ReconcileRecent ReconcileCode = "recent"
	// ReconcileManifestOnly is an upload whose manifest is stored with
	// nothing but CargoShip's manifests under its roots: a direct upload
	// before v0.31.0 stored its files at <prefix>/<path>, outside them, so
	// its data may be there still. (From v0.31.0 to v0.43.x a direct upload
	// stored them at uploads/<id>/<path>, and from v0.44.0 under
	// uploads/<id>/files/: both are listed as data.) It is also an upload a
	// listing can't count whole (ListedUpload.Unmeasured), and an entry of it
	// recorded where none of it is stored, which may have been moved to
	// where the listing found it (heldUnmeasured). Not an upload whose files
	// the run counts at another location (ListedUpload.FilesAt, #2539): its
	// entries there are closed as gone.
	ReconcileManifestOnly ReconcileCode = "manifest_only"
	// ReconcileNotFound is an entry with no location whose upload no
	// location listed holds: under none given, or recorded, by its upload's
	// other entries, under one location only, which no location given names.
	ReconcileNotFound ReconcileCode = "not_found"
	// ReconcileAmbiguous is an entry with no location whose upload is under,
	// or recorded under, more than one location. It, and a not_found one,
	// stands for its upload's data under a listing only where the upload is
	// at one location no other open entry stands for, and counts at least
	// what is stored there, class by class; otherwise the data is reported
	// untracked, naming it (#1969 review, round 4).
	ReconcileAmbiguous ReconcileCode = "ambiguous"
	// ReconcileMoved is an entry none of whose upload is stored where it is
	// recorded, while another location listed holds the upload in a class
	// none of the open entries recorded there is in, and none of the
	// upload's open entries in the entry's project is recorded there
	// (movedCandidates): it may have been moved there, so it isn't closed
	// as gone (#1969 review). The data there isn't adopted
	// beside it when it is at one such location, and the entries count at
	// least what is stored there, class by class; otherwise it is reported
	// untracked, and adoptable (round 3). A run with Adopt moves it instead
	// (ReconcileMovedClosed, ReconcileMovedOpened), unless the data there
	// can't be adopted yet, or an entry of the upload with no location can't
	// be closed with it, which the reason then names (#1979). It is also the
	// data of such a move that waits for its upload's data elsewhere, which
	// can't be adopted yet (moveWait): it isn't adopted while the move waits
	// (#1979 review, round 4).
	ReconcileMoved ReconcileCode = "moved"
	// ReconcileUnlisted is an entry none of whose upload is stored where it
	// is recorded, or in a bucket confirmed gone, that isn't closed while a
	// location the run couldn't list (ReconcileRequest.Unlisted) may hold
	// its upload, moved there (#1969 review, round 4).
	ReconcileUnlisted ReconcileCode = "unlisted"
	// ReconcileReplica is an entry of an upload moved where the data's
	// LastModified there is no later than the ledger knows the data of the
	// entries the move closes was written (written), and that data: S3
	// Replication keeps the LastModified of what it copies, so the listing
	// can't date the move (#1979 review, round 3). Nothing is booked, on any
	// run: the entries stay open at their recorded rate, and the data there
	// isn't adopted, until a run with --adopt dates the move
	// (ReconcileRequest.MovedAt). Data that may be such a copy of what the
	// upload's entries elsewhere, all closed, stood for is reported replica
	// too, and isn't adopted (closedReplicaOf).
	ReconcileReplica ReconcileCode = "replica"
	// ReconcileMixedProjects is an upload whose open entries are in more than
	// one project, with data listed, which can't be divided among them. One
	// none of whose data is stored is closed all the same (ReconcileGone,
	// ReconcileBucketGone). It is also such an upload's data in a class that
	// none of its open entries under that location is in, and that is no one
	// project's (owner), which isn't adopted; and an entry under that
	// location none, or less, of whose data is in its class there now, which
	// isn't closed or corrected while its data may be in that class (#1979
	// review, rounds 2 and 3).
	ReconcileMixedProjects ReconcileCode = "mixed_projects"
	// ReconcileSharedClass is an entry with another open entry of its upload
	// in its class: which of the data listed is whose can't be told. But for
	// an entry of the upload's record beside one reconcile opened, which
	// counts all of the class listed: it is ReconcileCountedTwice (#2532).
	ReconcileSharedClass ReconcileCode = "shared_class"
	// ReconcileEmptyObjects is a raw-basis entry whose upload's objects in
	// its class are all empty, which a correction can't say.
	ReconcileEmptyObjects ReconcileCode = "empty_objects"
	// ReconcileBadLocation is an entry whose location isn't an s3://
	// location.
	ReconcileBadLocation ReconcileCode = "bad_location"
	// ReconcileUntracked is data no open entry stands for, not adopted:
	// without Adopt, or with it when the entries that may stand for it are
	// another project's, or one is under a location the run doesn't list
	// (#1969 review, rounds 3 and 4).
	ReconcileUntracked ReconcileCode = "untracked"
	// ReconcileNoFinalManifest is untracked data with no final manifest (an
	// upload still running, or interrupted), which Adopt doesn't open.
	ReconcileNoFinalManifest ReconcileCode = "no_final_manifest"
	// ReconcileFallbackPrice is an entry whose data didn't change, not
	// re-priced (#1883) since only CargoShip's fallback table could price
	// it at the snapshot: the AWS Price List gave no price for its region
	// and class, and no price override applies. A dated table isn't a price
	// change, so reconcile never re-prices to it.
	ReconcileFallbackPrice ReconcileCode = "fallback_price"
	// ReconcileAttributed is data counted by no project's budget, opened in
	// the run's project by hand, from when --attribute dates it (#2036).
	ReconcileAttributed ReconcileCode = "attributed"
)

// ReconcileChange is one change reconcile makes, or would make, to the
// ledger.
type ReconcileChange struct {
	Code     ReconcileCode       `json:"code"`
	Project  string              `json:"project"`
	UploadID string              `json:"upload_id"`
	Location string              `json:"location"`
	Class    config.StorageClass `json:"class"`
	// RecordedClass is the class listed when CargoShip doesn't model it
	// (AccrualEntry.RecordedClass).
	RecordedClass string `json:"recorded_class,omitempty"`
	// EntryID is the entry closed, corrected, located or opened.
	EntryID string `json:"entry_id"`
	// CloseID is the close written, for a close or a correction.
	CloseID string `json:"close_id,omitempty"`
	// FromBytes and FromObjects are what the entry stored before; ToBytes
	// and ToObjects what it stores after (0 for a whole close).
	FromBytes   int64 `json:"from_bytes"`
	FromObjects int64 `json:"from_objects"`
	ToBytes     int64 `json:"to_bytes"`
	ToObjects   int64 `json:"to_objects"`
	// DeletedBytes and DeletedObjects are what a correction books as
	// deleted.
	DeletedBytes   int64 `json:"deleted_bytes,omitempty"`
	DeletedObjects int64 `json:"deleted_objects,omitempty"`
	// EarlyDeletion is the early-deletion charge the change's close
	// (CloseID) books, where it takes effect: the snapshot, or for a move's
	// close, At. It is that close's alone, not another's booked at the same
	// instant (#2076).
	EarlyDeletion pricelist.Amount `json:"early_deletion,omitzero"`
	// SeenAt is, for a whole close, the last time the ledger knows the data
	// was stored: its record, or the listing of a correction or a
	// re-pricing. It left between SeenAt and the snapshot, where it is
	// closed, which counts its storage to the snapshot; a move's close is
	// dated otherwise (At).
	SeenAt time.Time `json:"seen_at,omitzero"`
	// At is when a move's close, or the entry it opens, is dated
	// (ReconcileMovedClosed, ReconcileMovedOpened): when the move ended, or
	// when its copy began, not the snapshot (#1979 review). It is zero for
	// every other change, which is dated at the snapshot.
	At time.Time `json:"at,omitzero"`
	// Rate is what an entry opened is priced at, or one re-priced is priced
	// at from the snapshot on.
	Rate *AccrualRate `json:"rate,omitempty"`
	// FromRate is the rate a re-priced entry accrued at before the
	// snapshot.
	FromRate *AccrualRate `json:"from_rate,omitempty"`
	// RepricingID is the re-pricing written (AccrualRepricing).
	RepricingID string `json:"repricing_id,omitempty"`
	// Detail says more, in words.
	Detail string `json:"detail,omitempty"`
}

// ReconcileSkip is an entry reconcile leaves as it is, and why.
type ReconcileSkip struct {
	Code     ReconcileCode `json:"code"`
	Project  string        `json:"project"`
	UploadID string        `json:"upload_id"`
	Location string        `json:"location,omitempty"`
	Class    string        `json:"class"`
	EntryID  string        `json:"entry_id"`
	Reason   string        `json:"reason"`
}

// ReconcileUntrackedData is data found under a location that no open entry
// stands for, not adopted.
type ReconcileUntrackedData struct {
	Code     ReconcileCode          `json:"code"`
	Location string                 `json:"location"`
	UploadID string                 `json:"upload_id"`
	Data     map[string]ListedClass `json:"data"`
	Bytes    int64                  `json:"bytes"`
	Objects  int64                  `json:"objects"`
	Reason   string                 `json:"reason"`
	// Rate and Uncounted are, for data no project's budget counts, since
	// whose it is can't be told (a copy made by S3 Replication of closed
	// entries of more than one project in its class), its class's rate
	// there and a calendar month of it at that rate: what the ledger leaves
	// out each month it is listed so (#1979 review, round 4, F4).
	Rate      *AccrualRate      `json:"rate,omitempty"`
	Uncounted *pricelist.Amount `json:"uncounted_monthly,omitempty"`
	// FirstListed is, for data no project's budget counts, when it was
	// first listed here so: by the first --apply run that reported it so
	// (AccrualLedger.Sightings), or by this one, which records it. An
	// --attribute TIME is no later than it.
	FirstListed time.Time `json:"first_listed,omitzero"`
}

// ReconcileUnattributed is an upload's balance chunks that no open entry's
// range holds (cohort.go): a balance that recorded no entry (one before
// v0.52.0, or one with no budget store), or one whose manifest wasn't
// stored, whose chunks nothing names. They are counted in the upload's
// entry of its own data.
type ReconcileUnattributed struct {
	Location string `json:"location"`
	UploadID string `json:"upload_id"`
	Bytes    int64  `json:"bytes"`
	Objects  int64  `json:"objects"`
	Reason   string `json:"reason"`
}

// ReconcileListed is a summary of one location's listing.
type ReconcileListed struct {
	Location      string `json:"location"`
	Uploads       int    `json:"uploads"`
	BucketMissing bool   `json:"bucket_missing,omitempty"`
	// Denied is a location the run couldn't list, S3 denying it
	// (ReconcileRequest.Unlisted).
	Denied bool `json:"denied,omitempty"`
}

// ReconcileReport is what a reconcile found, and what it changed or would
// change.
type ReconcileReport struct {
	// At is the snapshot every close and entry is dated at, but a move's
	// (ReconcileChange.At).
	At time.Time `json:"snapshot"`
	// Apply is whether the ledger was to be written; Written whether it was
	// (nothing to change writes nothing).
	Apply   bool `json:"apply"`
	Written bool `json:"written"`
	// Listed is each location listed.
	Listed []ReconcileListed `json:"listed"`
	// Changes is what it changed, or would change.
	Changes []ReconcileChange `json:"changes"`
	// Unchanged counts the entries the listing agrees with.
	Unchanged int `json:"unchanged"`
	// Skipped is the entries left as they are, and why.
	Skipped []ReconcileSkip `json:"skipped"`
	// NotRepriced is the entries whose data didn't change that weren't
	// re-priced, and why (ReconcileFallbackPrice). They are counted in
	// Unchanged too.
	NotRepriced []ReconcileSkip `json:"not_repriced"`
	// Untracked is the data no open entry stands for, not adopted.
	Untracked []ReconcileUntrackedData `json:"untracked"`
	// Unattributed is the balance chunks of the uploads it judged that no
	// open entry's range holds, counted in their upload's own entry.
	Unattributed []ReconcileUnattributed `json:"unattributed"`
	// Unlocated counts the open entries (in scope) with no location, when no
	// location was given, whose upload no location listed holds and no other
	// open entry of it is recorded under a location: they aren't checked.
	Unlocated int `json:"unlocated"`
	// Unreconciled counts the entries left open in a bucket S3 says doesn't
	// exist (ReconcileBucketNotFound): the command fails on them.
	Unreconciled int `json:"unreconciled"`
	// AdoptionsSaved counts the legacy records whose adoption the write saved
	// with it, as every save of the ledger does.
	AdoptionsSaved int `json:"adoptions_saved,omitempty"`
	// SightingsRecorded counts the first sightings the run records, of data
	// it reports counted by no project's budget, listed so for the first
	// time; SightingsRemoved, those it removes, of data it lists the
	// location of that is gone from there, or counted: an open entry of its
	// upload is recorded there in its class, which --attribute, --adopt or
	// a move opened (AccrualLedger.Sightings).
	SightingsRecorded int `json:"sightings_recorded,omitempty"`
	SightingsRemoved  int `json:"sightings_removed,omitempty"`
	// ListingsRecorded counts the locations whose listing the run records
	// (ListingRecord, #2029): each it listed in full, but one S3 says is
	// missing, and one whose record is of a later listing already, another
	// run's, which stands (#2066 review, round 2). Without --apply, it is
	// those it would, against the record as the run began. It is written
	// beside the ledger, so it is counted apart from Written.
	ListingsRecorded int `json:"listings_recorded,omitempty"`
	// ListingRecordUnread is, for a run without --apply, why the listing
	// record can't be read, and what to do for that cause (unreadListings),
	// so that no listing bounds a move on it, and a run with --apply is
	// refused (#2066 review, L3); "" where it was read, or there is none.
	ListingRecordUnread string `json:"listing_record_unread,omitempty"`
	// measured is, by location, what the run records of its measures there
	// (ListingRecord.Measured, reconcilePlan.measures, #2729).
	measured map[string][]ListingMeasure
}

// ErrListingsNotRecorded is a reconcile with --apply whose ledger was
// written, or had nothing to change, but whose listing record wasn't. The
// report returned with it says what the ledger got (#2066 review, L2).
var ErrListingsNotRecorded = errors.New("the listing record wasn't written")

// ErrMovedAt is a ReconcileRequest.MovedAt the run can't use: without
// Adopt, for an upload whose move this run doesn't find made by S3
// Replication, or doesn't book, or at a time outside its entries' records
// and the snapshot. It is the caller's mistake, so `budget reconcile` exits
// 2 on it.
var ErrMovedAt = errors.New("reconcile: --moved-at")

// ErrAttribute is a ReconcileRequest.Attribute the run can't use: without
// Adopt or a note, or a note without it; for an upload MovedAt dates too;
// for data the run doesn't report counted by no project's budget; at a time
// outside the bound; or for data that isn't adoptable. It is the caller's
// mistake, so `budget reconcile` exits 2 on it.
var ErrAttribute = errors.New("reconcile: --attribute")

// validate reports why r can't be planned, or nil.
func (r ReconcileRequest) validate() error {
	switch {
	case r.At.IsZero():
		return errors.New("reconcile: no snapshot time")
	case r.MinAge < 0:
		return fmt.Errorf("reconcile: a negative minimum age (%s)", r.MinAge)
	case r.Adopt && r.Project == "":
		return errors.New("reconcile: adopting untracked data needs the project to open it in")
	case len(r.MovedAt) > 0 && !r.Adopt:
		return fmt.Errorf("%w dates a move that a run with --adopt books; give --adopt", ErrMovedAt)
	}
	for _, upload := range slices.Sorted(maps.Keys(r.MovedAt)) {
		if upload == "" || r.MovedAt[upload].IsZero() {
			return fmt.Errorf("%w %s=%s names no upload, or no time", ErrMovedAt, upload, r.MovedAt[upload].Format(time.RFC3339))
		}
	}
	if err := r.validateAttribute(); err != nil {
		return err
	}
	listed := make(map[string]ReconcileListing, len(r.Listings))
	for _, l := range r.Listings {
		key, err := canonicalLocation(l.Location)
		switch {
		case err != nil:
			return fmt.Errorf("reconcile: %w", err)
		case key == "":
			return errors.New("reconcile: a listing names no location")
		}
		if _, dup := listed[key]; dup {
			return fmt.Errorf("reconcile: location %q is listed twice", key)
		}
		for _, id := range slices.Sorted(maps.Keys(l.Uploads)) {
			if why := chunksWithin(l.Uploads[id].Data, l.Uploads[id].Rebalance); why != "" {
				return fmt.Errorf("reconcile: upload %q under %q: %s", id, key, why)
			}
		}
		listed[key] = l
	}
	for _, g := range r.Given {
		key, err := canonicalLocation(g)
		switch {
		case err != nil:
			return fmt.Errorf("reconcile: %w", err)
		case key == "":
			return errors.New("reconcile: a location given is empty")
		}
		if _, ok := listed[key]; !ok {
			return fmt.Errorf("reconcile: location %q was given but not listed", key)
		}
	}
	if len(r.Unlisted) > 0 && r.Project == "" {
		return errors.New("reconcile: a run of every project lists every location, or stops")
	}
	for _, u := range r.Unlisted {
		key, err := canonicalLocation(u)
		switch {
		case err != nil:
			return fmt.Errorf("reconcile: %w", err)
		case key == "":
			return errors.New("reconcile: a location not listed is empty")
		}
		if _, ok := listed[key]; ok {
			return fmt.Errorf("reconcile: location %q is listed, and named not listed", key)
		}
	}
	for _, b := range r.BucketsGone {
		var inBucket, missing bool
		for key, l := range listed {
			if bucket, _, _ := ParseLocation(key); bucket == b {
				inBucket, missing = true, missing || l.BucketMissing
			}
		}
		switch {
		case !inBucket:
			return fmt.Errorf("reconcile: bucket %q is named gone, but no location listed is in it", b)
		case !missing:
			return fmt.Errorf("reconcile: bucket %q is named gone, but S3 listed it", b)
		}
	}
	return nil
}

// validateAttribute reports why r's Attribute and Note can't be planned:
// Attribute without Adopt, or a note; a note without Attribute, which
// nothing would record; one given twice, or naming no upload, class or
// time; or one of an upload MovedAt dates too, since --moved-at is for data
// whose it is a run can tell, and --attribute for data no run can.
func (r ReconcileRequest) validateAttribute() error {
	switch {
	case len(r.Attribute) == 0 && r.Note != "":
		return fmt.Errorf("%w: --note says why --attribute is given, and this run is given none, so nothing would record it", ErrAttribute)
	case len(r.Attribute) == 0:
		return nil
	case !r.Adopt:
		return fmt.Errorf("%w attributes data to the run's project, which a run with --adopt does; give --adopt", ErrAttribute)
	}
	if err := validateNote(r.Note); err != nil {
		return fmt.Errorf("%w: --note: %v", ErrAttribute, err)
	}
	seen := map[[2]string]bool{}
	for _, a := range r.Attribute {
		if a.UploadID == "" || strings.TrimSpace(a.Class) == "" || a.At.IsZero() {
			return fmt.Errorf("%w %s names no upload, no class, or no time", ErrAttribute, a.arg())
		}
		k := [2]string{a.UploadID, normClass(a.Class)}
		if seen[k] {
			return fmt.Errorf("%w %s:%s is given twice", ErrAttribute, k[0], k[1])
		}
		seen[k] = true
		if at, ok := r.MovedAt[a.UploadID]; ok {
			return fmt.Errorf("%w %s: --moved-at %s is given for the same upload: --moved-at dates data whose it is a run can tell, "+
				"and --attribute data whose it is no run can tell; give one", ErrAttribute, a.arg(), movedAtArg(a.UploadID, at))
		}
	}
	return nil
}

// quoted is each of ss quoted (%q), as reconcile names what a listing or a
// ledger gave it.
func quoted(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = strconv.Quote(s)
	}
	return out
}

// reconcileID is the id of a close or an entry reconcile writes: a hash of
// what it is of and the snapshot, so a re-plan of the same snapshot writes
// the same ids.
func reconcileID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{"reconcile"}, parts...), "\x00")))
	return hex.EncodeToString(sum[:16])
}

// normClass is a storage class's name as S3 lists it: upper case, '_' for
// '-', STANDARD for none.
func normClass(s string) string {
	if s = strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(s)), "-", "_"); s != "" {
		return s
	}
	return string(config.StorageClassStandard)
}

// listedClass is the class e's data is listed in: its recorded class when
// CargoShip doesn't model it, else its class.
func (e *AccrualEntry) listedClass() string {
	return normClass(cmp.Or(e.RecordedClass, string(e.Class)))
}

// openSize is what e stores once its closes apply, and whether any of it is
// still stored.
func (e *AccrualEntry) openSize() (bytes, objects int64, open bool) {
	spans, _ := e.timeline()
	if len(spans) == 0 {
		return 0, 0, false
	}
	last := spans[len(spans)-1]
	if !last.to.IsZero() {
		return 0, 0, false
	}
	return last.bytes, last.objects, true
}

// measured reports whether e's open size is in stored bytes, as a listing
// measures them: its stored size was measured (#1702), or a partial close
// (whose listing it then accrues on) has applied. A raw-basis entry's isn't,
// and a close in raw bytes (AccrualClose.Raw) leaves it so (#2115 review).
func (e *AccrualEntry) measured() bool {
	return e.StoredBytes > 0 || slices.ContainsFunc(e.Closes, func(c AccrualClose) bool { return !c.Whole && !c.Raw })
}

// lastSeen is the last time the ledger knows e's data was stored: its start,
// or the listing of a partial close or a re-pricing, which a reconcile
// writes only where it lists the data (resize, repriced).
func (e *AccrualEntry) lastSeen() time.Time {
	seen := e.recordedAt().UTC() // #2199: a resume's, at its record
	for _, c := range e.Closes {
		if !c.Whole && c.At.After(seen) {
			seen = c.At.UTC()
		}
	}
	for _, r := range e.Repricings {
		if r.At.After(seen) {
			seen = r.At.UTC()
		}
	}
	return seen
}

// written is the latest the ledger knows e's data was written: its Start,
// since an upload, sync, balance or resume records its entries once their
// data is stored, or a correction since that found more of it stored than e
// counted, in objects, or in bytes where e was measured (resize). A
// re-pricing, or a correction that found less, saw nothing new written
// (#1979 review, round 3).
func (e *AccrualEntry) written() time.Time {
	at := e.recordedAt().UTC() // #2199: a resume's, at its record
	bytes, objects, measured := e.PricedBytes(), e.Objects, e.StoredBytes > 0
	for _, c := range e.orderedCloses() {
		_, _, leftBytes, leftObjects, ok := c.split(bytes, objects)
		if !ok {
			continue
		}
		if !c.Whole && (objects > 0 && leftObjects > objects || measured && leftBytes > bytes) {
			at = latest(at, c.At.UTC())
		}
		bytes, objects, measured = leftBytes, leftObjects, measured || !c.Whole && !c.Raw
	}
	return at
}

// recentAt reports whether e was recorded, or closed, at or after cutoff.
func (e *AccrualEntry) recentAt(cutoff time.Time) bool {
	return !e.recordedAt().Before(cutoff) || e.closedSince(cutoff) // #2199: a resume's, at its record
}

// closedSince reports whether e has a close, whole or partial, at or after
// cutoff.
func (e *AccrualEntry) closedSince(cutoff time.Time) bool {
	return slices.ContainsFunc(e.Closes, func(c AccrualClose) bool { return !c.At.Before(cutoff) })
}

// earlyDeletionBy is the early-deletion charge e's close id books, and no
// other close's booked at the same instant (#2058 review, round 4).
func (e *AccrualEntry) earlyDeletionBy(id string) pricelist.Amount {
	_, charges := e.timeline()
	var a pricelist.Amount
	for _, c := range charges {
		if c.close == id {
			a = a.Plus(c.amount)
		}
	}
	return a
}

// reconcileGroup is the live entries of one upload under one location
// listed.
type reconcileGroup struct {
	listing int
	upload  string
	entries []int
	// byID marks the entries with no location matched to it by upload ID.
	byID map[int]bool
}

// reconcilePlan is planReconcile's state.
type reconcilePlan struct {
	req    ReconcileRequest
	at     time.Time
	cutoff time.Time
	out    AccrualLedger
	rep    ReconcileReport
	open   func(*AccrualEntry)
	// reprice is the rate an entry whose data didn't change accrues at from
	// the snapshot (accrualPricer.repricing), or why it can't be re-priced;
	// nil re-prices nothing.
	reprice func(*AccrualEntry, time.Time) (AccrualRate, string)
	keys    []string // each listing's canonical location
	gone    map[string]bool
	// unlisted is the locations not listed (ReconcileRequest.Unlisted),
	// sorted.
	unlisted []string
	// given is the listings of the locations given (--location).
	given map[int]bool
	// holders is, for each upload, the locations listed that hold any of
	// its data, counted or not (ListedUpload.Held), sorted.
	holders map[string][]string
	// sited is, for each upload, the locations an open entry of it is
	// recorded under, listed or not.
	sited map[string][]string
	// byKey is each listing's index, by its canonical location.
	byKey map[string]int
	// loose is, for each upload, its open entries with no location that no
	// group holds: ambiguous or not found, so any copy listed may be theirs.
	loose map[string][]int
	// opened is, for each upload, its open entries, each as project and
	// canonical location ("" for none).
	opened map[string][][2]string
	// moved is the data under each listing, by upload, that open entries
	// recorded where none of the upload is stored may stand for, but count
	// less than (movedElsewhere).
	moved map[[2]string][]standing
	// others is, in a run with a project, the listings only another
	// project's open entries are recorded under, which no location given
	// names: listed so that the run judges its entries on what every
	// location holds, as a run of every project does (#1969 review, round
	// 4), but not where it adopts data that isn't its project's.
	others map[string]bool
	// tracked is the uploads under each listing an open entry stands for,
	// or that are left for a later run.
	tracked map[[2]string]bool
	// moves is, in a run with Adopt, each upload moved from where the run's
	// project's open entries of it are recorded (movedElsewhere), by upload:
	// the run closes them and adopts the data where it is now, as S3 bills
	// a move, when it can (planMoves, #1979). moveOrder is their uploads in
	// the order found.
	moves     map[string][]*reconcileMove
	moveOrder []string
	// movedTo is, by location and upload, the moved uploads' data the run
	// adopts in place of their entries (moved_opened).
	movedTo map[[2]string]*movedData
	// waiting is, by location and upload, and by project, the data of a
	// move of that project's entries that waits for its upload's data
	// elsewhere (moveWait), which isn't adopted then.
	waiting map[[2]string]map[string]moveWait
	// groups is every group, by canonical location and upload, and
	// candidates each one's movedCandidates, found before any is reconciled.
	groups     map[[2]string]*reconcileGroup
	candidates map[[2]string][]string
	// claims is, by location listed and upload, the open entries of the
	// upload, in any project, recorded or matched where none of it is
	// stored, that may have been moved there (movedCandidates): whose data
	// there may be, class by class (owner, #1979 review, round 2).
	claims map[[2]string][]standing
	// claimed is, by location and upload, the data in a class none of the
	// open entries recorded there is in, which a moved entry of another
	// project may stand for (claims), so it isn't opened there
	// (class_opened), but reported (untracked).
	claimed map[[2]string]map[string]ListedClass
	// here is, by location listed and upload, the open entries recorded or
	// matched there none, or less, of whose data is in their class there
	// now, found before any group is reconciled: each one's data may be in
	// another class there now (claimants, #1979 review, rounds 2 and 3).
	here map[[2]string]map[int]bool
	// replicas is, by location and upload, and by class, why the data
	// there of a move made by S3 Replication isn't adopted
	// (ReconcileReplica).
	replicas map[[2]string]map[string]string
	// closedReps is, by location and upload, the data there that may be a
	// copy made by S3 Replication of what the upload's entries elsewhere,
	// all closed, stood for (closedReplicaOf), found before any group is
	// reconciled; closedDated is when --moved-at dates such a copy, by
	// upload, once planMoves has checked it.
	closedReps  map[[2]string]*closedReplica
	closedDated map[string]time.Time
	// closedRecent is the uploads, by upload ID, whose data isn't adopted
	// under any listing (untracked): those with an entry closed, whole or in
	// part, within MinAge of the snapshot, or closed and recorded within it,
	// whatever its location (none, another, or one that doesn't parse,
	// #1903). The listing may predate the delete, prune or scuttle that
	// closed it, and that entry may be the one that stood for the data;
	// adopting it would book its minimum again (#1892 review).
	closedRecent map[string]bool
	// attrs is the Attribute given, by upload and class (as S3 lists it),
	// and attrUsed those the run found data to attribute (#2036).
	attrs    map[[2]string]ReconcileAttribute
	attrUsed map[[2]string]bool
}

// planReconcile returns l with req's listings reconciled into it at req.At,
// and the report of what changed. open prices an entry reconcile opens
// (accrualPricer.reconciled), and reprice an entry it re-prices
// (accrualPricer.repricing; nil re-prices none). It changes nothing in l.
func planReconcile(l AccrualLedger, req ReconcileRequest, open func(*AccrualEntry),
	reprice func(*AccrualEntry, time.Time) (AccrualRate, string)) (AccrualLedger, ReconcileReport, error) {
	if err := req.validate(); err != nil {
		return AccrualLedger{}, ReconcileReport{}, err
	}
	at := req.At.UTC()
	p := &reconcilePlan{
		req: req, at: at, cutoff: at.Add(-req.MinAge), out: l.clone(), open: open, reprice: reprice,
		rep: ReconcileReport{At: at, Listed: []ReconcileListed{}, Changes: []ReconcileChange{},
			Skipped: []ReconcileSkip{}, NotRepriced: []ReconcileSkip{}, Untracked: []ReconcileUntrackedData{},
			Unattributed: []ReconcileUnattributed{}},
		gone:         map[string]bool{},
		holders:      map[string][]string{},
		sited:        map[string][]string{},
		loose:        map[string][]int{},
		opened:       map[string][][2]string{},
		moved:        map[[2]string][]standing{},
		others:       map[string]bool{},
		tracked:      map[[2]string]bool{},
		closedRecent: map[string]bool{},
		moves:        map[string][]*reconcileMove{},
		movedTo:      map[[2]string]*movedData{},
		waiting:      map[[2]string]map[string]moveWait{},
		claims:       map[[2]string][]standing{},
		claimed:      map[[2]string]map[string]ListedClass{},
		candidates:   map[[2]string][]string{},
		here:         map[[2]string]map[int]bool{},
		replicas:     map[[2]string]map[string]string{},
		closedReps:   map[[2]string]*closedReplica{},
		closedDated:  map[string]time.Time{},
		attrs:        map[[2]string]ReconcileAttribute{},
		attrUsed:     map[[2]string]bool{},
	}
	for _, a := range req.Attribute {
		a.Class, a.At = normClass(a.Class), a.At.UTC()
		p.attrs[[2]string{a.UploadID, a.Class}] = a
	}
	for _, b := range req.BucketsGone {
		p.gone[b] = true
	}
	byKey := make(map[string]int, len(req.Listings))
	for i, ls := range req.Listings {
		key, _ := canonicalLocation(ls.Location) // validate parsed it
		p.keys = append(p.keys, key)
		byKey[key] = i
		p.rep.Listed = append(p.rep.Listed, ReconcileListed{Location: key, Uploads: len(ls.Uploads), BucketMissing: ls.BucketMissing})
		// A listing holds an upload that stores data there, counted or not
		// (ListedUpload.Held).
		for id, u := range ls.Uploads {
			if u.Held() {
				p.holders[id] = append(p.holders[id], key)
			}
		}
	}
	p.byKey = byKey
	for _, h := range p.holders {
		slices.Sort(h)
	}
	for _, u := range req.Unlisted {
		key, _ := canonicalLocation(u)
		p.unlisted = append(p.unlisted, key)
	}
	slices.Sort(p.unlisted)
	p.unlisted = slices.Compact(p.unlisted)
	for _, key := range p.unlisted {
		p.rep.Listed = append(p.rep.Listed, ReconcileListed{Location: key, Denied: true})
	}
	p.given = map[int]bool{}
	for _, g := range req.Given {
		key, _ := canonicalLocation(g)
		p.given[byKey[key]] = true
	}

	groups := map[[2]string]*reconcileGroup{}
	group := func(li int, upload string) *reconcileGroup {
		k := [2]string{p.keys[li], upload}
		if g, ok := groups[k]; ok {
			return g
		}
		g := &reconcileGroup{listing: li, upload: upload, byID: map[int]bool{}}
		groups[k] = g
		return g
	}
	// The entries with a location are grouped first, so that an entry with
	// none is grouped with its upload's (#1926).
	var unlocated []int
	sited := p.sited
	own := map[string]bool{} // each location's open entries: whether one is the project's
	for _, i := range p.out.live() {
		e := &p.out.Entries[i]
		if e.Origin == AccrualCarried {
			continue // stands for trimmed records, not an upload
		}
		_, _, isOpen := e.openSize()
		if e.closedSince(p.cutoff) || !isOpen && e.recentAt(p.cutoff) {
			p.closedRecent[e.UploadID] = true
		}
		if e.Location == "" {
			if isOpen {
				p.opened[e.UploadID] = append(p.opened[e.UploadID], [2]string{e.Project, ""})
			}
			unlocated = append(unlocated, i)
			continue
		}
		key, err := canonicalLocation(e.Location)
		if err != nil {
			if isOpen && (req.Project == "" || e.Project == req.Project) {
				p.skip(e, "", ReconcileBadLocation, err.Error())
			}
			continue
		}
		if isOpen {
			p.opened[e.UploadID] = append(p.opened[e.UploadID], [2]string{e.Project, key})
			own[key] = own[key] || e.Project == req.Project
		}
		if isOpen && !slices.Contains(sited[e.UploadID], key) {
			sited[e.UploadID] = append(sited[e.UploadID], key)
		}
		if li, ok := byKey[key]; ok {
			g := group(li, e.UploadID)
			g.entries = append(g.entries, i)
		}
	}
	for key, mine := range own {
		if li, ok := byKey[key]; ok && req.Project != "" && !mine && !p.given[li] {
			p.others[key] = true
		}
	}
	// An entry with no location is matched by its upload ID to the locations
	// its upload's open entries are recorded under, and to every location
	// listed that holds its upload, as a deletion matches it (#1913). Under
	// more than one, which copy it stands for can't be told. Under exactly
	// one, it is grouped with the upload's entries there, whatever its
	// project, so the upload's data is divided among all of them, or left as
	// mixed_projects: when the listing there holds its upload, or a
	// --location names it. A sibling's location alone doesn't close it as
	// gone, since none of its upload being listed there says nothing of
	// where it is (#1969 review).
	for _, i := range unlocated {
		e := &p.out.Entries[i]
		_, _, isOpen := e.openSize()
		inScope := req.Project == "" || e.Project == req.Project
		found := slices.Clone(sited[e.UploadID])
		for _, key := range p.holders[e.UploadID] {
			if !slices.Contains(found, key) {
				found = append(found, key)
			}
		}
		slices.Sort(found)
		li, listed, confirmed := 0, false, false
		if len(found) == 1 {
			li, listed = byKey[found[0]]
			confirmed = listed && (p.given[li] || slices.Contains(p.holders[e.UploadID], found[0]))
		}
		if isOpen && !confirmed {
			p.loose[e.UploadID] = append(p.loose[e.UploadID], i)
		}
		switch {
		case confirmed:
			g := group(li, e.UploadID)
			g.entries = append(g.entries, i)
			g.byID[i] = true
		case !isOpen || !inScope:
		case len(found) > 1:
			p.skip(e, "", ReconcileAmbiguous, "it has no location, and its upload is under, or recorded under, each of "+strings.Join(quoted(found), ", ")+"; it stays open")
		case len(found) == 1:
			p.skip(e, "", ReconcileNotFound, p.unconfirmed(found[0], listed, li))
		case len(p.given) == 0:
			p.rep.Unlocated++
		default:
			p.skip(e, "", ReconcileNotFound, "it has no location, and its upload isn't under any location listed; it stays open")
		}
	}
	keys := slices.SortedFunc(maps.Keys(groups), func(a, b [2]string) int {
		return cmp.Or(cmp.Compare(byKey[a[0]], byKey[b[0]]), strings.Compare(a[1], b[1]))
	})
	// Where each upload may have been moved, and by whose entries, is known
	// before any group is reconciled, whatever the run's project, so that a
	// location's data is attributed alike in every run (#1979 review, round
	// 2).
	p.groups = groups
	for _, k := range keys {
		g := groups[k]
		open := p.openOf(g)
		p.here[k] = p.hereOf(g, open)
		p.candidates[k] = p.movedCandidates(g, open)
		for _, to := range p.candidates[k] {
			for _, i := range open {
				p.claims[[2]string{to, g.upload}] = append(p.claims[[2]string{to, g.upload}], standing{entry: i, at: k[0], moved: true})
			}
		}
	}
	// A copy made by S3 Replication isn't dated by its listing after its
	// entries elsewhere are closed either, as a run that didn't list where it
	// is now closes them (#1979 review, round 3, point 3).
	byUpload := map[string][]int{}
	for i := range p.out.Entries {
		byUpload[p.out.Entries[i].UploadID] = append(byUpload[p.out.Entries[i].UploadID], i)
	}
	for li, ls := range req.Listings {
		for _, upload := range slices.Sorted(maps.Keys(ls.Uploads)) {
			if cr := p.closedReplicaOf(li, upload, byUpload[upload]); cr != nil {
				p.closedReps[[2]string{p.keys[li], upload}] = cr
			}
		}
	}
	for _, k := range keys {
		if err := p.reconcileUpload(groups[k]); err != nil {
			return AccrualLedger{}, ReconcileReport{}, err
		}
	}
	if err := p.planMoves(); err != nil {
		return AccrualLedger{}, ReconcileReport{}, err
	}
	if err := p.untracked(); err != nil {
		return AccrualLedger{}, ReconcileReport{}, err
	}
	if err := p.unusedAttributes(); err != nil {
		return AccrualLedger{}, ReconcileReport{}, err
	}
	p.sweepSightings()
	p.rep.measured = p.measures()
	if err := p.out.Validate(); err != nil {
		return AccrualLedger{}, ReconcileReport{}, fmt.Errorf("reconcile: %w", err)
	}
	return p.out, p.rep, nil
}

// skip reports e left as it is under location (its own when ""), for code's
// reason.
func (p *reconcilePlan) skip(e *AccrualEntry, location string, code ReconcileCode, reason string) {
	p.rep.Skipped = append(p.rep.Skipped, ReconcileSkip{
		Code: code, Project: e.Project, UploadID: e.UploadID, Location: cmp.Or(location, e.Location),
		Class: e.listedClass(), EntryID: e.ID, Reason: reason,
	})
}

// unconfirmed is why an entry with no location, whose upload's other entries
// are recorded under key alone, and which nothing listed confirms is there,
// stays open: listed (as listing li) or not.
func (p *reconcilePlan) unconfirmed(key string, listed bool, li int) string {
	why := "which this run doesn't list"
	switch {
	case listed && p.req.Listings[li].BucketMissing:
		why = "in a bucket S3 says doesn't exist"
	case listed:
		why = "where none of its upload is listed, which alone doesn't close it"
	}
	return fmt.Sprintf("it has no location, and its upload's other entries are recorded under %q, %s; it stays open: --location %s checks it there", key, why, key)
}

// reconcileUpload reconciles g's entries with what its listing found of its
// upload.
func (p *reconcilePlan) reconcileUpload(g *reconcileGroup) error {
	ls := p.req.Listings[g.listing]
	key := p.keys[g.listing]
	u, listed := ls.Uploads[g.upload]
	if len(u.CountedBeside) > 0 { // #2768: only what its entries are known to count
		if u.Counted = p.besideCounted(key, g.entries, u.CountedBeside); len(u.Counted) == 0 {
			u.CountedAt = ""
		}
	}
	nested := u.Nested
	if !listed {
		nested = ls.Nested[g.upload] // #2718 review, round 2
	}
	var open []int
	projects := map[string]bool{}
	recent := false
	for _, i := range g.entries {
		e := &p.out.Entries[i]
		recent = recent || e.recentAt(p.cutoff)
		if _, _, ok := e.openSize(); ok {
			open = append(open, i)
			projects[e.Project] = true
		}
	}
	if len(open) == 0 {
		// What is listed is untracked, and not adopted if an entry of it was
		// recorded or closed within MinAge (closedRecent).
		return nil
	}
	p.tracked[[2]string{key, g.upload}] = true
	bucket, _, _ := ParseLocation(key)
	elsewhere, covered := p.movedElsewhere(g, open)
	if p.req.Project != "" && !projects[p.req.Project] {
		return nil
	}
	if recent {
		for _, i := range open {
			p.skip(&p.out.Entries[i], key, ReconcileRecent, fmt.Sprintf(
				"its upload was recorded, or an entry of it closed, within %s of the snapshot; reconcile it again later", p.req.MinAge))
		}
		return nil
	}
	// The entries this run may change: with a project, only its entries.
	scoped := open
	if p.req.Project != "" {
		scoped = slices.DeleteFunc(slices.Clone(open), func(i int) bool { return p.out.Entries[i].Project != p.req.Project })
	}
	// An upload none of which is stored here is closed whole, entry by
	// entry, whichever stands for what: so also when its entries are in more
	// than one project, which would otherwise accrue for ever (#1913
	// review). Not while a location this run lists holds it that none of its
	// open entries is recorded under: it may have been moved there, and these
	// entries stand for it (#1969 review, movedElsewhere). A run with --adopt
	// closes them and adopts the data there, as S3 bills a move, when it can
	// (planMoves, #1979).
	switch {
	case ls.BucketMissing && !p.gone[bucket]:
		for _, i := range scoped {
			p.rep.Unreconciled++
			p.skip(&p.out.Entries[i], key, ReconcileBucketNotFound, fmt.Sprintf(
				"S3 says bucket %q doesn't exist, which a wrong endpoint also answers; it stays open, unless --bucket-gone %q confirms the bucket is gone", bucket, bucket))
		}
		return nil
	case len(elsewhere) > 0:
		where := fmt.Sprintf("its upload is stored under %s, not under %q, where it is recorded", strings.Join(quoted(elsewhere), ", "), key)
		if ls.BucketMissing {
			where += fmt.Sprintf(", whose bucket %q is gone, as S3 answered and you confirmed (--bucket-gone)", bucket)
		}
		// A location the run couldn't list may hold the upload too, and
		// these entries may stand for it there. Every run decides the move
		// once every group is reconciled (planMoves): one with --adopt books
		// it, and the others report it, as a move, or as one made by S3
		// Replication, which a listing can't date (#1979 review, round 3).
		if p.req.Adopt && p.heldUnlisted(scoped, key, where) {
			return nil
		}
		if _, ok := p.moves[g.upload]; !ok {
			p.moveOrder = append(p.moveOrder, g.upload)
		}
		p.moves[g.upload] = append(p.moves[g.upload], &reconcileMove{at: key, entries: scoped, to: elsewhere, where: where, covered: covered,
			nested: nested})
		return nil
	case ls.BucketMissing:
		// An entry with no location isn't given one in a bucket S3 says is
		// missing: it is closed as recorded.
		why := fmt.Sprintf("bucket %q is gone, as S3 answered and you confirmed (--bucket-gone)", bucket)
		if p.heldUnmeasured(g.upload, projects, scoped, key, why) || p.heldUnlisted(scoped, key, why) {
			return nil
		}
		for _, i := range scoped {
			p.closeWhole(i, ReconcileBucketGone, why)
			if c := &p.rep.Changes[len(p.rep.Changes)-1]; c.Location == "" {
				c.Location = key
			}
		}
		return nil
	}
	located := fmt.Sprintf("its upload was found under %q by its upload ID", key)
	if !listed {
		located = fmt.Sprintf("its upload's other entries are recorded under %q, which --location names", key)
	}
	for _, i := range scoped {
		if g.byID[i] {
			e := &p.out.Entries[i]
			e.Location = key
			p.change(e, ReconcileLocated, nil, located)
		}
	}
	switch {
	case !listed || len(u.Data) == 0:
		// #2539: what its manifest here would say of its files is known:
		// they are counted where FilesAt says.
		if listed && (u.Manifest || u.Other > 0 || u.Unmeasured != "") && (u.FilesAt == "" || u.Unmeasured != "") {
			why := cmp.Or(u.Unmeasured, manifestOnlyAt(key, g.upload))
			for _, i := range scoped {
				p.skip(&p.out.Entries[i], key, ReconcileManifestOnly, why)
			}
			return nil
		}
		// #2480: what of the upload is stored here is counted where its
		// other entries are, which stand for it too: an entry of it here in
		// a class that is counted there isn't gone. #2496 review: nor is one
		// in another class, while the entries here count no more than is
		// counted there: a lifecycle rule moved what they counted.
		if listed && u.CountedAt != "" {
			only := p.countedOnly(scoped, nil, u.Counted)
			var rest []int
			for _, i := range scoped {
				if counted, twice := u.Counted[p.out.Entries[i].listedClass()]; twice || only {
					if only {
						counted = sumListed(u.Counted)
					}
					p.countedTwice(i, ListedClass{}, true, counted, func(more bool) string { return countedTwiceDetail(key, u, more) })
					continue
				}
				rest = append(rest, i)
			}
			if len(rest) == 0 {
				return nil
			}
			scoped = rest
		}
		why := fmt.Sprintf("none of its upload's objects is stored under %q", key)
		if u.FilesAt != "" {
			why = fmt.Sprintf("none of its upload's data is stored under %q, but its manifests: its files under %q are counted by its "+
				"entry there, and its entries here stood for its own data here, which was deleted", key, u.FilesAt)
		}
		if p.heldUnmeasured(g.upload, projects, scoped, key, why) || p.heldUnlisted(scoped, key, why) {
			return nil
		}
		for _, i := range scoped {
			p.closeGone(i, key, why, nested)
		}
		return nil
	}
	// What is listed is divided among the entries by class, which can't be
	// done across projects.
	if len(projects) > 1 {
		names := slices.Sorted(maps.Keys(projects))
		for _, i := range open {
			p.skip(&p.out.Entries[i], key, ReconcileMixedProjects, "its upload's open entries are in more than one project ("+strings.Join(quoted(names), ", ")+")")
		}
		return nil
	}
	project := slices.Collect(maps.Keys(projects))[0]
	// What is listed is divided by class and cohort (cohort.go): a balance's
	// chunks are its entry's, the rest the upload's own.
	entries := make([]*AccrualEntry, 0, len(open))
	for _, i := range open {
		entries = append(entries, &p.out.Entries[i])
	}
	ranges := cohortRanges(entries)
	data, unattributed := splitListed(u.Data, u.Rebalance, ranges)
	if unattributed.Objects > 0 {
		p.rep.Unattributed = append(p.rep.Unattributed, ReconcileUnattributed{
			Location: key, UploadID: g.upload, Bytes: unattributed.Bytes, Objects: unattributed.Objects,
			Reason: "chunk-rebalance objects no balance entry's range holds: a balance that recorded none (one before v0.52.0, " +
				"or one with no budget store), or one whose manifest wasn't stored, whose chunks no manifest names; they are " +
				"counted in the upload's entry of its own data",
		})
	}
	byGroup := map[classCohort][]int{}
	for _, i := range open {
		e := &p.out.Entries[i]
		k := classCohort{class: e.listedClass(), cohort: e.cohort()}
		byGroup[k] = append(byGroup[k], i)
	}
	held := p.heldClasses(key, g.upload)
	here := p.here[[2]string{key, g.upload}]
	only := u.CountedAt != "" && p.countedOnly(open, u.Data, u.Counted) // #2480, #2496 review
	beside := p.countedBeside(byGroup, data)                            // #2532
	for _, i := range open {
		e := &p.out.Entries[i]
		k := classCohort{class: e.listedClass(), cohort: e.cohort()}
		pair, paired := beside[k]
		if len(byGroup[k]) > 1 && !paired {
			p.skip(e, key, ReconcileSharedClass, fmt.Sprintf("another open entry of its upload is in %q, so which of the data listed there is whose can't be told", k))
			continue
		}
		// Its data may be in another class here now, which another
		// project's entries may stand for (owner): closing or correcting it
		// would leave its share to that project, or to no one (#1979 review,
		// rounds 2 and 3).
		if here[i] {
			if classes, names := p.contested(key, g.upload, e.Project); len(classes) > 0 {
				_, inClass := u.Data[k.class]
				p.skip(e, key, ReconcileMixedProjects, heldOpen(e, key, k.class, inClass, classes, names))
				continue
			}
		}
		// #2532: what the entry reconcile opened beside it counts is a count
		// made twice.
		if paired && i == pair.record {
			id := p.out.Entries[pair.reconciled].ID
			p.countedTwice(i, ListedClass{}, true, pair.counted, func(more bool) string { return countedBesideDetail(id, k.class, more) })
			continue
		}
		m, ok := data[k]
		// #2480: what of its class is counted where the upload's other
		// entries are, which stand for it too, wasn't deleted, nor moved to
		// another class. #2496 review: nor what of another class it counts,
		// while the entries here count beyond what is listed here no more
		// than is counted there, in any class (countedOnly): a lifecycle
		// rule moved it.
		if counted, twice := u.Counted[k.class]; (twice || only) && u.CountedAt != "" && k.cohort == "" {
			if only {
				counted = sumListed(u.Counted)
			}
			bytes, objects, _ := e.openSize()
			if !ok || m.Bytes < bytes || m.Objects < objects {
				p.countedTwice(i, m, !ok, counted, func(more bool) string { return countedTwiceDetail(key, u, more) })
				continue
			}
		}
		// #2694: the objects of uploads nested in its root are their own
		// entries', and left out of m. A cut by those the listing record
		// proves it counted is a count made twice (#2729); one by those it
		// may have counted is booked as deleted, which errs high, and the
		// reason names them.
		var note string
		if k.cohort == "" { // a balance's chunks are its upload's own
			counted, rest := p.nestedCounted(e, key, u.Nested)
			if !p.closeNestedCounted(i, key, counted) {
				continue
			}
			note = nestedNote(e, rest)
		}
		if ok {
			p.resize(i, m, note)
		} else {
			p.closeWhole(i, ReconcileClassClosed, classClosedDetail(k, e.Chunks, data)+note)
		}
	}
	region := cmp.Or(p.out.Entries[open[0]].Region, ls.Region)
	for _, k := range slices.SortedFunc(maps.Keys(data), compareClassCohort) {
		if _, ok := byGroup[k]; ok {
			continue
		}
		// A copy made by S3 Replication of what the upload's closed entries
		// elsewhere stood for isn't opened here as new (closedReplicaOf): it
		// is reported, or dated by --moved-at (untracked).
		if cr := p.closedReps[[2]string{key, g.upload}]; cr != nil && cr.classes[k.class] {
			continue
		}
		// Data in a class none of the entries here is in may be another
		// project's: moved here, which its moved entry stands for, or what
		// its entry with no location stands for. Where the upload's entries
		// are in more than one project, it is opened here only if it is this
		// project's by its class (owner), and otherwise reported (#1979
		// review, rounds 2 and 3).
		if !held[k.class] {
			if owner, _ := p.owner(key, g.upload, k.class); owner != project {
				at := [2]string{key, g.upload}
				if p.claimed[at] == nil {
					p.claimed[at] = map[string]ListedClass{}
				}
				c := p.claimed[at][k.class]
				p.claimed[at][k.class] = ListedClass{Bytes: c.Bytes + data[k].Bytes, Objects: c.Objects + data[k].Objects}
				continue
			}
		}
		detail := fmt.Sprintf("its upload's data in %q, which none of its entries is in", k.class)
		if k.cohort != "" {
			detail = fmt.Sprintf("its balance chunks %s in %q, which none of that balance's entries is in", rangeOf(ranges, k.cohort), k.class)
		}
		if err := p.openEntry(project, g.upload, key, region, k.class, data[k], ReconcileClassOpened, detail, rangeOf(ranges, k.cohort)); err != nil {
			return err
		}
	}
	return nil
}

// heldOpen is why e, an entry under key in class, none or less of whose
// upload's data there is in it now (inClass: less), isn't closed or
// corrected: its data there in classes, which none of the entries there is
// in, may be what entries of names (the projects) stand for. That data is
// no one project's by its class, since the entry itself may stand for any
// of it (owner), so no run books it: the entry stays open while it is
// listed so (#1979 review, round 3, point 4), or until it is re-attributed
// by hand to the project whose data it is (#2036), whose runs then book it.
func heldOpen(e *AccrualEntry, key, class string, inClass bool, classes, names []string) string {
	what := fmt.Sprintf("none of its upload's data here is in %q now", class)
	if inClass {
		what = fmt.Sprintf("less of its upload's data here is in %q now than it counts", class)
	}
	others := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == e.Project })
	return fmt.Sprintf("%s, and its upload's data here in %s, which none of its entries here is in, may be what entries of %s stand for, "+
		"so whether its data is in another class now can't be told, and no run books that data, which is no one project's by its class: "+
		"it stays open, counted at its recorded rate, which errs high where a lifecycle rule moved its data into a colder class, as one "+
		"does, and low where a copy moved it into a dearer one, for as long as that data is listed here so. Where its data is another "+
		"project's now, re-attributing it by hand ends the hold, and that project's next run books the data here: budget entry reattribute "+
		"%q --to PROJECT --upload %q --location %q --class %q --at TIME --note TEXT, PROJECT being that project (of %s), and TIME when "+
		"its data became that project's",
		what, strings.Join(quoted(classes), ", "), strings.Join(quoted(names), ", "),
		e.Project, e.UploadID, key, class, strings.Join(quoted(others), ", "))
}

// classClosedDetail says why reconcile closes an entry of k whose data, as
// split by cohort, isn't listed in its class now: of the upload's own data,
// where the upload's data is; of a balance's chunks (r), where those are.
func classClosedDetail(k classCohort, r *ChunkRange, data map[classCohort]ListedClass) string {
	var where []string
	for d := range data {
		if d.cohort == k.cohort {
			where = append(where, d.class)
		}
	}
	slices.Sort(where)
	switch {
	case k.cohort == "" && len(where) == 0:
		return fmt.Sprintf("none of its upload's own data is in %q now; what is stored is balance chunks", k.class)
	case k.cohort == "":
		return fmt.Sprintf("none of its upload is in %q now; it is in %s", k.class, strings.Join(quoted(where), ", "))
	case len(where) == 0:
		return fmt.Sprintf("none of its balance chunks %s is stored now", r)
	}
	return fmt.Sprintf("none of its balance chunks %s is in %q now; they are in %s", r, k.class, strings.Join(quoted(where), ", "))
}

// closeWhole closes entry i whole at the snapshot.
func (p *reconcilePlan) closeWhole(i int, code ReconcileCode, detail string) {
	p.closeAt(i, p.at, code, detail, false)
}

// closeGone closes entry i whole, none of whose upload's own objects is
// stored under key (why), as ReconcileGone. The objects of uploads nested
// in its upload's root that it counted (the #2718 review, round 2) are
// still stored, and their entries count them. Its share of those the
// listing record proves it counted is closed first, as a count made twice
// (closeNestedCounted, #2729); the reason names the rest, as resize's does
// (nestedNote), and their share is booked deleted, with its early deletion,
// once, which errs high. Before #2694 the listing counted them in the
// upload's, which kept its entry open on them, counted twice.
func (p *reconcilePlan) closeGone(i int, key, why string, nested []ListedNested) {
	e := &p.out.Entries[i]
	if e.cohort() == "" { // a balance's chunks are its upload's own
		counted, rest := p.nestedCounted(e, key, nested)
		if !p.closeNestedCounted(i, key, counted) {
			return
		}
		why += nestedNote(e, rest)
	}
	p.closeWhole(i, ReconcileGone, why)
}

// nestedCounted is, of nested, the objects of uploads stored inside e's
// upload's root that the listing of key leaves out of its upload's
// (ListedUpload.Nested), those e is known to count, and the rest (#2729).
// It counts them where the listing record's measure of e (ListingMeasure)
// counted them, as listed then (ListedNested.Object), in e's class, and e
// is still open at the size measured, with no close since (holds): what it
// counts is that measure's, which counted them. A balance's entry counts
// none (its chunks are its upload's own), nor does one priced on its raw
// size, which no listing measured.
func (p *reconcilePlan) nestedCounted(e *AccrualEntry, key string, nested []ListedNested) (counted, rest []ListedNested) {
	m, ok := p.req.listed[key].measure(e.ID)
	if !ok || e.cohort() != "" || !e.measured() || !m.holds(e) {
		return nil, nested
	}
	of := make(map[string]bool, len(m.Nested))
	for _, o := range m.Nested {
		of[o] = true
	}
	for _, n := range nested {
		if n.Object != "" && of[n.Object] && normClass(n.Class) == e.listedClass() {
			delete(of, n.Object) // each once
			counted = append(counted, n)
			continue
		}
		rest = append(rest, n)
	}
	return counted, rest
}

// besideCounted is, by class, what of beside, an upload's objects beside its
// files/ under the prefix cleaned that the listing there counts
// (ListedUpload.CountedBeside, #2768), its entries at key, entries, are
// known to count: where the listing record's measure of one
// (ListingMeasure.Beside) counted it, as listed then (ListedNested.Object),
// and the entry is still open at the size measured, with no close since
// (holds), each once, in that entry's class, what it counted it in. A
// balance's entry counts none (its chunks are its upload's own), nor does
// one priced on its raw size, which no listing measured. The #2787 review:
// what an entry counts now shows nothing of whether it ever counted them.
func (p *reconcilePlan) besideCounted(key string, entries []int, beside []ListedNested) map[string]ListedClass {
	var out map[string]ListedClass
	used := map[string]bool{}
	for _, i := range entries {
		e := &p.out.Entries[i]
		m, ok := p.req.listed[key].measure(e.ID)
		if !ok || e.cohort() != "" || !e.measured() || !m.holds(e) {
			continue
		}
		of := make(map[string]bool, len(m.Beside))
		for _, o := range m.Beside {
			of[o] = true
		}
		for _, b := range beside {
			if b.Object == "" || !of[b.Object] || used[b.Object] {
				continue
			}
			used[b.Object] = true
			if out == nil {
				out = map[string]ListedClass{}
			}
			c := out[e.listedClass()]
			c.Bytes, c.Objects = c.Bytes+b.Bytes, c.Objects+1
			out[e.listedClass()] = c
		}
	}
	return out
}

// closeNestedCounted closes, at the snapshot, entry i's share of counted,
// the objects of uploads stored inside its upload's root that it is known
// to count (nestedCounted), as ReconcileNestedCounted: they are still
// stored, and their entries count them, so it is a count made twice, not
// data deleted, closed as a duplicate's (AccrualClose.Duplicate), which
// books no early deletion. Where they are all it counts, it is closed
// whole. It reports whether the entry is still open, for what else it
// counts to be judged.
func (p *reconcilePlan) closeNestedCounted(i int, key string, counted []ListedNested) bool {
	if len(counted) == 0 {
		return true
	}
	e := &p.out.Entries[i]
	m, _ := p.req.listed[key].measure(e.ID)
	var dup ListedClass
	of := map[string]bool{}
	for _, n := range counted {
		dup.Bytes, dup.Objects = dup.Bytes+n.Bytes, dup.Objects+1
		of[n.Upload] = true
	}
	ids := slices.Sorted(maps.Keys(of))
	who := "upload " + strings.Join(quoted(ids), ", ") + " stores"
	if len(ids) > 1 {
		who = "uploads " + strings.Join(quoted(ids), ", ") + " store"
	}
	detail := fmt.Sprintf("%s %d objects (%d B) in its class inside its upload's root, which their entries count; the listing of %q "+
		"by a run with --apply at %s counted them in this entry, which has been neither cut nor raised since, so they are a count "+
		"made twice, not data deleted: no early deletion is booked", who, dup.Objects, dup.Bytes, key, m.At.UTC().Format(time.RFC3339))
	bytes, objects, _ := e.openSize()
	if dup.Bytes == bytes && dup.Objects == objects {
		p.closeAt(i, p.at, ReconcileNestedCounted, detail, true)
		return false
	}
	c := AccrualClose{
		ID: reconcileID("close", e.ID, p.at.Format(time.RFC3339Nano), "nested"), At: p.at, StoredBytes: dup.Bytes, Objects: dup.Objects,
		RemainingBytes: bytes - dup.Bytes, RemainingObjects: objects - dup.Objects, Reason: CloseReconcile, Duplicate: true,
	}
	e.Closes = append(e.Closes, c)
	p.change(e, ReconcileNestedCounted, &ReconcileChange{FromBytes: bytes, FromObjects: objects, ToBytes: c.RemainingBytes,
		ToObjects: c.RemainingObjects, CloseID: c.ID}, detail)
	return true
}

// maxMeasuredNested is the most objects of nested uploads a measure keeps
// (ListingMeasure.Nested), each a 32-character hash in the listing record:
// one that counted more isn't recorded, and a later cut by them is booked
// as deleted, which errs high.
const maxMeasuredNested = 10000

// holds reports whether m still measures e: e is open at the size m
// measured, with as many closes as then, none dated after it.
func (m ListingMeasure) holds(e *AccrualEntry) bool {
	bytes, objects, open := e.openSize()
	return open && e.ID == m.Entry && bytes == m.Bytes && objects == m.Objects && len(e.Closes) == m.Closes &&
		!slices.ContainsFunc(e.Closes, func(c AccrualClose) bool { return c.At.After(m.At) })
}

// measures is what the run records of its measures (ListingRecord.Measured,
// #2729), by location. Of each location listed in full, it is each open
// entry of an upload's own data there, alone in its class, whose open size
// is now what the listing measured of that class, where that counted
// objects under the root of an upload stored inside its upload's root
// (ListedUpload.Within), or beside its files/ under the prefix cleaned
// (ListedUpload.Beside, #2768): with those of them in its class. And it is each
// measure the record holds there of an entry it doesn't measure so, while
// that it still measures (holds), carried on: so a run that leaves the
// entry unmeasured, or as it is, keeps it.
func (p *reconcilePlan) measures() map[string][]ListingMeasure {
	byID := make(map[string]int, len(p.out.Entries))
	at := map[[2]string][]*AccrualEntry{} // by location and upload: the open entries
	for i := range p.out.Entries {
		e := &p.out.Entries[i]
		byID[e.ID] = i
		if _, _, open := e.openSize(); !open || e.Location == "" {
			continue
		}
		if key, err := canonicalLocation(e.Location); err == nil {
			at[[2]string{key, e.UploadID}] = append(at[[2]string{key, e.UploadID}], e)
		}
	}
	var out map[string][]ListingMeasure
	for li, ls := range p.req.Listings {
		if ls.BucketMissing {
			continue
		}
		key := p.keys[li]
		ms := map[string]ListingMeasure{}
		for id, u := range ls.Uploads {
			if u.Unmeasured != "" || len(u.Within) == 0 && len(u.Beside) == 0 {
				continue
			}
			entries := at[[2]string{key, id}]
			data, _ := splitListed(u.Data, u.Rebalance, cohortRanges(entries))
			byClass := map[string][]*AccrualEntry{}
			for _, e := range entries {
				if e.cohort() == "" {
					byClass[e.listedClass()] = append(byClass[e.listedClass()], e)
				}
			}
			for class, es := range byClass {
				m, listed := data[classCohort{class: class}]
				bytes, objects, _ := es[0].openSize()
				if len(es) != 1 || !listed || !es[0].measured() || bytes != m.Bytes || objects != m.Objects {
					continue
				}
				nested, beside := measuredIn(u.Within, class), measuredIn(u.Beside, class)
				if n := len(nested) + len(beside); n > 0 && int64(n) <= objects && n <= maxMeasuredNested {
					ms[es[0].ID] = ListingMeasure{Entry: es[0].ID, At: p.at, Bytes: bytes, Objects: objects, Closes: len(es[0].Closes),
						Nested: nested, Beside: beside}
				}
			}
		}
		for _, m := range p.req.listed[key].Measured {
			i, ok := byID[m.Entry]
			if _, measured := ms[m.Entry]; measured || !ok {
				continue
			}
			if m.holds(&p.out.Entries[i]) {
				ms[m.Entry] = m
			}
		}
		if len(ms) == 0 {
			continue
		}
		if out == nil {
			out = map[string][]ListingMeasure{}
		}
		for _, id := range slices.Sorted(maps.Keys(ms)) {
			out[key] = append(out[key], ms[id])
		}
	}
	return out
}

// measuredIn is, of objects, each one's identity (ListedNested.Object) in
// class, sorted, each once; nil for none.
func measuredIn(objects []ListedNested, class string) []string {
	var out []string
	for _, o := range objects {
		if o.Object != "" && normClass(o.Class) == class {
			out = append(out, o.Object)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// countedTwice closes entry i whole, or cuts it to m, what is listed of its
// class where it is, as ReconcileCountedTwice: its upload's entries at
// another location count counted of what it counts beyond m
// (ListedUpload.CountedAt, #2480), or its entry beside it there that
// reconcile opened does (countedBeside, #2532). detail says which, and
// whether it counted more besides. That share is a count made twice, not
// data deleted, so it is closed as a duplicate's (AccrualClose.Duplicate),
// which books no early deletion. What i counts beyond both may have been
// deleted: it is closed as any close is, after the duplicate's (#2496
// review, round 2). Both are at the snapshot, as any reconcile close is,
// so the two entries count the data till then, which errs high (#2496
// review, round 3: dated where the entries at the other location began, it billed
// the data low wherever they had stood for other data as large, as an
// entry opened for copies of the files, deleted since, does). An entry on
// its raw size, whose bytes a listing can't compare, is judged by its
// objects where it records them: where none is beyond, what its bytes are
// beyond is the gap between raw and stored, not data. One that records
// none is judged by its bytes, so that gap is closed as what may have been
// deleted, which errs high (round 3, nit 2).
func (p *reconcilePlan) countedTwice(i int, m ListedClass, whole bool, counted ListedClass, detail func(more bool) string) {
	e := &p.out.Entries[i]
	bytes, objects, _ := e.openSize()
	if whole {
		m = ListedClass{}
	}
	beyond := ListedClass{Bytes: max(bytes-m.Bytes, 0), Objects: max(objects-m.Objects, 0)}
	dup := ListedClass{Bytes: min(counted.Bytes, beyond.Bytes), Objects: min(counted.Objects, beyond.Objects)}
	rest := ListedClass{Bytes: beyond.Bytes - dup.Bytes, Objects: beyond.Objects - dup.Objects}
	if !e.measured() && objects > 0 && rest.Objects == 0 {
		dup.Bytes, rest.Bytes = beyond.Bytes, 0
	}
	stamp := p.at.Format(time.RFC3339Nano)
	if rest.Bytes == 0 && rest.Objects == 0 {
		if whole {
			p.closeAt(i, p.at, ReconcileCountedTwice, detail(false), true)
			return
		}
		p.correct(i, m, ReconcileCountedTwice, detail(false), counted, true)
		return
	}
	if dup.Bytes == 0 && dup.Objects == 0 {
		if whole {
			p.closeAt(i, p.at, ReconcileCountedTwice, detail(true), false)
			return
		}
		p.correct(i, m, ReconcileCountedTwice, detail(true), counted, false)
		return
	}
	seen := e.lastSeen()
	e.Closes = append(e.Closes, AccrualClose{
		ID: reconcileID("close", e.ID, stamp, "duplicate"), At: p.at, StoredBytes: dup.Bytes, Objects: dup.Objects,
		RemainingBytes: bytes - dup.Bytes, RemainingObjects: objects - dup.Objects, Reason: CloseReconcile, Duplicate: true,
	})
	c := AccrualClose{ID: reconcileID("close", e.ID, stamp), At: p.at, Whole: whole, Reason: CloseReconcile}
	if !whole {
		c.StoredBytes, c.Objects, c.RemainingBytes, c.RemainingObjects = rest.Bytes, rest.Objects, m.Bytes, m.Objects
	}
	e.Closes = append(e.Closes, c)
	if whole {
		e.dropRepricingsPastClose()
	}
	p.change(e, ReconcileCountedTwice, &ReconcileChange{
		FromBytes: bytes, FromObjects: objects, ToBytes: m.Bytes, ToObjects: m.Objects,
		DeletedBytes: rest.Bytes, DeletedObjects: rest.Objects, CloseID: c.ID, EarlyDeletion: e.earlyDeletionBy(c.ID), SeenAt: seen,
	}, detail(true))
}

// besideRecord is, in one class of an upload's data under a location, the
// upload's two open entries there (countedBeside, #2532): one of its record
// and one reconcile opened, with what that one counts.
type besideRecord struct {
	record, reconciled int
	counted            ListedClass
}

// countedBeside is, of the classes and cohorts the open entries of an
// upload under a location are in (byGroup), each that two of them are in,
// one of its record (standsForARecord) and one reconcile opened
// (AccrualReconciled), which alone counts at least what data lists of it
// there, in bytes and in objects (#2532). Reconcile opens an entry of an
// upload only in a class none of the upload's open entries recorded there
// is in, so the record's entry was placed there later, by its upload ID, as
// an entry with no location is: reconcile opened the other beside it while
// it had none, for all of the upload listed there, and said that may count
// part of it twice, which errs high (untrackedData). A direct upload before
// v0.52.0 to a prefix path.Join changes is such an entry: its record has no
// location, and its upload is under two locations a run can list. Both were
// then skipped as ReconcileSharedClass on every run, which counted the data
// twice for good, and said nothing of it. What the record's entry counts is
// that data, as far as the other counts it. A record's entry has no cohort
// (validateChunks), so a balance's is left as it is.
func (p *reconcilePlan) countedBeside(byGroup map[classCohort][]int, data map[classCohort]ListedClass) map[classCohort]besideRecord {
	var out map[classCohort]besideRecord
	for k, entries := range byGroup {
		if len(entries) != 2 {
			continue
		}
		r, x := entries[0], entries[1]
		if p.out.Entries[r].Origin != AccrualReconciled {
			r, x = x, r
		}
		if p.out.Entries[r].Origin != AccrualReconciled || !p.out.Entries[x].standsForARecord() {
			continue
		}
		bytes, objects, _ := p.out.Entries[r].openSize()
		if m := data[k]; bytes < m.Bytes || objects < m.Objects {
			continue
		}
		if out == nil {
			out = map[classCohort]besideRecord{}
		}
		out[k] = besideRecord{record: x, reconciled: r, counted: ListedClass{Bytes: bytes, Objects: objects}}
	}
	return out
}

// countedBesideDetail is why an entry of its upload's record is closed as
// ReconcileCountedTwice: its upload's entry id beside it, which reconcile
// opened, counts all of the upload's data listed there in class
// (countedBeside, #2532). With more, it counted more than that entry does,
// which may have been deleted. Either is at the snapshot, so what the two
// counted before it stays counted twice.
func countedBesideDetail(id, class string, more bool) string {
	d := fmt.Sprintf("its upload's entry %q here, which reconcile opened while this one had no location, counts all of its upload's "+
		"data listed here in %q, which this one stands for too, so the two counted it twice", id, class)
	if more {
		return d + ", but it counted more than that entry does, and that may have been deleted: the count made twice books " +
			"no early deletion, and the rest's close is booked as any reconcile close is"
	}
	return d + "; none of it was deleted, so no early deletion is booked, and what the two counted before this run stays " +
		"counted twice, as when the two began to count the same data can't be told"
}

// countedOnly reports whether entries, the open entries of an upload under
// a location, count beyond listed, what is listed of the upload there, no
// more than counted, what of it its entries at another location count too
// (ListedUpload.Counted, #2480), in bytes and in objects, summed over the
// classes: all they count that isn't listed there is counted there, in
// whatever class it is now (#2496 review). A balance's cohort makes it
// false: the entries are then judged class by class. #2496 review, round
// 2: where one is on its raw size, whose bytes a listing can't compare, as
// a direct upload's before v0.52.0 is, they are judged by their objects
// alone; round 3, nit 2: unless one of those records no objects, whose
// objects then say nothing, so they are judged by their bytes too.
func (p *reconcilePlan) countedOnly(entries []int, listed, counted map[string]ListedClass) bool {
	if len(counted) == 0 {
		return false
	}
	var open ListedClass
	raw, unknown := false, false
	for _, i := range entries {
		e := &p.out.Entries[i]
		if e.cohort() != "" {
			return false
		}
		bytes, objects, _ := e.openSize()
		if !e.measured() {
			raw, unknown = true, unknown || objects == 0
		}
		open.Bytes, open.Objects = open.Bytes+bytes, open.Objects+objects
	}
	here, there := sumListed(listed), sumListed(counted)
	return open.Objects-here.Objects <= there.Objects && (raw && !unknown || open.Bytes-here.Bytes <= there.Bytes)
}

// sumListed is classes summed.
func sumListed(classes map[string]ListedClass) ListedClass {
	var sum ListedClass
	for _, c := range classes {
		sum.Bytes, sum.Objects = sum.Bytes+c.Bytes, sum.Objects+c.Objects
	}
	return sum
}

// closeMoved closes entry i, of an upload moved outside CargoShip, whole
// where the move ended, as S3 bills it (#1979 review, round 2): at end, the
// latest LastModified of the upload's data where it is now, since a move
// deletes each object once it is copied; or later, where a snapshot the
// ledger holds saw i's data stored (lastSeen); never after the snapshot.
// The rest of its minimum is booked there. A close dated before the
// entry's settled accrual is taken there (timeline), as any is.
func (p *reconcilePlan) closeMoved(i int, end time.Time, detail string) {
	at := latest(end, p.out.Entries[i].lastSeen())
	if at.After(p.at) {
		at = p.at
	}
	p.closeAt(i, at, ReconcileMovedClosed, detail, false)
}

// closeAt closes entry i whole at at, written at the snapshot, and, with
// dup, as a duplicate's (AccrualClose.Duplicate, #2496 review). A move's
// close (ReconcileMovedClosed) reports when it takes effect (At).
func (p *reconcilePlan) closeAt(i int, at time.Time, code ReconcileCode, detail string, dup bool) {
	e := &p.out.Entries[i]
	bytes, objects, _ := e.openSize()
	c := AccrualClose{ID: reconcileID("close", e.ID, p.at.Format(time.RFC3339Nano)), At: at, Whole: true, Reason: CloseReconcile,
		Duplicate: dup}
	e.Closes = append(e.Closes, c)
	e.dropRepricingsPastClose() // one a later snapshot saved (#1962 review, F1)
	end, _ := e.ClosedAt()
	// Its own charge, not another close's at the same instant: a move's
	// close is dated at a correction's snapshot that saw the data after the
	// copy (#2076).
	ch := ReconcileChange{FromBytes: bytes, FromObjects: objects, CloseID: c.ID, EarlyDeletion: e.earlyDeletionBy(c.ID), SeenAt: e.lastSeen()}
	if code == ReconcileMovedClosed {
		ch.At = end
	}
	p.change(e, code, &ch, detail)
}

// resize corrects entry i to m, what its upload stores in its class, or
// counts it unchanged.
//
// A measured entry's shrink is booked as deleted, with any early deletion;
// so is a fall in its object count, at the average size of the objects
// left for a raw-basis entry, whose bytes a listing can't compare. A
// raw-basis entry is otherwise measured from the snapshot on, nothing
// deleted. A rise is a correction too.
//
// note, when it isn't "", is added to the reason where it cuts the entry
// (nestedNote, #2694).
func (p *reconcilePlan) resize(i int, m ListedClass, note string) {
	e := &p.out.Entries[i]
	bytes, objects, _ := e.openSize()
	if bytes == m.Bytes && objects == m.Objects {
		if !p.repriced(e, bytes, objects) {
			p.rep.Unchanged++
		}
		return
	}
	detail := "corrected to the size listed"
	if !e.measured() {
		detail = "measured: it was priced on its raw size (its past stays as recorded)"
	}
	if m.Bytes < bytes || m.Objects < objects {
		detail += note
	}
	p.correct(i, m, ReconcileResized, detail, ListedClass{}, false)
}

// countedTwiceDetail is why an entry under key is closed, or cut, as
// ReconcileCountedTwice: its upload's files there are counted by its entry
// at u.CountedAt, the listing that counts them (ListedUpload.CountedAt,
// #2480), or, with u.CountedBeside, its objects beside its files/ there,
// which a recorded measure of the entry counted (#2768).
// Without more, that is all it counted beyond what is stored here, and
// nothing is booked deleted. With more, it counted more besides, which may
// have been deleted (#2496 review, round 2). Either is at the snapshot, so
// what the two counted before it stays counted twice (round 3).
func countedTwiceDetail(key string, u ListedUpload, more bool) string {
	d := fmt.Sprintf("its upload's files under %q are counted by its entry at %q, where its final manifest is, which stands for "+
		"them too, so the two counted them twice", key, u.CountedAt)
	if len(u.CountedBeside) > 0 { // #2768
		d = fmt.Sprintf("its upload's objects beside its files/ under %q are counted by its entry there, and a listing of %q by a "+
			"run with --apply counted them in this entry, which has been neither cut nor raised since, so the two counted them twice",
			u.CountedAt, key)
	}
	if more {
		return d + ", but it counted more than is counted there, and that may have been deleted: the count made twice books " +
			"no early deletion, and the rest's close is booked as any reconcile close is"
	}
	return d + "; none of them was deleted, so no early deletion is booked, and what the two counted before this run stays " +
		"counted twice, as when the entry there began to count them can't be told"
}

// nestedNote is what a cut, or close, of e says of the objects of uploads
// nested in its upload's root, in its class, that the listing left out of
// its upload's (ListedUpload.Nested, #2694), and "" for none. Their
// entries count them. Those the listing record proves e counted are closed
// apart, as a count made twice (closeNestedCounted, #2729), so nested holds
// the rest. Where e counted them too, as a reconcile before v0.55.0 did,
// whose listing record keeps no measure, or a run whose record wasn't
// written, the cut by them is booked as deleted, with its early deletion,
// once, which errs high. Nothing else tells that cut from a deletion of
// e's own data, and a cut that books no early deletion where it can't tell
// would book a deletion's low: the #2718 review, rounds 1 to 3. A rule on
// the objects' LastModified can't tell either: a multipart upload's is
// when it began, not when the object was stored, and S3 Replication keeps
// the LastModified of what it copies.
func nestedNote(e *AccrualEntry, nested []ListedNested) string {
	return nestedNoteWhere(e, nested, "as a reconcile before v0.55.0 did, and the listing record doesn't show it, the cut by them is "+
		"booked as deleted, with its early deletion, once, which errs high")
}

// nestedMovedNote is nestedNote for a move's close (closeMoved), which
// takes no share of them as a count made twice, whatever the listing record
// shows (#2729): the close is dated when the move ended, and a share closed
// then would leave them counted by no entry from then to their own entries'
// start, which errs low.
func nestedMovedNote(e *AccrualEntry, nested []ListedNested) string {
	return nestedNoteWhere(e, nested, "as a reconcile did while they were being stored, or one before v0.55.0, the cut by them is "+
		"booked as deleted, with its early deletion, once, which errs high: a move's close takes no share of them as a count made twice")
}

// nestedNoteWhere is nestedNote, where saying when the cut by them is
// booked as deleted.
func nestedNoteWhere(e *AccrualEntry, nested []ListedNested, where string) string {
	var bytes, objects int64
	of := map[string]bool{}
	for _, n := range nested {
		if normClass(n.Class) == e.listedClass() {
			bytes, objects = bytes+n.Bytes, objects+1
			of[n.Upload] = true
		}
	}
	if objects == 0 {
		return ""
	}
	ids := slices.Sorted(maps.Keys(of))
	who := "upload " + strings.Join(quoted(ids), ", ") + " stores"
	if len(ids) > 1 {
		who = "uploads " + strings.Join(quoted(ids), ", ") + " store"
	}
	return fmt.Sprintf("; %s %d objects (%d B) in its class inside its upload's root, which their entries count: where this "+
		"entry counted them too, %s", who, objects, bytes, where)
}

// correct books entry i's correction to m, what its upload stores in its
// class, at the snapshot, as code, with detail: resize's, or a cut of an
// entry part of whose data, counted, is counted by its upload's entry at
// another location (ReconcileCountedTwice, #2480). What it closes is
// reported deleted only beyond counted. With dup, it ends a count, not data
// (AccrualClose.Duplicate, #2496 review): it books no early deletion, and
// reports nothing deleted.
func (p *reconcilePlan) correct(i int, m ListedClass, code ReconcileCode, detail string, counted ListedClass, dup bool) {
	e := &p.out.Entries[i]
	bytes, objects, _ := e.openSize()
	var dBytes, dObjects int64
	if objects > 0 && m.Objects < objects {
		dObjects = objects - m.Objects
	}
	switch {
	case e.measured() && m.Bytes < bytes:
		dBytes = bytes - m.Bytes
	case !e.measured() && dObjects > 0 && m.Objects > 0:
		dBytes = int64(math.Round(float64(m.Bytes) * float64(dObjects) / float64(m.Objects)))
	}
	if dBytes+m.Bytes <= 0 && bytes > 0 {
		p.skip(e, "", ReconcileEmptyObjects, fmt.Sprintf("its upload's objects in %q are all empty, and it is priced on its raw size, which a correction can't say", e.listedClass()))
		return
	}
	c := AccrualClose{
		ID: reconcileID("close", e.ID, p.at.Format(time.RFC3339Nano)), At: p.at,
		StoredBytes: dBytes, Objects: dObjects, RemainingBytes: m.Bytes, RemainingObjects: m.Objects, Reason: CloseReconcile,
		Duplicate: dup,
	}
	e.Closes = append(e.Closes, c)
	ch := &ReconcileChange{
		FromBytes: bytes, FromObjects: objects, ToBytes: m.Bytes, ToObjects: m.Objects,
		DeletedBytes: max(dBytes-counted.Bytes, 0), DeletedObjects: max(dObjects-counted.Objects, 0), CloseID: c.ID,
		EarlyDeletion: e.earlyDeletionBy(c.ID),
	}
	if dup {
		ch.DeletedBytes, ch.DeletedObjects = 0, 0
	}
	p.change(e, code, ch, detail)
}

// repriced re-prices e, whose data didn't change (it stores bytes as
// objects objects, as listed), at the snapshot (#1883), and reports whether
// it did. It re-prices an entry recorded, adopted for good, or opened by
// reconcile or a balance (a cohort keeps its range), with no close or
// re-pricing at or after the snapshot, whose price there (reprice) differs
// from the rate in force; it reports an entry
// only the fallback table could price (ReconcileFallbackPrice). A
// provisional adoption is left to the save that re-prices it from its
// start. A raw-basis entry whose size the listing corrects (resize) is
// re-priced by the run after the one that measures it; one whose raw size
// is the size listed, as a direct upload's is, is re-priced as it is. A
// carried entry stands for no upload, so reconcile never matches one to a
// listing, and Validate refuses a re-pricing of one.
func (p *reconcilePlan) repriced(e *AccrualEntry, bytes, objects int64) bool {
	switch {
	case p.reprice == nil || e.Provisional != nil:
		return false
	case slices.ContainsFunc(e.Closes, func(c AccrualClose) bool { return !c.At.Before(p.at) }),
		slices.ContainsFunc(e.Repricings, func(r AccrualRepricing) bool { return !r.At.Before(p.at) }):
		return false // a later write than this snapshot knows of
	}
	rate, why := p.reprice(e, p.at)
	if why != "" {
		p.rep.NotRepriced = append(p.rep.NotRepriced, ReconcileSkip{
			Code: ReconcileFallbackPrice, Project: e.Project, UploadID: e.UploadID, Location: e.Location,
			Class: e.listedClass(), EntryID: e.ID, Reason: why,
		})
		return false
	}
	in := *e.rateAt(p.at)
	if repricedLike(&in, &rate) {
		return false
	}
	r := AccrualRepricing{ID: reconcileID("reprice", e.ID, p.at.Format(time.RFC3339Nano)), At: p.at, Rate: rate}
	e.Repricings = append(e.Repricings, r)
	to := r.Rate
	p.change(e, ReconcileRepriced, &ReconcileChange{
		FromBytes: bytes, FromObjects: objects, ToBytes: bytes, ToObjects: objects,
		Rate: &to, FromRate: &in, RepricingID: r.ID,
	}, repricedDetail(&in, &to))
	return true
}

// openEntry opens an entry of upload's data m in class (as S3 lists it) at
// location, in project, at the snapshot: of a balance's chunks when chunks
// names their range, else of the upload's own data.
func (p *reconcilePlan) openEntry(project, upload, location, region, class string, m ListedClass, code ReconcileCode, detail string, chunks *ChunkRange) error {
	return p.openFrom(p.at, project, upload, location, region, class, m, code, detail, chunks)
}

// openFrom is openEntry, the entry starting at start, written at the
// snapshot. A move's entry (ReconcileMovedOpened), an attribution's
// (ReconcileAttributed), and any other that doesn't start at the snapshot,
// such as an adoption dated from its first sighting, reports its start (At).
func (p *reconcilePlan) openFrom(start time.Time, project, upload, location, region, class string, m ListedClass, code ReconcileCode, detail string, chunks *ChunkRange) error {
	c, recorded := config.StorageClassStandard, ""
	if parsed, err := pricingfallback.ParseStorageClass(class); err == nil {
		c = parsed
	} else {
		recorded = class
	}
	parts := []string{"entry", location, upload, class, p.at.Format(time.RFC3339Nano)}
	if chunks != nil {
		parts = append(parts, chunks.key())
	}
	e := AccrualEntry{
		ID:      reconcileID(parts...),
		Project: project, UploadID: upload, Location: location,
		Class: c, RecordedClass: recorded, Region: region,
		StoredBytes: m.Bytes, Objects: m.Objects,
		MinDays: pricingfallback.MinStorageDays(c),
		Start:   start, AccrueFrom: start, Origin: AccrualReconciled, Chunks: chunks,
		Small: p.listedSmall(location, upload, class, m, chunks), // #2275
	}
	p.open(&e)
	if err := e.Validate(); err != nil {
		return fmt.Errorf("reconcile: open an entry for upload %q in %q: %w", upload, class, err)
	}
	p.out.Entries = append(p.out.Entries, e)
	rate := e.Rate
	ch := ReconcileChange{ToBytes: m.Bytes, ToObjects: m.Objects, Rate: &rate}
	if code == ReconcileMovedOpened || code == ReconcileAttributed || !start.Equal(p.at) {
		ch.At = start
	}
	p.change(&e, code, &ch, detail)
	return nil
}

// listedSmall is the small objects of the entry reconcile opens of m,
// upload's data in class under location, chunks the cohort it stands for
// (#2275): those the listing of location counted in that class
// (ListedUpload.Small), when m is the whole of that data, as listed, in
// objects and bytes. Then each of its objects is billed at the class's
// minimum, and INTELLIGENT_TIERING's fee charged on each of 128 KB or more,
// as S3 bills them. nil, and the entry billed on its objects' average size
// as before, for part of it: a cohort's chunks, or the rest of the class
// once they are taken out (splitListed), whose small objects the listing
// doesn't count apart, and which a wrong share would bill low. An entry
// opened so keeps them; a later correction of it (resize) closes part of
// it, and bills what is left, or closed, as if as many of them as can be
// are among it (pricingfallback.SmallObjects.Bound), erring high, and never
// re-prices its past.
func (p *reconcilePlan) listedSmall(location, upload, class string, m ListedClass, chunks *ChunkRange) *pricingfallback.SmallObjects {
	li, ok := p.byKey[location]
	if chunks != nil || !ok {
		return nil
	}
	s, ok := p.req.Listings[li].Uploads[upload].Small[class]
	if !ok || s.Objects != m.Objects || s.Bytes != m.Bytes || s.Small.Validate(m.Objects, m.Bytes) != nil {
		return nil
	}
	small := s.Small
	return &small
}

// change reports a change to e; ch holds its figures (nil for none).
func (p *reconcilePlan) change(e *AccrualEntry, code ReconcileCode, ch *ReconcileChange, detail string) {
	var c ReconcileChange
	if ch != nil {
		c = *ch
	}
	c.Code, c.Project, c.UploadID, c.Location = code, e.Project, e.UploadID, e.Location
	c.Class, c.RecordedClass, c.EntryID, c.Detail = e.Class, e.RecordedClass, e.ID, detail
	p.rep.Changes = append(p.rep.Changes, c)
}

// movedElsewhere is the locations g's upload may have been moved to, where
// none of it is stored under g's location (movedCandidates): g's open
// entries (open) stand for it there (#1969 review). They do when it is one
// location, and they and the upload's loose entries count at least what it
// stores there in classes no open entry recorded there is in (free), class
// by class, in bytes and objects, so the ledger counts it no lower: then
// the data there is tracked, and not adopted beside them. Otherwise it is
// reported untracked, and adoptable, naming them (moved), which errs high
// (round 3). It is decided before a run with a project leaves g, so such a
// run doesn't adopt data another project's entries stand for.
func (p *reconcilePlan) movedElsewhere(g *reconcileGroup, open []int) (elsewhere []string, covered bool) {
	key := p.keys[g.listing]
	elsewhere = p.candidates[[2]string{key, g.upload}]
	if len(elsewhere) == 1 {
		if p.counts(slices.Concat(open, p.loose[g.upload]), p.free(elsewhere[0], g.upload)) {
			p.tracked[[2]string{elsewhere[0], g.upload}] = true
			return elsewhere, true
		}
	}
	for _, k := range elsewhere {
		for _, i := range open {
			p.moved[[2]string{k, g.upload}] = append(p.moved[[2]string{k, g.upload}], standing{entry: i, at: key, moved: true})
		}
	}
	return elsewhere, false
}

// movedCandidates is the locations this run lists that g's upload may have
// been moved to, when none of it is stored under g's location, or that is
// in a bucket S3 says is gone, which you confirmed (BucketsGone). Each holds
// data of the upload in a class no open entry recorded there is in (free),
// and none of the open entries recorded there is in a project of g's open
// entries (open). One that is knows the upload is there, so the data of g's
// entries is gone, not moved there. Where only another project's entries
// are recorded, the data they don't stand for may be g's: before the #1979
// review's round 2 it wasn't, so once one project's move was booked, its
// new entry where the upload is now closed the other project's entries as
// gone. Not in a bucket S3 says is missing unconfirmed: the data may be
// there still, and the copy elsewhere a second one, so it is adoptable.
func (p *reconcilePlan) movedCandidates(g *reconcileGroup, open []int) []string {
	if len(open) == 0 {
		return nil
	}
	ls := p.req.Listings[g.listing]
	key := p.keys[g.listing]
	bucket, _, _ := ParseLocation(key)
	if _, listed := ls.Uploads[g.upload]; ls.BucketMissing && !p.gone[bucket] || !ls.BucketMissing && listed {
		return nil
	}
	projects := map[string]bool{}
	for _, i := range open {
		projects[p.out.Entries[i].Project] = true
	}
	var out []string
	for _, k := range p.holders[g.upload] {
		if k == key || len(p.free(k, g.upload)) == 0 {
			continue
		}
		if slices.ContainsFunc(p.openOf(p.groups[[2]string{k, g.upload}]), func(i int) bool { return projects[p.out.Entries[i].Project] }) {
			continue
		}
		out = append(out, k)
	}
	return out
}

// hereOf is g's open entries (open) none, or less, of whose data is in their
// class under g's location now, where some of its upload is stored: in
// bytes, where every entry of the class is measured, or in objects. Such an
// entry's data may be in another class there now, a lifecycle rule's
// transition of all or part of it (#1979 review, rounds 2 and 3).
func (p *reconcilePlan) hereOf(g *reconcileGroup, open []int) map[int]bool {
	ls := p.req.Listings[g.listing]
	u, listed := ls.Uploads[g.upload]
	if ls.BucketMissing || !listed || len(u.Data) == 0 {
		return nil
	}
	type held struct {
		bytes, objects int64
		measured       bool
		entries        []int
	}
	by := map[string]*held{}
	for _, i := range open {
		e := &p.out.Entries[i]
		bytes, objects, _ := e.openSize()
		h := by[e.listedClass()]
		if h == nil {
			h = &held{measured: true}
			by[e.listedClass()] = h
		}
		h.bytes, h.objects, h.measured = h.bytes+bytes, h.objects+objects, h.measured && e.measured()
		h.entries = append(h.entries, i)
	}
	out := map[int]bool{}
	for class, h := range by {
		m, ok := u.Data[class]
		if ok && (h.objects <= 0 || m.Objects >= h.objects) && (!h.measured || m.Bytes >= h.bytes) {
			continue
		}
		for _, i := range h.entries {
			out[i] = true
		}
	}
	return out
}

// openOf is g's open entries; none for no group.
func (p *reconcilePlan) openOf(g *reconcileGroup) []int {
	if g == nil {
		return nil
	}
	var open []int
	for _, i := range g.entries {
		if _, _, ok := p.out.Entries[i].openSize(); ok {
			open = append(open, i)
		}
	}
	return open
}

// heldClasses is the classes of upload's open entries recorded, or
// matched, under key.
func (p *reconcilePlan) heldClasses(key, upload string) map[string]bool {
	held := map[string]bool{}
	for _, i := range p.openOf(p.groups[[2]string{key, upload}]) {
		held[p.out.Entries[i].listedClass()] = true
	}
	return held
}

// free is upload's data under key in the classes none of its open entries
// recorded, or matched, there is in: what they don't stand for, class by
// class.
func (p *reconcilePlan) free(key, upload string) map[string]ListedClass {
	held := p.heldClasses(key, upload)
	out := map[string]ListedClass{}
	for class, m := range p.req.Listings[p.byKey[key]].Uploads[upload].Data {
		if !held[class] {
			out[class] = m
		}
	}
	return out
}

// uploadProjects is the projects of upload's open entries, sorted.
func (p *reconcilePlan) uploadProjects(upload string) []string {
	set := map[string]bool{}
	for _, o := range p.opened[upload] {
		set[o[0]] = true
	}
	return slices.Sorted(maps.Keys(set))
}

// claimants is the open entries that may stand for upload's data under key
// in a class none of its open entries recorded there is in (free): those
// that may have been moved there (claims), the upload's loose entries, and
// the entries recorded there none, or less, of whose data is in their class
// there now (here, found before any group is reconciled), which may be in
// another class. The loose entries count on every path (#1979 review, round
// 3, F3).
func (p *reconcilePlan) claimants(key, upload string) []standing {
	out := slices.Clone(p.claims[[2]string{key, upload}])
	for _, i := range p.loose[upload] {
		out = append(out, standing{entry: i})
	}
	for _, i := range slices.Sorted(maps.Keys(p.here[[2]string{key, upload}])) {
		out = append(out, standing{entry: i, at: key, here: true})
	}
	return out
}

// contested is the classes of upload's data under key, of those none of its
// open entries recorded there is in (free), that aren't project's by their
// class (owner), and the projects whose entries may stand for them: data an
// entry of project's there, none or less of whose data is in its class now
// (here), may have gone to, but which another project's entries may stand
// for too (#1979 review, rounds 2 and 3).
func (p *reconcilePlan) contested(key, upload, project string) (classes, names []string) {
	set := map[string]bool{}
	for _, class := range slices.Sorted(maps.Keys(p.free(key, upload))) {
		if owner, who := p.owner(key, upload, class); owner != project {
			classes = append(classes, class)
			for _, n := range who {
				set[n] = true
			}
		}
	}
	return classes, slices.Sorted(maps.Keys(set))
}

// owner is the project upload's data under key in class, a class none of
// its open entries recorded there is in, is attributed to by its class, or
// "" when it can't be told, and the projects whose entries may stand for it
// (#1979 review, round 2). With every open entry of the upload in one
// project, that project, as before. Otherwise the one project whose
// claimants are in class, or whose entries recorded there may be in
// another class now; "" when there are none (names is then empty), or
// more than one. So a move of one project's entries adopts only its own
// share where the upload is now, and the rest is reported, not booked to
// it.
func (p *reconcilePlan) owner(key, upload, class string) (owner string, names []string) {
	switch all := p.uploadProjects(upload); len(all) {
	case 0:
		return "", nil
	case 1:
		return all[0], all
	}
	set := map[string]bool{}
	for _, s := range p.claimants(key, upload) {
		if e := &p.out.Entries[s.entry]; s.here || e.listedClass() == class {
			set[e.Project] = true
		}
	}
	names = slices.Sorted(maps.Keys(set))
	if len(names) == 1 {
		return names[0], names
	}
	return "", names
}

// unattributable is why upload's data under a location in class isn't
// adopted into any project: the entries of names' projects may each stand
// for it, or, with none, none of those that may is in class (owner).
func (p *reconcilePlan) unattributable(upload, class string, names []string) string {
	if len(names) == 0 {
		return fmt.Sprintf("its upload's entries are in more than one project (%s), and none of those that may stand for its data here is in %q, "+
			"as a copy, or a lifecycle rule, into another class leaves it, so whose it is can't be told by its class: it isn't adopted into any of them",
			strings.Join(quoted(p.uploadProjects(upload)), ", "), class)
	}
	return fmt.Sprintf("its upload's entries are in more than one project, and entries of %s may each stand for its data here in %q, "+
		"so whose it is can't be told by its class: it isn't adopted into any of them", strings.Join(quoted(names), ", "), class)
}

// heldUnmeasured leaves the entries scoped of upload open, as
// ReconcileManifestOnly, and reports whether it did: when a location this
// run lists other than key, where they are recorded and would be closed
// (why), holds their upload, but counts none of it (ListedUpload.Unmeasured).
// It may have been moved there. Closing them would book a deletion of data
// that may be stored there still, and drop it from the budget, since what a
// listing doesn't count isn't adopted (#2106 delta review, M1). A run with
// --adopt books no move either: what moved can't be sized. That errs high,
// until a run can count it there. The reason names where, and why it isn't
// counted.
//
// Not a location where an open entry of the upload in one of projects, those
// of the group's open entries, is recorded: it knows the upload is there, so
// the group's data is gone, not moved there, as movedCandidates has it
// (#1979 review, round 2). Kept open, they counted the one copy beside that
// entry for as long as it stayed unmeasured (#2106 delta review, round 2).
func (p *reconcilePlan) heldUnmeasured(upload string, projects map[string]bool, scoped []int, key, why string) bool {
	var at []string
	var reason string
	for _, k := range p.holders[upload] {
		u := p.req.Listings[p.byKey[k]].Uploads[upload]
		if k == key || u.Unmeasured == "" ||
			slices.ContainsFunc(p.openOf(p.groups[[2]string{k, upload}]), func(i int) bool { return projects[p.out.Entries[i].Project] }) {
			continue
		}
		at = append(at, k)
		reason = cmp.Or(reason, u.Unmeasured)
	}
	if len(at) == 0 {
		return false
	}
	for _, i := range scoped {
		p.skip(&p.out.Entries[i], key, ReconcileManifestOnly, fmt.Sprintf(
			"%s, but its upload is stored under %s, where reconcile counts none of it: %s. It may have been moved there, so it stays open, "+
				"counted at its recorded rate, until a run can count it there", why, strings.Join(quoted(at), ", "), reason))
	}
	return true
}

// heldUnlisted leaves the entries scoped open, as ReconcileUnlisted, and
// reports whether it did: when a location this run couldn't list may hold
// their upload, moved there, and so they would be closed (why) on what the
// run couldn't see (#1969 review, round 4). That errs high. The reason names
// the remedy: the permission to list it, or a run by an identity that has
// it. A --location adds nothing, since a run with a project lists every
// location already (#1969 review, round 4, nit).
func (p *reconcilePlan) heldUnlisted(scoped []int, key, why string) bool {
	if len(p.unlisted) == 0 {
		return false
	}
	var buckets []string
	for _, k := range p.unlisted {
		if b, _, err := ParseLocation(k); err == nil && !slices.Contains(buckets, b) {
			buckets = append(buckets, b)
		}
	}
	slices.Sort(buckets)
	which := "bucket " + strings.Join(quoted(buckets), ", ")
	if len(buckets) > 1 {
		which = "buckets " + strings.Join(quoted(buckets), ", ")
	}
	for _, i := range scoped {
		p.skip(&p.out.Entries[i], key, ReconcileUnlisted, fmt.Sprintf(
			"%s, but S3 denied listing %s, where only other projects' entries are recorded, and its upload may have been moved there; "+
				"it stays open until a run that can list it checks there: grant these credentials s3:ListBucket on %s, "+
				"or run reconcile as an identity that has it", why, strings.Join(quoted(p.unlisted), ", "), which))
	}
	return true
}

// movedReason is how a moved entry of project's reason ends, in a run
// without --adopt: covered when it counts what the one location holding
// its upload stores (movedElsewhere). It names the run that closes it and
// adopts the data in its place (#1979). Before, an uncovered one's said that
// --adopt opened the data beside it, "which the next run closes as gone",
// which a run of the project never did while a location stayed denied
// (#1969 review, round 4, L1).
func movedReason(project string, covered bool) string {
	what := "it counts at least what is stored there, class by class, so the data there isn't adopted beside it"
	if !covered {
		what = "the data there is more than it counts (another class, more bytes or objects, or another copy), so it is reported untracked"
	}
	return fmt.Sprintf("it may have been moved there, so it stays open, counted at its recorded rate; %s: "+
		"budget reconcile %q --adopt closes it and adopts the data there, as S3 bills a move", what, project)
}

// reconcileMove is a moved upload's open entries of the run's project, or
// of every project, under one location (ReconcileMoved), which a run with
// --adopt closes, adopting the data where the upload is now (#1979).
type reconcileMove struct {
	at      string   // where they are recorded
	entries []int    // the entries
	to      []string // the locations listed holding the upload (movedElsewhere)
	where   string   // the reason's lead, naming both
	covered bool     // they count what it stores there (movedElsewhere)
	// nested is the objects of uploads nested in its root there, which
	// their entries count (ListedUpload.Nested): the close's reason names
	// those it counted (nestedNote, the #2718 review, round 3).
	nested []ListedNested
}

// movedData is a moved upload's data under one location that the run that
// closes its entries adopts (planMoves, untracked).
type movedData struct {
	from    []string   // where its entries were recorded
	classes []string   // the classes adopted: the run's project's (owner)
	at      time.Time  // when --moved-at dates the copy; zero for its listing
	bound   *moveBound // how listings bound a copy made by S3 Replication; nil for none
}

// moveBound is how a move made by S3 Replication is opened at one location
// where a listing a reconcile with --apply recorded found none of its
// upload (bounded, #2029): every object of it there now was copied after
// the latest such listing (ListingRecord.absentSince), and no copy of an
// object is made before the object was written, which S3 Replication keeps
// as its LastModified. So each class is opened from the later of that
// listing and its earliest LastModified there, which never errs low; or
// from the listing, where any object of the class there was last modified
// after the entries' data was written (rewritten), since its LastModified
// is then a rewrite's, not the source's, and the class's earliest may be a
// copy made after its own source's (#2066 review, L1).
type moveBound struct {
	location  string
	absent    time.Time            // the listing that found none of the upload there
	starts    map[string]time.Time // each class's start
	oldest    map[string]time.Time // each class's earliest LastModified there
	newest    map[string]time.Time // and its latest
	written   time.Time            // the latest the entries' data was written
	rewritten map[string]bool
}

// detail is the reason a class's entry opened by b gives, of a move from
// from into project.
func (b *moveBound) detail(class string, from []string, project string) string {
	head := fmt.Sprintf("the data of an upload moved here by S3 Replication from %s, where its entries are closed at the snapshot "+
		"(moved_closed), adopted into project %q from %s: S3 Replication keeps the LastModified of what it copies, so the listing can't "+
		"date the copy, but a reconcile with --apply listed %q at %s and found none of its upload, so it was copied after then",
		strings.Join(quoted(from), ", "), project, b.starts[class].UTC().Format(time.RFC3339), b.location,
		b.absent.UTC().Format(time.RFC3339))
	if b.rewritten[class] {
		return head + fmt.Sprintf("; some of its data here in %q was last modified after its entries' data was written, as the ledger knows "+
			"it (%s), as late as %s, so it was rewritten here after the copy, and LastModified bounds nothing: it is opened from the listing, "+
			"which errs high", class, b.written.UTC().Format(time.RFC3339), b.newest[class].UTC().Format(time.RFC3339))
	}
	which := "the listing"
	if b.starts[class].Equal(b.oldest[class]) && b.oldest[class].After(b.absent) {
		which = "its earliest LastModified"
	}
	return head + fmt.Sprintf(", and no copy is made before what it copies was written: the earliest LastModified of its data here in %q, %s. "+
		"It is opened from the later of the two, %s, so it never errs low; it errs high by its rate from then to the copy",
		class, b.oldest[class].UTC().Format(time.RFC3339), which)
}

// bounded is how each location the move of upload (plan) adopts data at
// is opened where listings bound a move made by S3 Replication (moveBound,
// #2029), or why they don't: the record can't be read (round 2), no
// reconcile with --apply recorded a listing of one before this run began,
// or each recorded listing of it, from the first, found the upload there. A recorded listing that found it there,
// a copy beside its source then, keeps the bound of the one before that
// found none of it, however many runs list it since (#2066 review, H1).
func (p *reconcilePlan) bounded(upload string, plan movePlan) (map[string]*moveBound, string) {
	if p.req.Start.unread != nil {
		return nil, "the listing record can't be read, so no listing bounds when the copy there was made (listing_record_unread says why), " +
			"and a run with --apply is refused until it can be"
	}
	out := map[string]*moveBound{}
	for _, k := range slices.Sorted(maps.Keys(plan.classes)) {
		r, ok := p.req.listed[k]
		if !ok || !r.At.Before(p.at) {
			return nil, fmt.Sprintf("no reconcile with --apply recorded a listing of %q before this one, which would bound when the copy "+
				"there was made: a run with --apply that lists it (--location %s) before a copy is made there bounds a later one", k, k)
		}
		absent, ok := r.absentSince(upload)
		if !ok {
			first, _ := r.upload(upload)
			return nil, fmt.Sprintf("the first listing of %q that a reconcile with --apply recorded, at %s, found the upload there already, "+
				"and each recorded since did too, so no recorded listing found none of it there, which would bound when the copy there was made",
				k, first.FirstListedAt.UTC().Format(time.RFC3339))
		}
		u := p.req.Listings[p.byKey[k]].Uploads[upload]
		b := &moveBound{location: k, absent: absent, starts: map[string]time.Time{}, oldest: map[string]time.Time{},
			newest: map[string]time.Time{}, written: plan.written, rewritten: map[string]bool{}}
		for _, c := range plan.classes[k] {
			d := u.Data[c]
			b.oldest[c], b.newest[c], b.starts[c] = d.Oldest, d.Newest, absent
			switch {
			case d.Newest.After(plan.written) || d.Oldest.After(plan.written):
				b.rewritten[c] = true
			case d.Oldest.After(absent):
				b.starts[c] = d.Oldest
			}
		}
		out[k] = b
	}
	return out, ""
}

// boundNote is what a run without --adopt says of a move bounds opens.
func boundNote(bounds map[string]*moveBound) string {
	var each []string
	for _, k := range slices.Sorted(maps.Keys(bounds)) {
		each = append(each, fmt.Sprintf("%q at %s", k, bounds[k].absent.UTC().Format(time.RFC3339)))
	}
	return "; S3 Replication keeps the LastModified of what it copies, so the listing can't date the move, but it is bounded by the listing " +
		"that a reconcile with --apply recorded of where its upload is now, which found none of it there (" + strings.Join(each, ", ") +
		"): that run opens the data there from the later of that listing and its earliest LastModified there, and closes it at its snapshot. " +
		"Later listings keep that bound while the upload's data stays there"
}

// movePlan is how a run with --adopt books a moved upload (unmovable): the
// classes it adopts at each location now holding it, and, where the listing
// can't date the move, why (replica). A move refused for now says what it
// waits for (waits).
type movePlan struct {
	classes     map[string][]string
	replica     string
	latestStart time.Time // the latest record (recordedAt) of the entries the move closes
	written     time.Time // the latest their data was written, as the ledger knows it (written)
	waits       *moveWait
}

// moveWait is a move of project's entries that waits for its upload's data
// under key, which can't be adopted yet (why): it has no final manifest, or
// it, or an entry of its upload, was stored or recorded within --min-age.
// The data at the other locations the move adopts isn't adopted while it
// waits, so the moved entries count it once, and the run that can adopt
// the data under key books the whole move, dated from the copies (#1979
// review, round 4, the G8 decision). Adopting part of it would count it
// twice beside them, or, closing them, err low by the data not yet read,
// which a budget gate would let through. classes is, where markWaiting
// marks a location, the classes of the data there the move would adopt
// (the project's, by their class): the wait is theirs alone, not that of
// another project's data there (#1979 review, round 5, W7).
type moveWait struct {
	project, key, why string
	classes           []string
}

// planMoves closes, in a run with --adopt, each moved upload's open entries
// of the run's project where the move ended (closeMoved), booking the rest
// of each minimum as early deletion there (moved_closed), and marks the
// data at each location now holding the upload for adoption into the
// project from when its copy there began (movedTo, moved_opened): S3 has
// no move, and bills one as a copy to the new location, with its own
// minimum from the copy, and a delete at the old one once each object is
// copied (#1979, and its review's round 2). The move is dated from the
// classes it adopts alone (round 3, F2). The upload's entries with no
// location (loose) are closed too: whatever they stood for is gone from
// where its entries are recorded, or is the data adopted. Left open, their
// class would be counted twice for good, found shared_class with the data
// adopted on the next run.
//
// Where the upload's open entries are in more than one project, only the
// data the run's project's entries stand for, by its class (owner), is
// adopted; the rest is reported (untracked).
//
// It closes nothing of an upload, leaving its entries moved and naming why,
// unless the data at every location now holding it can be adopted
// (unadoptable), and its loose entries can be closed with it (unmovable):
// closing one while its data went unadopted would leave it uncounted. While
// it waits for data that can't be adopted yet (moveWait), the data at the
// other locations isn't adopted either (markWaiting). Nor
// of one moved by S3 Replication, which its listing can't date (replicaOf),
// unless --moved-at dates it (ReconcileRequest.MovedAt): its entries stay
// open, as replica, and the data there isn't adopted, on every run (round
// 3, F1). A run without --adopt reports each move (reportMoves).
func (p *reconcilePlan) planMoves() error {
	for _, upload := range p.moveOrder {
		moves := p.moves[upload]
		if !p.req.Adopt {
			p.reportMoves(upload, moves)
			continue
		}
		at, dated := p.req.MovedAt[upload]
		plan, why := p.unmovable(upload, moves, p.req.Project)
		var bounds map[string]*moveBound
		switch {
		case why != "" && dated:
			return fmt.Errorf("%w %s: this run doesn't book its move: %s", ErrMovedAt, movedAtArg(upload, at), why)
		case why != "":
			p.markWaiting(upload, moves, plan.waits)
			for _, mv := range moves {
				for _, i := range mv.entries {
					p.skip(&p.out.Entries[i], mv.at, ReconcileMoved, mv.where+": it may have been moved there, so it stays open, "+
						"counted at its recorded rate, and isn't closed with the data there adopted in its place: "+why)
				}
			}
			continue
		case plan.replica != "" && !dated:
			var no string
			if bounds, no = p.bounded(upload, plan); no != "" {
				for _, mv := range moves {
					for _, i := range mv.entries {
						p.skip(&p.out.Entries[i], mv.at, ReconcileReplica, mv.where+": "+replicaReason(plan.replica+"; "+no, p.req.Project, upload, true))
					}
				}
				p.markReplicas(upload, plan.classes, plan.replica)
				continue
			}
		case plan.replica == "" && dated:
			return fmt.Errorf("%w %s: its move isn't one made by S3 Replication: the data where it is now was written after its entries' data "+
				"was, so its listing dates the move; book it without --moved-at", ErrMovedAt, movedAtArg(upload, at))
		case dated && (at.Before(plan.latestStart) || at.After(p.at)):
			return fmt.Errorf("%w %s: it isn't between %s, when the latest of the entries the move closes was recorded, and %s, the snapshot",
				ErrMovedAt, movedAtArg(upload, at), plan.latestStart.UTC().Format(time.RFC3339), p.at.Format(time.RFC3339))
		}
		if dated {
			// A copy can't be made before a listing that found none of its
			// upload where it is now (#2029).
			for _, k := range slices.Sorted(maps.Keys(plan.classes)) {
				r, ok := p.req.listed[k]
				if !ok || !r.At.Before(p.at) {
					continue
				}
				if absent, ok := r.absentSince(upload); ok && at.Before(absent) {
					return fmt.Errorf("%w %s: it is before %s, when a reconcile with --apply listed %q and found none of the upload there, "+
						"so the copy there was made after then", ErrMovedAt, movedAtArg(upload, at), absent.UTC().Format(time.RFC3339), k)
				}
			}
		}
		to := moves[0].to // every group of the upload has the same (unmovable)
		end := at
		closed := "it is closed when the move ended, as the last of its upload's data stored there in the classes adopted dates it, " +
			"or when a later snapshot saw it here"
		switch {
		case bounds != nil:
			end = p.at
			closed = "S3 Replication keeps the LastModified of what it copies, so the listing can't date the move, but an earlier listing of " +
				"where its upload is now found none of it there, which bounds the copy (moved_opened), and it is closed at the snapshot, which " +
				"errs high, by its rate from when its data here was deleted to the snapshot"
		case !dated:
			for _, k := range to {
				u := p.req.Listings[p.byKey[k]].Uploads[upload]
				for _, c := range plan.classes[k] {
					end = latest(end, u.Data[c].Newest)
				}
			}
		default:
			closed = "S3 Replication keeps the LastModified of what it copies, so it is closed when the copy there was made, as --moved-at dates it, " +
				"or when a later snapshot saw it here"
		}
		var from []string
		for _, mv := range moves {
			from = append(from, mv.at)
			for _, i := range mv.entries {
				var note string
				if e := &p.out.Entries[i]; e.cohort() == "" { // a balance's chunks are its upload's own
					note = nestedMovedNote(e, mv.nested)
				}
				p.closeMoved(i, end, mv.where+": moved there, which S3 bills as a copy there and a delete here: "+closed+
					fmt.Sprintf(", with the rest of its minimum, and the data there adopted into project %q (moved_opened)", p.req.Project)+note)
			}
		}
		slices.Sort(from)
		for _, i := range p.loose[upload] {
			e := &p.out.Entries[i]
			p.closeMoved(i, end, fmt.Sprintf("it has no location, and its upload, moved, is stored only under %q, "+
				"whose data is adopted into project %q (moved_opened): what it stood for is gone from %s, or is that data, "+
				"so it is closed when the move ended, with the rest of its minimum", to[0], p.req.Project, strings.Join(quoted(from), ", ")))
			p.rep.Skipped = slices.DeleteFunc(p.rep.Skipped, func(s ReconcileSkip) bool { return s.EntryID == e.ID }) // ambiguous before
		}
		for _, k := range to {
			md := &movedData{from: from, classes: plan.classes[k], bound: bounds[k]}
			if dated {
				md.at = at
			}
			p.movedTo[[2]string{k, upload}] = md
		}
	}
	for _, upload := range slices.Sorted(maps.Keys(p.req.MovedAt)) {
		if _, ok := p.moves[upload]; ok {
			continue
		}
		if err := p.datesClosedReplica(upload, p.req.MovedAt[upload]); err != nil {
			return err
		}
	}
	return nil
}

// movedAtArg is the --moved-at argument for upload at at.
func movedAtArg(upload string, at time.Time) string {
	return upload + "=" + at.UTC().Format(time.RFC3339)
}

// replicaReason is why a moved entry of project's, of upload, is left open
// as replica: why its listing can't date the move (replicaOf), and the run
// that books it. adopt is whether the run has --adopt.
func replicaReason(why, project, upload string, adopt bool) string {
	run := fmt.Sprintf("budget reconcile %q --adopt --moved-at %s=TIME", project, upload)
	if adopt {
		run = fmt.Sprintf("--moved-at %s=TIME", upload)
	}
	return fmt.Sprintf("it may have been moved there, so it stays open, counted at its recorded rate where it is recorded, and the data there "+
		"isn't adopted, on this run or any later one: %s. %s, TIME being when the copy there was made, books the move then", why, run)
}

// reportMoves reports, in a run without --adopt, each of upload's moved
// entries (moves), as a run of its project with --adopt would book its move
// (unmovable): where that run would refuse it, as moved, giving the
// refusal, and naming no run, since none books it (#1979 review, round 4,
// F6); where the listing can't date the move, as made by S3 Replication
// (replicaFor), whose data where the upload is now isn't adopted on any run
// until one dates it (round 3); and otherwise as moved, naming that run
// (movedReason). A move that waits (moveWait) is reported as one, and the
// data it waits to adopt isn't reported adoptable (markWaiting).
func (p *reconcilePlan) reportMoves(upload string, moves []*reconcileMove) {
	type verdict struct {
		refused, replica string
		waits            bool
		bounds           map[string]*moveBound
	}
	by := map[string]*verdict{} // by project
	for _, mv := range moves {
		for _, i := range mv.entries {
			e := &p.out.Entries[i]
			v := by[e.Project]
			if v == nil {
				v = &verdict{}
				if plan, why := p.unmovable(upload, moves, e.Project); why != "" {
					v.refused, v.waits = why, plan.waits != nil
					p.markWaiting(upload, moves, plan.waits)
				} else if why, classes := p.replicaFor(upload, moves, e.Project); why != "" {
					var no string
					if v.bounds, no = p.bounded(upload, plan); no != "" {
						v.replica = why + "; " + no
						p.markReplicas(upload, classes, why)
					}
				}
				by[e.Project] = v
			}
			switch {
			case v.waits:
				p.skip(e, mv.at, ReconcileMoved, mv.where+": it may have been moved there, so it stays open, counted at its recorded rate, "+
					"and its move isn't booked yet: "+v.refused)
			case v.refused != "":
				p.skip(e, mv.at, ReconcileMoved, mv.where+": it may have been moved there, so it stays open, counted at its recorded rate, "+
					"and its move can't be booked: "+v.refused)
			case v.replica != "":
				p.skip(e, mv.at, ReconcileReplica, mv.where+": "+replicaReason(v.replica, e.Project, upload, false))
			case v.bounds != nil:
				p.skip(e, mv.at, ReconcileMoved, mv.where+": "+movedReason(e.Project, mv.covered)+boundNote(v.bounds))
			default:
				p.skip(e, mv.at, ReconcileMoved, mv.where+": "+movedReason(e.Project, mv.covered))
			}
		}
	}
}

// markWaiting marks the data of upload's move of w.project's entries
// (moves) at each location it would adopt but w.key, in the classes it
// would adopt there (ownedClasses), as waiting for the data under w.key
// (moveWait), which untrackedData then doesn't adopt. A nil w, a move
// refused for good, marks nothing.
func (p *reconcilePlan) markWaiting(upload string, moves []*reconcileMove, w *moveWait) {
	if w == nil {
		return
	}
	own := p.movesOf(moves, w.project)
	if len(own) == 0 {
		return
	}
	for _, k := range own[0].to {
		if k == w.key {
			continue
		}
		at := [2]string{k, upload}
		if p.waiting[at] == nil {
			p.waiting[at] = map[string]moveWait{}
		}
		mw := *w
		mw.classes = p.ownedClasses(k, upload, w.project)
		p.waiting[at][w.project] = mw
	}
}

// waitFor is the wait (moveWait) for which data, upload's under key, isn't
// adopted, if any: that of a move of one of owners' entries, the projects
// whose entries may stand for it, that would adopt data there in one of its
// classes. Another project's wait at the same location isn't its own (#1979
// review, round 5, W7): its move adopts none of it.
func (p *reconcilePlan) waitFor(key, upload string, owners []string, data map[string]ListedClass) (moveWait, bool) {
	for _, o := range owners {
		w, ok := p.waiting[[2]string{key, upload}][o]
		if ok && slices.ContainsFunc(w.classes, func(c string) bool { _, in := data[c]; return in }) {
			return w, true
		}
	}
	return moveWait{}, false
}

// movesOf is moves with project's entries alone, without those left with
// none.
func (p *reconcilePlan) movesOf(moves []*reconcileMove, project string) []*reconcileMove {
	var out []*reconcileMove
	for _, mv := range moves {
		own := slices.DeleteFunc(slices.Clone(mv.entries), func(i int) bool { return p.out.Entries[i].Project != project })
		if len(own) == 0 {
			continue
		}
		c := *mv
		c.entries = own
		out = append(out, &c)
	}
	return out
}

// replicaFor is why the listing can't date the move of project's entries
// of upload (moves, and its loose entries), where the data at each location
// they may have been moved to is project's by its class (ownedClasses), or
// "" (replicaOf); and those classes, by location, which the caller marks
// replica (markReplicas) unless listings bound the move (bounded, #2029).
func (p *reconcilePlan) replicaFor(upload string, moves []*reconcileMove, project string) (string, map[string][]string) {
	var entries []int
	to := map[string]bool{}
	for _, mv := range moves {
		for _, k := range mv.to {
			to[k] = true
		}
		for _, i := range mv.entries {
			if p.out.Entries[i].Project == project {
				entries = append(entries, i)
			}
		}
	}
	for _, i := range p.loose[upload] {
		if p.out.Entries[i].Project == project {
			entries = append(entries, i)
		}
	}
	classes := map[string][]string{}
	for k := range to {
		classes[k] = p.ownedClasses(k, upload, project)
	}
	return p.replicaOf(upload, entries, classes), classes
}

// replicaOf is why the listing can't date a move of upload's entries
// (entries, those it would close) to where it is now, in the classes it
// would adopt at each location (classes), or "". The earliest LastModified
// of that data at one of them is no later than the latest the ledger knows
// the entries' data was written (written): a copy made when the move was
// can't be that old, but one made by S3 Replication is, since it keeps the
// LastModified of what it copies (#1979 review, round 3, F1). Each entry is
// recorded once its data is stored, and a later correction that found more
// stored dates what was written since, so no object of the data a copy
// copies is newer than that, as the ledger knows it. A copy made before a
// later listing saw the old one, which the move then deleted, is still
// dated from its LastModified (closeMoved).
func (p *reconcilePlan) replicaOf(upload string, entries []int, classes map[string][]string) string {
	var seen time.Time
	for _, i := range entries {
		seen = latest(seen, p.out.Entries[i].written())
	}
	for _, k := range slices.Sorted(maps.Keys(classes)) {
		u := p.req.Listings[p.byKey[k]].Uploads[upload]
		var oldest time.Time
		for _, c := range classes[k] {
			if t := u.Data[c].Oldest; !t.IsZero() && (oldest.IsZero() || t.Before(oldest)) {
				oldest = t
			}
		}
		if !oldest.IsZero() && !oldest.After(seen) {
			return fmt.Sprintf("its data under %q was last modified as early as %s, no later than its entries' data was written where they "+
				"are recorded, as the ledger knows it (%s): a copy made by S3 Replication keeps the LastModified of what it copies, so when it "+
				"was moved can't be told from the listing", k, oldest.UTC().Format(time.RFC3339), seen.UTC().Format(time.RFC3339))
		}
	}
	return ""
}

// markReplicas marks upload's data in classes, by location, as that of a
// move made by S3 Replication, why: it isn't adopted (untracked).
func (p *reconcilePlan) markReplicas(upload string, classes map[string][]string, why string) {
	for k, cs := range classes {
		at := [2]string{k, upload}
		for _, c := range cs {
			if p.replicas[at] == nil {
				p.replicas[at] = map[string]string{}
			}
			p.replicas[at][c] = why
		}
	}
}

// ownedClasses is the classes of upload's data under key, of those none of
// its open entries recorded there is in (free), that are project's by their
// class (owner): every one, where its open entries are all project's.
func (p *reconcilePlan) ownedClasses(key, upload, project string) []string {
	var out []string
	for _, class := range slices.Sorted(maps.Keys(p.free(key, upload))) {
		if owner, _ := p.owner(key, upload, class); owner == project {
			out = append(out, class)
		}
	}
	return out
}

// unmovable is why the run can't close upload's moved entries (moves) and
// adopt the data where it is now, or "" and how it books the move
// (planMoves):
//   - The entries of every location must have been moved to the same
//     locations, or which data is theirs can't be told.
//   - The data at each location holding it must be adoptable, as untracked
//     data is, and its listing must give when the data in each class
//     adopted was stored, which dates the move. Where it isn't ready yet,
//     the move waits (moveWait), unless it is refused for good (refusedFor,
//     looseRefusal), or by a later copy's data, which is ready: either is
//     reported then, whatever the data's readiness (#2053, and #2059
//     review, round 2).
//   - Where the upload's open entries are in more than one project, each
//     moved entry's class must be in the data at each location, and that
//     data the run's project's by its class (owner, #1979 review, round 2).
//     Only the data that is the project's is adopted.
//   - Each of the upload's loose entries must be closable with them: the
//     run's project's, recorded before --min-age, and the upload stored at
//     one location listed, which is then the data it may stand for.
//
// The plan says, too, whether the listing can't date the move, the data
// adopted being as old as the entries' records (replicaOf). It is the move
// of project's entries alone (movesOf), as a run of project with --adopt
// books it: a run without --adopt reports, by it, whether one would
// (reportMoves, #1979 review, round 4, F6).
func (p *reconcilePlan) unmovable(upload string, moves []*reconcileMove, project string) (movePlan, string) {
	moves = p.movesOf(moves, project)
	if len(moves) == 0 {
		return movePlan{}, fmt.Sprintf("none of its moved entries is project %q's", project)
	}
	var s []standing
	var ats []string
	same := true
	for _, mv := range moves {
		ats = append(ats, mv.at)
		same = same && slices.Equal(mv.to, moves[0].to)
		for _, i := range mv.entries {
			s = append(s, standing{entry: i, at: mv.at, moved: true})
		}
	}
	if !same {
		slices.Sort(ats)
		return movePlan{}, fmt.Sprintf("its open entries under %s may have been moved to different locations listed, so which of the data there is theirs can't be told",
			strings.Join(quoted(ats), ", "))
	}
	multi := len(p.uploadProjects(upload)) > 1
	plan := movePlan{classes: map[string][]string{}}
	var wait *moveWait // for the first copy whose data isn't ready yet
	waitWhy := ""
	for _, k := range moves[0].to {
		all := slices.Clone(s)
		for _, x := range p.standingFor(k, upload) {
			if !slices.ContainsFunc(all, func(y standing) bool { return y.entry == x.entry }) {
				all = append(all, x)
			}
		}
		u := p.req.Listings[p.byKey[k]].Uploads[upload]
		owners := p.owners(upload, all)
		if code, why := p.unadoptableFor(project, upload, u, all, owners); code != "" {
			if code != ReconcileNoFinalManifest && code != ReconcileRecent {
				return movePlan{}, fmt.Sprintf("the data under %q isn't adopted: %s", k, why)
			}
			// A move refused for good doesn't wait for data it can't read
			// yet, so the refusal is reported on the first run (#2053).
			if refused := p.refusedFor(project, upload, all, owners); refused != "" {
				return movePlan{}, fmt.Sprintf("the data under %q isn't adopted: %s", k, refused)
			}
			if refused := p.looseRefusal(upload, project); refused != "" {
				return movePlan{}, refused
			}
			// Its classes may change while its upload runs, so they aren't
			// checked yet; a later copy's, which is ready, are final, and
			// one that refuses the move for good is reported first (#2059
			// review, round 2).
			if wait == nil {
				wait, waitWhy = &moveWait{project: project, key: k, why: why}, fmt.Sprintf("the data under %q isn't adopted: %s", k, why)
			}
			continue
		}
		free := p.free(k, upload)
		for _, x := range s {
			if !multi {
				break
			}
			e := &p.out.Entries[x.entry]
			c := e.listedClass()
			if _, ok := free[c]; !ok {
				return movePlan{}, fmt.Sprintf("the data under %q isn't adopted: its upload's entries are in more than one project (%s), "+
					"and none of its data there is in %q, the class of entry %q, so which of it is project %q's can't be told",
					k, strings.Join(quoted(p.uploadProjects(upload)), ", "), c, e.ID, project)
			}
			if owner, names := p.owner(k, upload, c); owner != project {
				return movePlan{}, fmt.Sprintf("the data under %q isn't adopted: its upload's entries are in more than one project, "+
					"and entries of %s may each stand for its data there in %q, so which of it is project %q's can't be told",
					k, strings.Join(quoted(names), ", "), c, project)
			}
		}
		plan.classes[k] = p.ownedClasses(k, upload, project)
		for _, c := range plan.classes[k] {
			if m := u.Data[c]; m.Oldest.IsZero() || m.Newest.IsZero() {
				return movePlan{}, fmt.Sprintf("the data under %q isn't adopted: its listing gives no time it was stored, so when it was moved can't be told", k)
			}
		}
	}
	if wait != nil {
		return movePlan{waits: wait}, waitWhy
	}
	entries := make([]int, 0, len(s)+len(p.loose[upload]))
	for _, x := range s {
		entries = append(entries, x.entry)
	}
	if refused := p.looseRefusal(upload, project); refused != "" {
		return movePlan{}, refused
	}
	for _, i := range p.loose[upload] {
		e := &p.out.Entries[i]
		if e.recentAt(p.cutoff) {
			return movePlan{}, fmt.Sprintf("%s, and was recorded within %s of the snapshot, so the listing may not show all of it yet; reconcile it again later",
				looseName(e), p.req.MinAge)
		}
		entries = append(entries, i)
	}
	for _, i := range entries {
		plan.latestStart = latest(plan.latestStart, p.out.Entries[i].recordedAt())
		plan.written = latest(plan.written, p.out.Entries[i].written())
	}
	plan.replica = p.replicaOf(upload, entries, plan.classes)
	return plan, ""
}

// looseRefusal is why upload's loose entries can't be closed in a move of
// project's entries, for a reason no wait clears, or "": the upload is
// stored under more than one location listed, so which of it they stand
// for can't be told, or one is another project's. So unmovable reports it
// before a wait for data that isn't ready, as it does a refusal (#2053
// review).
func (p *reconcilePlan) looseRefusal(upload, project string) string {
	for _, i := range p.loose[upload] {
		e := &p.out.Entries[i]
		switch {
		case len(p.holders[upload]) > 1:
			return fmt.Sprintf("%s, which is stored under more than one location listed (%s), so it can't be closed in the move",
				looseName(e), strings.Join(quoted(p.holders[upload]), ", "))
		case e.Project != project:
			return fmt.Sprintf("%s, and a run of project %q doesn't change it", looseName(e), project)
		}
	}
	return ""
}

// looseName names e, a loose entry, in a reason a move isn't booked.
func looseName(e *AccrualEntry) string {
	return fmt.Sprintf("entry %q (project %q, with no location) may stand for part of its upload", e.ID, e.Project)
}

// standing is an open entry that may stand for part of an upload's data
// listed somewhere, but counts less than it: one recorded, or matched,
// where none of its upload is stored (moved); one with no location matched
// to no one location (loose); or one recorded there none of whose data is
// in its class there now (here).
type standing struct {
	entry int
	at    string // where it is recorded, or matched; "" for none
	moved bool
	here  bool
}

// looseCover is the one location listed whose data of upload the
// upload's loose entries (ambiguous, or not found) stand for, or "": the
// one location holding its data that no other open entry stands for,
// where they count at least what it stores, class by class, in bytes and
// objects (#1969 review, round 4). Elsewhere, or with more than one such
// location, the data is reported untracked, naming them, since they may
// stand for some of it but can't for all of it. A moved entry's cover
// that counted them leaves no such location: its upload is then at one
// location no open entry is recorded under, which the cover tracks, and
// every other location holding it has open entries of its own.
func (p *reconcilePlan) looseCover(upload string) string {
	loose := p.loose[upload]
	if len(loose) == 0 {
		return ""
	}
	var free []string
	for _, k := range p.holders[upload] {
		if !p.tracked[[2]string{k, upload}] && len(p.moved[[2]string{k, upload}]) == 0 {
			free = append(free, k)
		}
	}
	if len(free) != 1 || !p.counts(loose, p.req.Listings[p.byKey[free[0]]].Uploads[upload].Data) {
		return ""
	}
	return free[0]
}

// standingFor is the open entries that may stand for part of upload's
// data under key, but count less: the moved entries whose cover failed,
// then its loose entries, which don't cover it.
func (p *reconcilePlan) standingFor(key, upload string) []standing {
	out := slices.Clone(p.moved[[2]string{key, upload}])
	for _, i := range p.loose[upload] {
		out = append(out, standing{entry: i})
	}
	return out
}

// describe names the entries s, which may stand for part of some data,
// for a reason.
func (p *reconcilePlan) describe(s []standing) string {
	if len(s) == 1 {
		return p.named(s) + " may stand for part of it, and stays open"
	}
	return p.named(s) + " may each stand for part of it, and stay open"
}

// named names the entries s.
func (p *reconcilePlan) named(s []standing) string {
	var names []string
	for _, x := range s {
		e := &p.out.Entries[x.entry]
		if x.moved {
			names = append(names, fmt.Sprintf("entry %q (project %q, under %q, where none of its upload is stored: moved)", e.ID, e.Project, x.at))
			continue
		}
		if x.here {
			names = append(names, fmt.Sprintf("entry %q (project %q, under %q, where none, or less, of its upload is in its class now)", e.ID, e.Project, x.at))
			continue
		}
		names = append(names, fmt.Sprintf("entry %q (project %q, with no location, matched to no one location)", e.ID, e.Project))
	}
	return strings.Join(names, ", ")
}

// owners is the projects whose open entries may stand for upload's data
// under key: those of s, the entries that may stand for part of it; else
// those of every open entry of the upload, whose data this is another
// copy of. A run with a project adopts it only into one of them, or when
// there are none, so that its spend doesn't move from one project to
// another (#1969 review, rounds 3 and 4).
func (p *reconcilePlan) owners(upload string, s []standing) []string {
	set := map[string]bool{}
	for _, x := range s {
		set[p.out.Entries[x.entry].Project] = true
	}
	if len(set) == 0 {
		for _, o := range p.opened[upload] {
			set[o[0]] = true
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// adoptAdvice is the run that adopts data owners' entries may stand for.
func adoptAdvice(owners []string) string {
	switch len(owners) {
	case 0:
		return "--adopt with a project"
	case 1:
		return fmt.Sprintf("budget reconcile %q --adopt", owners[0])
	}
	return "budget reconcile PROJECT --adopt, for one of " + strings.Join(quoted(owners), ", ") + ","
}

// counts reports whether the open entries idx count at least what data
// stores, class by class, in bytes and in objects, so that taking it for
// theirs counts it no lower (#1969 review, round 3).
func (p *reconcilePlan) counts(idx []int, data map[string]ListedClass) bool {
	counted := map[string]ListedClass{}
	for _, i := range idx {
		e := &p.out.Entries[i]
		if bytes, objects, ok := e.openSize(); ok {
			c := counted[e.listedClass()]
			counted[e.listedClass()] = ListedClass{Bytes: c.Bytes + bytes, Objects: c.Objects + objects}
		}
	}
	for class, m := range data {
		if c := counted[class]; c.Bytes < m.Bytes || c.Objects < m.Objects {
			return false
		}
	}
	return true
}

// refusedFor is why a run of project doesn't adopt upload's data, or "":
// an open entry of it is under a location the run doesn't list, which may
// stand for it; or its owners (the projects whose entries may stand for
// it) don't include project, and adopting it would count it there, and
// close their entry as gone on the next run, so its spend moved to project
// (#1969 review, rounds 3 and 4).
func (p *reconcilePlan) refusedFor(project, upload string, s []standing, owners []string) string {
	if why := p.openUnlisted(upload); why != "" {
		return why
	}
	if len(owners) == 0 || slices.Contains(owners, project) {
		return ""
	}
	who := ""
	if len(s) > 0 {
		who = p.describe(s)
	} else {
		var names []string
		for _, o := range p.opened[upload] {
			where := "with no location"
			if o[1] != "" {
				where = fmt.Sprintf("under %q", o[1])
			}
			names = append(names, fmt.Sprintf("project %q, %s", o[0], where))
		}
		who = "its upload's open entries (" + strings.Join(names, "; ") + ") stand for another copy of it, and may stand for this one"
	}
	return fmt.Sprintf("%s, so a run of project %q doesn't adopt it: %s opens it there", who, project, adoptAdvice(owners))
}

// openUnlisted is why no run adopts upload's data, whoever's run it is, or
// "": an open entry of it is under a location the run doesn't list, which
// may stand for it (refusedFor). Only a run that lists that location clears
// it, never waiting, so it is reported before data that isn't ready, or an
// entry recorded or closed within --min-age (#2053 review).
func (p *reconcilePlan) openUnlisted(upload string) string {
	for _, o := range p.opened[upload] {
		if _, listed := p.byKey[o[1]]; o[1] != "" && !listed {
			return fmt.Sprintf("its upload has an open entry under %q, which this run doesn't list, and which may stand for it, so it isn't adopted: "+
				"a run that lists it (--location %s) checks there", o[1], o[1])
		}
	}
	return ""
}

// untracked reports, or with Adopt opens entries for, the data under each
// location listed that no open entry stands for, and the data of each
// upload moved there whose entries the run closed (planMoves). Where the
// upload's open entries are in more than one project, and some may have
// been moved there, that data is divided by whose it is, by its class
// (owned, #1979 review, round 2).
func (p *reconcilePlan) untracked() error {
	for li, ls := range p.req.Listings {
		if ls.BucketMissing {
			continue
		}
		key := p.keys[li]
		for _, upload := range slices.Sorted(maps.Keys(ls.Uploads)) {
			u := ls.Uploads[upload]
			at := [2]string{key, upload}
			if md := p.movedTo[at]; md != nil {
				if err := p.openMoved(li, upload, u, md); err != nil {
					return err
				}
				continue
			}
			if rs := p.replicas[at]; len(rs) > 0 {
				if u = p.replicated(key, upload, u, rs); len(u.Data) == 0 {
					continue
				}
			}
			if cr := p.closedReps[at]; cr != nil {
				var err error
				if u, err = p.closedReplicated(li, upload, u, cr); err != nil {
					return err
				}
				if len(u.Data) == 0 {
					continue
				}
			}
			if claimed := p.claimed[at]; len(claimed) > 0 {
				if err := p.owned(li, upload, u, claimed); err != nil {
					return err
				}
			}
			if len(u.Data) == 0 || p.tracked[at] {
				continue
			}
			if len(p.moved[at]) == 0 && p.looseCover(upload) == key {
				continue // its loose entries stand for it
			}
			if len(p.claims[at]) > 0 && len(p.uploadProjects(upload)) > 1 {
				if err := p.owned(li, upload, u, u.Data); err != nil {
					return err
				}
				continue
			}
			if err := p.untrackedData(li, upload, u, p.standingFor(key, upload)); err != nil {
				return err
			}
		}
	}
	return nil
}

// replicated reports upload's data u under key in the classes rs names, of a
// move made by S3 Replication that no run has dated (ReconcileReplica): it
// isn't adopted, on any run, while the moved entries stay open (#1979
// review, round 3). It returns u without that data, which isn't claimed
// either.
func (p *reconcilePlan) replicated(key, upload string, u ListedUpload, rs map[string]string) ListedUpload {
	rest := maps.Clone(u.Data)
	x := ReconcileUntrackedData{Code: ReconcileReplica, Location: key, UploadID: upload, Data: map[string]ListedClass{}}
	var why string
	for _, class := range slices.Sorted(maps.Keys(rs)) {
		m, ok := rest[class]
		if !ok {
			continue
		}
		x.Data[class], x.Bytes, x.Objects, why = m, x.Bytes+m.Bytes, x.Objects+m.Objects, rs[class]
		delete(rest, class)
		delete(p.claimed[[2]string{key, upload}], class)
	}
	if len(x.Data) > 0 {
		x.Reason = "the data of an upload moved here, whose entries stay open where they are recorded: " + why +
			"; it isn't adopted, on this run or any later one, until a run with --adopt dates the move (--moved-at " + upload + "=TIME)"
		p.rep.Untracked = append(p.rep.Untracked, x)
	}
	u.Data = rest
	return u
}

// closedReplica is upload's data under a location that may be a copy made
// by S3 Replication of what its entries elsewhere, all closed there, stood
// for (closedReplicaOf).
type closedReplica struct {
	classes  map[string]bool // the classes of that data
	from     []string        // where those entries were recorded
	projects []string        // their projects
	// owners is the project each class's data is attributed to, "" where
	// whose it is can't be told: with the upload's entries, open or closed,
	// in one project, that project; otherwise the one project whose closed
	// entries there, and whose open entries anywhere, were in the class
	// (#1979 review, round 4, F4), where the data counts no more than they
	// stood for, in objects, and in bytes where they were measured (F7).
	owners map[string]string
	// claimants is, by class whose owner can't be told, the projects whose
	// entries were in it: more than one, none, or one whose entries stood
	// for less than the data (over).
	claimants map[string][]string
	// over is, by class, the one project whose entries were in it, where
	// the data counts more than they stood for (F7).
	over map[string]string
	// allProjects is the projects of those entries and of the upload's
	// open entries.
	allProjects []string
	// closedBy is, by project, the latest close of its entries there, to
	// which their storage is booked; startBy, by project, the latest Start
	// of those entries. --moved-at is no earlier than either (F8).
	closedBy map[string]time.Time
	startBy  map[string]time.Time
	why      string // why the listing can't date the copy
}

// classSize is what entries in a class stood for: their bytes and objects,
// and whether all of their bytes were measured.
type classSize struct {
	bytes, objects int64
	measured       bool
}

// add adds what e stands for in its last stored span: what it stood for
// when it was closed, or stands for now, open.
func (s *classSize) add(e *AccrualEntry) {
	spans, _ := e.timeline()
	if len(spans) == 0 {
		return
	}
	last := spans[len(spans)-1]
	s.bytes, s.objects, s.measured = s.bytes+last.bytes, s.objects+last.objects, s.measured && e.measured()
}

// counts reports whether s counts at least m: in objects, where it knows
// them, and in bytes, where they were measured.
func (s classSize) counts(m ListedClass) bool {
	return (s.objects <= 0 || m.Objects <= s.objects) && (!s.measured || m.Bytes <= s.bytes)
}

// classesOf is the classes of cr's data attributed to project ("" for the
// data whose owner can't be told), sorted.
func (cr *closedReplica) classesOf(project string) []string {
	var out []string
	for class, owner := range cr.owners {
		if owner == project {
			out = append(out, class)
		}
	}
	slices.Sort(out)
	return out
}

// advice is what books, or doesn't, upload's data in classes, which cr
// attributes to project, from no earlier than from (movedAtFrom).
func (cr *closedReplica) advice(upload, project string, classes []string, from time.Time) string {
	by := ""
	if len(cr.projects) > 1 {
		by = fmt.Sprintf("its entries there are in projects %s, and only project %q's were in %s, so it is project %q's by its class: ",
			strings.Join(quoted(cr.projects), ", "), project, strings.Join(quoted(classes), ", "), project)
	}
	return fmt.Sprintf("%sit isn't adopted, on this run or any later one, until a run with --adopt dates it: budget reconcile %q --adopt "+
		"--moved-at %s=TIME, TIME being when the copy here was made, at or after %s, when their storage is booked to",
		by, project, upload, from.UTC().Format(time.RFC3339))
}

// closedReplicaOf is upload's data under listing li that may be a copy made
// by S3 Replication of what its entries elsewhere stood for, which are all
// closed where they were recorded (of entries, upload's), or nil (#1979
// review, round 3, point 3). A run that doesn't list where a replicated
// upload is now closes its entries as gone, and the copy keeps their data's
// LastModified, so a later run that lists it can't date it either: adopting
// it, or opening it in a class none of the entries there is in, would book
// the move another way. The data in each class that no open entry recorded
// there is in is such a copy where its earliest LastModified is no later
// than the latest the ledger knows those closed entries' data was written
// (written), as replicaOf tells a move. Not where an entry there has less
// of its data in its class now (here), since a lifecycle rule, which keeps
// LastModified too, may have moved it into another class; nor where a moved
// entry may stand for it (claims), which planMoves decides.
func (p *reconcilePlan) closedReplicaOf(li int, upload string, entries []int) *closedReplica {
	ls := p.req.Listings[li]
	key := p.keys[li]
	at := [2]string{key, upload}
	u := ls.Uploads[upload]
	if ls.BucketMissing || len(u.Data) == 0 || len(p.claims[at]) > 0 || len(p.here[at]) > 0 {
		return nil
	}
	open := map[string]bool{} // where the upload's open entries are recorded
	for _, i := range entries {
		if _, _, ok := p.out.Entries[i].openSize(); ok {
			loc, _ := canonicalLocation(p.out.Entries[i].Location)
			open[loc] = true
		}
	}
	cr := &closedReplica{classes: map[string]bool{}, owners: map[string]string{}, claimants: map[string][]string{}, over: map[string]string{},
		closedBy: map[string]time.Time{}, startBy: map[string]time.Time{}}
	var written, closedAt time.Time
	from, projects := map[string]bool{}, map[string]bool{}
	inClass := map[string]map[string]bool{} // by class, the projects of the closed entries in it
	openIn := map[string]map[string]bool{}  // by class, the projects of the upload's open entries in it
	sizes := map[[2]string]*classSize{}     // by class and project, what those entries stood for
	in := func(by map[string]map[string]bool, e *AccrualEntry) {
		class := e.listedClass()
		if by[class] == nil {
			by[class] = map[string]bool{}
		}
		by[class][e.Project] = true
		k := [2]string{class, e.Project}
		if sizes[k] == nil {
			sizes[k] = &classSize{measured: true}
		}
		sizes[k].add(e)
	}
	for _, i := range entries {
		e := &p.out.Entries[i]
		if _, _, ok := e.openSize(); ok {
			in(openIn, e)
			continue
		}
		loc, err := canonicalLocation(e.Location)
		if err != nil || loc == "" || loc == key || open[loc] {
			continue
		}
		end, closed := e.ClosedAt()
		if !closed {
			continue
		}
		written, closedAt = latest(written, e.written()), latest(closedAt, end)
		cr.closedBy[e.Project] = latest(cr.closedBy[e.Project], end)
		cr.startBy[e.Project] = latest(cr.startBy[e.Project], e.recordedAt().UTC())
		from[loc], projects[e.Project] = true, true
		in(inClass, e)
	}
	if written.IsZero() {
		return nil
	}
	data := u.Data
	if len(p.openOf(p.groups[at])) > 0 {
		data = p.free(key, upload)
	}
	var oldest time.Time
	for class, m := range data {
		if len(inClass[class]) == 0 && len(openIn[class]) > 0 {
			continue // another copy of an open entry's data, not of closed entries' (F8)
		}
		if !m.Oldest.IsZero() && !m.Oldest.After(written) {
			cr.classes[class] = true
			if oldest.IsZero() || m.Oldest.Before(oldest) {
				oldest = m.Oldest
			}
		}
	}
	if len(cr.classes) == 0 {
		return nil
	}
	cr.from, cr.projects = slices.Sorted(maps.Keys(from)), slices.Sorted(maps.Keys(projects))
	all := maps.Clone(projects)
	for _, o := range p.uploadProjects(upload) {
		all[o] = true
	}
	cr.allProjects = slices.Sorted(maps.Keys(all))
	for class := range cr.classes {
		cands := maps.Clone(inClass[class])
		if cands == nil {
			cands = map[string]bool{}
		}
		maps.Copy(cands, openIn[class])
		switch {
		case len(all) == 1:
			cr.owners[class] = slices.Collect(maps.Keys(all))[0]
		case len(cands) == 1:
			o := slices.Collect(maps.Keys(cands))[0]
			if !sizes[[2]string{class, o}].counts(data[class]) {
				cr.owners[class], cr.claimants[class], cr.over[class] = "", []string{o}, o
				continue
			}
			cr.owners[class] = o
		default:
			cr.owners[class] = ""
			cr.claimants[class] = slices.Sorted(maps.Keys(cands))
		}
	}
	cr.why = fmt.Sprintf("its data here was last modified as early as %s, no later than the data of its entries under %s was written, "+
		"as the ledger knows it (%s), and those entries were closed there by %s: a copy made by S3 Replication keeps the LastModified of "+
		"what it copies, so this may be a copy of what they stood for, and when it was made can't be told from the listing",
		oldest.UTC().Format(time.RFC3339), strings.Join(quoted(cr.from), ", "), written.UTC().Format(time.RFC3339),
		closedAt.UTC().Format(time.RFC3339))
	return cr
}

// datesClosedReplica checks --moved-at UPLOAD=at for an upload this run
// finds no move of (planMoves), which the run then books (closedReplicated):
// its data under a location listed must be a copy made by S3 Replication of
// what its closed entries elsewhere stood for (closedReps), in a class that
// is the run's project's (owners); at no earlier than the latest close of
// the project's entries there, to which their storage is booked, so the copy
// doesn't overlap it, nor than their latest Start, so no project is booked
// before its entry existed, and no later than the snapshot; and the data
// adoptable, as untracked data is (#1979 review, round 3, point 3, and round
// 4, F4). A project none of whose entries there is closed has nothing to
// bound at, and is refused (F8).
func (p *reconcilePlan) datesClosedReplica(upload string, at time.Time) error {
	arg := movedAtArg(upload, at)
	var keys []string
	for k := range p.closedReps {
		if k[1] == upload {
			keys = append(keys, k[0])
		}
	}
	if len(keys) == 0 {
		return fmt.Errorf("%w %s: this run finds no move of upload %q by project %q's entries to book, nor a copy of it made by "+
			"S3 Replication where its entries elsewhere are closed", ErrMovedAt, arg, upload, p.req.Project)
	}
	slices.Sort(keys)
	dated := false
	for _, k := range keys {
		cr := p.closedReps[[2]string{k, upload}]
		if len(cr.classesOf(p.req.Project)) == 0 {
			continue
		}
		dated = true
		closed := cr.closedBy[p.req.Project]
		if closed.IsZero() {
			return fmt.Errorf("%w %s: none of project %q's entries there is closed, so nothing bounds when the copy under %q was made, "+
				"and this run doesn't book it", ErrMovedAt, arg, p.req.Project, k)
		}
		if lower, why := p.movedAtFrom(k, upload, p.req.Project, cr); at.Before(lower) || at.After(p.at) {
			return fmt.Errorf("%w %s: it isn't between %s, %s, and %s, the snapshot",
				ErrMovedAt, arg, lower.Format(time.RFC3339), why, p.at.Format(time.RFC3339))
		}
		if code, why := p.unadoptable(upload, p.req.Listings[p.byKey[k]].Uploads[upload], nil, []string{p.req.Project}); code != "" {
			return fmt.Errorf("%w %s: this run doesn't book it: the data under %q isn't adopted: %s", ErrMovedAt, arg, k, why)
		}
	}
	if !dated {
		var owners []string
		for _, k := range keys {
			for _, o := range p.closedReps[[2]string{k, upload}].owners {
				if o != "" && !slices.Contains(owners, o) {
					owners = append(owners, o)
				}
			}
		}
		slices.Sort(owners)
		whose := "whose it is can't be told"
		if len(owners) > 0 {
			whose = "it is project " + strings.Join(quoted(owners), ", ") + "'s by its class"
		}
		var uncounted []string // the classes whose it is can't be told
		for _, k := range keys {
			for class, o := range p.closedReps[[2]string{k, upload}].owners {
				if o == "" && !slices.Contains(uncounted, class) {
					uncounted = append(uncounted, class)
				}
			}
		}
		slices.Sort(uncounted)
		hint := ""
		if len(uncounted) > 0 {
			class := "CLASS"
			if len(uncounted) == 1 {
				class = uncounted[0]
			}
			hint = fmt.Sprintf("; its data in %s, whose it is can't be told, is counted by no project's budget, and --attribute %s:%s=TIME --note TEXT "+
				"attributes it by hand to the run's project, TIME being when the copy was made", strings.Join(quoted(uncounted), ", "), upload, class)
		}
		return fmt.Errorf("%w %s: the data under %s may be a copy of what entries of other projects stood for, and %s, so this run of project %q doesn't adopt it%s",
			ErrMovedAt, arg, strings.Join(quoted(keys), ", "), whose, p.req.Project, hint)
	}
	p.closedDated[upload] = at
	return nil
}

// closedReplicated reports upload's data u under listing li in the classes
// cr names, which may be a copy made by S3 Replication of what its closed
// entries elsewhere stood for (closedReplicaOf), as replica, not adopted, by
// the project each class is attributed to (owners); or, where --moved-at
// dates it (closedDated), opens the run's project's from then, no earlier
// than its entries' close (datesClosedReplica), so the copy is counted once,
// and not beside their booked storage (#1979 review, round 3, point 3). The
// data whose owner can't be told is reported, on every run, as counted by
// no project, with its rate and a month of it (uncounted, round 4, F4). It
// returns u without that data.
func (p *reconcilePlan) closedReplicated(li int, upload string, u ListedUpload, cr *closedReplica) (ListedUpload, error) {
	ls := p.req.Listings[li]
	key := p.keys[li]
	rest := maps.Clone(u.Data)
	data := map[string]ListedClass{}
	for _, class := range slices.Sorted(maps.Keys(cr.classes)) {
		if m, ok := rest[class]; ok {
			data[class] = m
			delete(rest, class)
		}
	}
	u.Data = rest
	owners := map[string][]string{} // the classes listed, by owner
	for _, class := range slices.Sorted(maps.Keys(data)) {
		owners[cr.owners[class]] = append(owners[cr.owners[class]], class)
	}
	for _, owner := range slices.Sorted(maps.Keys(owners)) {
		classes := owners[owner]
		if at, ok := p.closedDated[upload]; ok && owner != "" && owner == p.req.Project {
			detail := fmt.Sprintf("a copy made here by S3 Replication of what project %q's entries under %s stood for, which were closed by %s, "+
				"adopted into project %q from when the copy was made, as --moved-at dates it: no earlier than their close, so it isn't counted "+
				"beside their storage", owner, strings.Join(quoted(cr.from), ", "), cr.closedBy[owner].UTC().Format(time.RFC3339), owner)
			for _, class := range classes {
				if err := p.openFrom(at, owner, upload, key, ls.Region, class, data[class], ReconcileMovedOpened, detail, nil); err != nil {
					return u, err
				}
			}
			continue
		}
		if owner == "" {
			for _, class := range classes {
				if a, ok := p.attrs[[2]string{upload, class}]; ok {
					if err := p.attribute(li, upload, u, class, data[class], cr, a); err != nil {
						return u, err
					}
					continue
				}
				p.rep.Untracked = append(p.rep.Untracked, p.uncounted(key, ls.Region, upload, class, data[class], cr))
			}
			continue
		}
		from, _ := p.movedAtFrom(key, upload, owner, cr)
		x := ReconcileUntrackedData{Code: ReconcileReplica, Location: key, UploadID: upload, Data: map[string]ListedClass{},
			Reason: cr.why + "; " + cr.advice(upload, owner, classes, from)}
		for _, class := range classes {
			m := data[class]
			x.Data[class], x.Bytes, x.Objects = m, x.Bytes+m.Bytes, x.Objects+m.Objects
		}
		p.rep.Untracked = append(p.rep.Untracked, x)
	}
	return u, nil
}

// booked is the latest close, or record, of the entries cr's data may be a
// copy of, of every project: their storage is booked to then, so data
// attributed by hand from no earlier than it isn't counted beside it.
func (cr *closedReplica) booked() time.Time {
	var t time.Time
	for _, c := range cr.closedBy {
		t = latest(t, c)
	}
	for _, s := range cr.startBy {
		t = latest(t, s)
	}
	return t
}

// attributeFrom is the earliest --attribute may date upload's data under key
// in class from, which cr leaves counted by no project's budget, and what
// that time is: the latest close, or record, of the entries it may be a copy
// of (booked), or the latest close of the upload's entries there in class,
// whichever is later. Their storage is booked to then, so data attributed
// from no earlier than it isn't counted beside either (#2058 review, L1).
func (p *reconcilePlan) attributeFrom(key, upload, class string, cr *closedReplica) (time.Time, string) {
	lower := cr.booked()
	why := fmt.Sprintf("the latest close, or record, of the entries under %s it may be a copy of, to which their storage is booked",
		strings.Join(quoted(cr.from), ", "))
	if here := p.closedHere(key, upload, class); here.After(lower) {
		lower = here
		why = fmt.Sprintf("the latest close of its upload's entries here in %q, to which their storage here is booked", class)
	}
	return lower.UTC(), why
}

// closedHere is the latest close of upload's entries under key in class,
// of every project, or zero for none: their storage there is booked to
// then, so data opened there in class from no earlier than it isn't counted
// beside it (#2058 review, L1 and round 2).
func (p *reconcilePlan) closedHere(key, upload, class string) time.Time {
	var t time.Time
	for i := range p.out.Entries {
		e := &p.out.Entries[i]
		if e.UploadID != upload || e.listedClass() != class {
			continue
		}
		if loc, err := canonicalLocation(e.Location); err != nil || loc != key {
			continue
		}
		if end, closed := e.ClosedAt(); closed {
			t = latest(t, end)
		}
	}
	return t.UTC()
}

// movedAtFrom is the earliest --moved-at may date project's share of
// upload's copy under key, which cr may be a copy of, and what that time is:
// the latest close, or record, of project's entries it may be a copy of
// (closedBy, startBy), or the latest close of the upload's entries there in
// a class of that share, whichever is later (#2058 review, round 2).
func (p *reconcilePlan) movedAtFrom(key, upload, project string, cr *closedReplica) (time.Time, string) {
	lower := latest(cr.closedBy[project], cr.startBy[project])
	why := fmt.Sprintf("when project %q's entries under %s were closed, which books their storage to then", project, strings.Join(quoted(cr.from), ", "))
	for _, class := range cr.classesOf(project) {
		if here := p.closedHere(key, upload, class); here.After(lower) {
			lower = here
			why = fmt.Sprintf("the latest close of its upload's entries under %q in %q, which books their storage there to then", key, class)
		}
	}
	return lower.UTC(), why
}

// sighting is the ledger's first sighting of upload's data under key in
// class, and whether there is one.
func (p *reconcilePlan) sighting(key, upload, class string) (AccrualSighting, bool) {
	want := AccrualSighting{UploadID: upload, Location: key, Class: class}
	i := slices.IndexFunc(p.out.Sightings, func(s AccrualSighting) bool { return compareSightings(s, want) == 0 })
	if i < 0 {
		return AccrualSighting{}, false
	}
	return p.out.Sightings[i], true
}

// sight is when upload's data under key in class, which the run reports
// counted by no project's budget, was first listed so: at its first
// sighting, or at the snapshot, whichever is earlier; with none recorded,
// the run records the snapshot as its first sighting (#2036).
func (p *reconcilePlan) sight(key, upload, class string) time.Time {
	if s, ok := p.sighting(key, upload, class); ok {
		if s.At.Before(p.at) {
			return s.At.UTC()
		}
		return p.at
	}
	p.out.Sightings = append(p.out.Sightings, AccrualSighting{UploadID: upload, Location: key, Class: class, At: p.at})
	p.rep.SightingsRecorded++
	return p.at
}

// sweepSightings removes each first sighting of data under a location the
// run listed, its bucket there, that is gone from there, or counted: an open
// entry of its upload is recorded there in its class, which --attribute,
// --adopt or a move opened. The rest are kept, whatever the run reports
// the data as: once the entries it may be a copy of settle away, it is plain
// untracked, and still counted by no project's budget, and an adoption of it
// is dated from its sighting (#2058 review, L2). One under a location the
// run didn't list, or whose bucket S3 says is missing, is kept. They are
// sorted.
func (p *reconcilePlan) sweepSightings() {
	counted := map[[3]string]bool{} // by location, upload and class
	for i := range p.out.Entries {
		e := &p.out.Entries[i]
		if _, _, open := e.openSize(); !open {
			continue
		}
		if loc, err := canonicalLocation(e.Location); err == nil && loc != "" {
			counted[[3]string{loc, e.UploadID, e.listedClass()}] = true
		}
	}
	var kept []AccrualSighting
	for _, s := range p.out.Sightings {
		if li, listed := p.byKey[s.Location]; listed && !p.req.Listings[li].BucketMissing {
			// An upload left unmeasured is there, its classes not known:
			// removed, its sighting was recorded again by the next run that
			// counted it, later, which errs low (#2106 delta review, round 2).
			u := p.req.Listings[li].Uploads[s.UploadID]
			_, there := u.Data[s.Class]
			if !there && u.Unmeasured == "" || counted[[3]string{s.Location, s.UploadID, s.Class}] {
				p.rep.SightingsRemoved++
				continue
			}
		}
		kept = append(kept, s)
	}
	slices.SortFunc(kept, compareSightings)
	p.out.Sightings = kept
}

// attribute opens upload's data m under listing li in class, which cr leaves
// counted by no project's budget (uncounted), in the run's project from
// a.At, by hand (--attribute, #2036): its origin hand, recording the
// snapshot and the run's note. a.At is no earlier than the latest close, or
// record, of the entries it may be a copy of, or of the latest close of its
// upload's entries there in class (attributeFrom), to which their storage is
// booked, so it isn't counted beside it, and no later than when it was
// first listed so (sight), so the operator's wait isn't left out; and the
// data is adoptable, as untracked data is.
func (p *reconcilePlan) attribute(li int, upload string, u ListedUpload, class string, m ListedClass, cr *closedReplica, a ReconcileAttribute) error {
	key, region := p.keys[li], p.req.Listings[li].Region
	p.attrUsed[[2]string{upload, class}] = true
	lower, why := p.attributeFrom(key, upload, class, cr)
	upper, until := p.at, "the snapshot"
	if s, ok := p.sighting(key, upload, class); ok && s.At.Before(p.at) {
		upper, until = s.At.UTC(), "when an --apply run first listed it here counted by no project's budget"
	}
	if a.At.Before(lower) || a.At.After(upper) {
		return fmt.Errorf("%w %s: it isn't between %s, %s, and %s, %s", ErrAttribute, a.arg(), lower.Format(time.RFC3339), why,
			upper.Format(time.RFC3339), until)
	}
	if code, why := p.unadoptableFor(p.req.Project, upload, u, nil, []string{p.req.Project}); code != "" {
		return fmt.Errorf("%w %s: the data under %q isn't adopted: %s", ErrAttribute, a.arg(), key, why)
	}
	detail := fmt.Sprintf("counted by no project's budget, since whose it is can't be told (entries of %s under %s, closed by %s, may each "+
		"have stood for it), and attributed by hand to project %q from %s, as --attribute dates it: no earlier than their latest close, or "+
		"record, or any close of its upload's entries here in its class, so it isn't counted beside their storage",
		strings.Join(quoted(cr.allProjects), ", "), strings.Join(quoted(cr.from), ", "), cr.booked().UTC().Format(time.RFC3339),
		p.req.Project, a.At.Format(time.RFC3339))
	if err := p.openFrom(a.At, p.req.Project, upload, key, region, class, m, ReconcileAttributed, detail, nil); err != nil {
		return err
	}
	e := &p.out.Entries[len(p.out.Entries)-1]
	e.Origin, e.Hand = AccrualByHand, AccrualHand{Op: HandAttribute, At: p.at, Note: p.req.Note}
	if err := e.Validate(); err != nil {
		return fmt.Errorf("reconcile: attribute upload %q's data in %q: %w", upload, class, err)
	}
	return nil
}

// unusedAttributes refuses each Attribute the run found no data for: none
// of its upload in its class that the run reports counted by no project's
// budget. Where that data is a project's by its class, the run that books
// it, with --moved-at, is named.
func (p *reconcilePlan) unusedAttributes() error {
	for _, k := range slices.SortedFunc(maps.Keys(p.attrs), func(a, b [2]string) int { return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1])) }) {
		if p.attrUsed[k] {
			continue
		}
		a := p.attrs[k]
		for _, at := range slices.SortedFunc(maps.Keys(p.closedReps), func(a, b [2]string) int { return strings.Compare(a[0], b[0]) }) {
			cr := p.closedReps[at]
			if o := cr.owners[k[1]]; at[1] == k[0] && cr.classes[k[1]] && o != "" {
				return fmt.Errorf("%w %s: its data under %q in %q is project %q's by its class: budget reconcile %q --adopt --moved-at %s=TIME "+
					"books it, TIME being when the copy there was made", ErrAttribute, a.arg(), at[0], k[1], o, o, k[0])
			}
		}
		return fmt.Errorf("%w %s: this run finds no data of upload %q in %q counted by no project's budget, which is all --attribute opens: "+
			"a run reports such data as replica, with its rate and a month of it (uncounted_monthly)", ErrAttribute, a.arg(), k[0], k[1])
	}
	return nil
}

// uncounted reports upload's data m under key, in region, in class: a copy
// made by S3 Replication of what entries of more than one project, closed
// elsewhere, stood for in class, whose it is can't be told (cr.owners). No
// run adopts it, so no project's budget counts it, which errs low, and the
// budget gate doesn't see it; the report gives its rate there and a month of
// it at that rate, what is left out each month it is listed so (#1979
// review, round 4, F4).
func (p *reconcilePlan) uncounted(key, region, upload, class string, m ListedClass, cr *closedReplica) ReconcileUntrackedData {
	c := config.StorageClassStandard
	if parsed, err := pricingfallback.ParseStorageClass(class); err == nil {
		c = parsed
	}
	e := AccrualEntry{UploadID: upload, Location: key, Class: c, Region: region, StoredBytes: m.Bytes, Objects: m.Objects,
		MinDays: pricingfallback.MinStorageDays(c), Start: p.at, AccrueFrom: p.at, Origin: AccrualReconciled,
		Small: p.listedSmall(key, upload, class, m, nil)} // #2275: as an entry opened of it is billed
	p.open(&e)
	rate, month := e.Rate, e.monthly(m.Bytes, m.Objects)
	first := p.sight(key, upload, class)
	from, _ := p.attributeFrom(key, upload, class, cr)
	in := fmt.Sprintf("entries of %s were in %q", strings.Join(quoted(cr.claimants[class]), ", "), class)
	switch {
	case cr.over[class] != "":
		in = fmt.Sprintf("its data here is more than entries of %q in %q stood for, so part of it may be a copy of another project's "+
			"entries, which a replication rule's destination class puts in this class too", cr.over[class], class)
	case len(cr.claimants[class]) == 0:
		in = fmt.Sprintf("none of them was in %q, as a copy, or a lifecycle rule, into another class leaves it", class)
	}
	return ReconcileUntrackedData{
		Code: ReconcileReplica, Location: key, UploadID: upload, Data: map[string]ListedClass{class: m}, Bytes: m.Bytes, Objects: m.Objects,
		Rate: &rate, Uncounted: &month, FirstListed: first,
		Reason: fmt.Sprintf("%s; the upload's entries are in projects %s, and %s, so whose it is can't be told: it isn't adopted into any "+
			"of them, on this run or any later one, while it is listed here, so no project's budget counts it, which errs low, and the "+
			"budget gate doesn't see it: about $%.2f a month (net) at its rate here, $%.4f a GB-month; it was first listed here so at %s, "+
			"and a run of the project whose it is attributes it by hand: budget reconcile PROJECT --adopt --attribute %s:%s=TIME --note TEXT, "+
			"TIME being when the copy here was made, between %s and %s",
			cr.why, strings.Join(quoted(cr.allProjects), ", "), in, month.NetCost, rate.Net, first.Format(time.RFC3339),
			upload, class, from.Format(time.RFC3339), first.Format(time.RFC3339)),
	}
}

// openMoved opens, in the run's project, the data of upload u, moved under
// listing li, whose entries the run closed (md, planMoves): each class that
// is the project's, from the earliest LastModified of its data there in
// that class, when its copy there began, as S3 bills the copy (#1979
// review, rounds 2 and 3), or from when --moved-at dates a move made by S3
// Replication (md.at). That is before the snapshot: data stored within
// MinAge of it isn't adopted (unadoptable), and --moved-at is no later. The
// rest of the data there that no open entry recorded there stands for is
// another project's, or no one's by its class, and is reported (owned).
func (p *reconcilePlan) openMoved(li int, upload string, u ListedUpload, md *movedData) error {
	ls := p.req.Listings[li]
	key := p.keys[li]
	detail := fmt.Sprintf("the data of an upload moved here from %s, where its entries are closed when the move ended (moved_closed), "+
		"adopted into project %q from when the first of it in its class was stored here, as S3 bills the copy: the move is counted high "+
		"by at most the dearer of the two rates over it, from the first copy here to the last, and low only if the old copy was deleted "+
		"after the move ended, and after every snapshot that saw it", strings.Join(quoted(md.from), ", "), p.req.Project)
	if !md.at.IsZero() {
		detail = fmt.Sprintf("the data of an upload moved here by S3 Replication from %s, where its entries are closed when the copy here was "+
			"made (moved_closed), adopted into project %q from then, as --moved-at dates it: S3 Replication keeps the LastModified of what it "+
			"copies, so the listing can't date it, and the old copy's cost after then, past the last snapshot that saw it, isn't booked",
			strings.Join(quoted(md.from), ", "), p.req.Project)
	}
	for _, class := range md.classes {
		start, d := cmp.Or(md.at, u.Data[class].Oldest), detail
		if md.bound != nil {
			start, d = md.bound.starts[class], md.bound.detail(class, md.from, p.req.Project)
		}
		if err := p.openFrom(start, p.req.Project, upload, key, ls.Region, class, u.Data[class], ReconcileMovedOpened, d, nil); err != nil {
			return err
		}
	}
	rest := p.free(key, upload)
	for _, class := range md.classes {
		delete(rest, class)
	}
	if len(rest) == 0 {
		return nil
	}
	return p.owned(li, upload, u, rest)
}

// owned reports data, upload u's data under listing li in classes none of
// its open entries recorded there is in, divided by whose it is, by its
// class (owner, #1979 review, round 2). Each project's share is reported,
// or adopted, as untracked data that project's entries may stand for
// (untrackedData): a run adopts only its own project's, so a move of one
// project's share doesn't book another's to it. The data that is no one
// project's by its class is reported as mixed_projects, naming the
// projects, and not adopted.
func (p *reconcilePlan) owned(li int, upload string, u ListedUpload, data map[string]ListedClass) error {
	key := p.keys[li]
	parts := map[string]map[string]ListedClass{}
	for class, m := range data {
		owner, _ := p.owner(key, upload, class)
		if parts[owner] == nil {
			parts[owner] = map[string]ListedClass{}
		}
		parts[owner][class] = m
	}
	for _, owner := range slices.Sorted(maps.Keys(parts)) {
		if owner == "" {
			for _, class := range slices.Sorted(maps.Keys(parts[owner])) {
				_, names := p.owner(key, upload, class)
				m := parts[owner][class]
				p.rep.Untracked = append(p.rep.Untracked, ReconcileUntrackedData{
					Code: ReconcileMixedProjects, Location: key, UploadID: upload, Data: map[string]ListedClass{class: m},
					Bytes: m.Bytes, Objects: m.Objects, Reason: p.unattributable(upload, class, names),
				})
			}
			continue
		}
		var s []standing
		for _, x := range p.claimants(key, upload) {
			if p.out.Entries[x.entry].Project == owner {
				s = append(s, x)
			}
		}
		part := u
		part.Data = parts[owner]
		if err := p.untrackedData(li, upload, part, s); err != nil {
			return err
		}
	}
	return nil
}

// untrackedData reports, or with Adopt opens entries for, u, upload's data
// under listing li that no open entry stands for in full, which the
// entries s may stand for part of.
func (p *reconcilePlan) untrackedData(li int, upload string, u ListedUpload, s []standing) error {
	ls := p.req.Listings[li]
	key := p.keys[li]
	owners := p.owners(upload, s)
	if p.others[key] && !slices.Contains(owners, p.req.Project) {
		return nil // another project's location, and not this project's data
	}
	var bytes, objects int64
	for _, m := range u.Data {
		bytes, objects = bytes+m.Bytes, objects+m.Objects
	}
	x := ReconcileUntrackedData{Location: key, UploadID: upload, Data: u.Data, Bytes: bytes, Objects: objects}
	untracked := "no open entry stands for it; " + adoptAdvice(owners) + " opens it there"
	adopted := fmt.Sprintf("data no open entry stood for, adopted into project %q", p.req.Project)
	if len(s) > 0 {
		untracked = "no open entry stands for all of it: " + p.describe(s) + "; " + adoptAdvice(owners) +
			" opens entries for it beside them, which errs high"
		if slices.ContainsFunc(s, func(x standing) bool { return x.moved }) {
			untracked = "no open entry stands for all of it: " + p.describe(s) + "; " + adoptAdvice(owners) +
				" adopts it, and closes the moved entries, as S3 bills a move"
		}
		adopted = fmt.Sprintf("data no open entry stood for in full, adopted into project %q: %s, so part of it may be counted twice, which errs high",
			p.req.Project, p.describe(s))
	}
	w, waits := p.waitFor(key, upload, owners, u.Data)
	switch {
	case p.closedRecent[upload]:
		x.Code, x.Reason = p.unadoptable(upload, u, s, owners)
	case !p.req.Adopt:
		// As the run with --adopt would report it (unadoptableFor), so the
		// reason never names a run that adopts none of it (#1979 review,
		// round 5: the F6 shape, for data): every run refuses it while an
		// open entry of its upload is under a location the run doesn't list
		// (#2053 review).
		if why := p.openUnlisted(upload); why != "" {
			x.Code, x.Reason = ReconcileUntracked, why
			break
		}
		if x.Code, x.Reason = p.unready(u); x.Code != "" {
			break
		}
		if waits {
			x.Code, x.Reason = ReconcileMoved, p.waitReason(w, s)
			break
		}
		x.Code, x.Reason = ReconcileUntracked, untracked
	default:
		if x.Code, x.Reason = p.unadoptable(upload, u, s, owners); x.Code != "" {
			break
		}
		if waits {
			x.Code, x.Reason = ReconcileMoved, p.waitReason(w, s)
			break
		}
		covered := p.adoptedCover(u.Data, s)
		if len(covered) > 0 {
			left := slices.DeleteFunc(slices.Clone(s), func(x standing) bool {
				return slices.ContainsFunc(covered, func(c standing) bool { return c.entry == x.entry })
			})
			adopted = fmt.Sprintf("data no open entry stood for, adopted into project %q in place of %s, closed as gone at the snapshot",
				p.req.Project, p.named(covered))
			if len(left) > 0 {
				adopted += fmt.Sprintf("; %s, so part of it may be counted twice, which errs high", p.describe(left))
			}
		}
		coveredIn := map[string]bool{} // the classes of the entries it is adopted in place of
		for _, c := range covered {
			coveredIn[p.out.Entries[c.entry].listedClass()] = true
		}
		for _, class := range slices.Sorted(maps.Keys(u.Data)) {
			// Data an --apply run listed here counted by no project's budget is
			// adopted from its first sighting, the earliest it is known to have
			// been here, so the wait isn't left out (#2058 review, L2); not
			// where it is adopted in place of entries that counted it to the
			// snapshot.
			start, detail := p.at, adopted
			if sg, ok := p.sighting(key, upload, class); ok && sg.At.Before(p.at) && !coveredIn[class] {
				start = sg.At.UTC()
				detail = adopted + fmt.Sprintf(", from when it was first listed here at %s by an --apply run, counted by no project's "+
					"budget then (its first sighting): the earliest it is known to have been here", start.Format(time.RFC3339))
			}
			if err := p.openFrom(start, p.req.Project, upload, key, ls.Region, class, u.Data[class], ReconcileAdopted, detail, nil); err != nil {
				return err
			}
		}
		p.closeAdopted(key, covered)
		return nil
	}
	if x.Code == ReconcileNoFinalManifest {
		x.Reason = cmp.Or(p.rootDetour(li, upload), x.Reason)
	}
	p.rep.Untracked = append(p.rep.Untracked, x)
	return nil
}

// waitReason is why data a move waits to adopt (w), which the entries s may
// stand for, isn't adopted.
func (p *reconcilePlan) waitReason(w moveWait, s []standing) string {
	return fmt.Sprintf("it isn't adopted while the move here of %s waits for its upload's data under %q, which isn't adopted yet: %s. "+
		"Until then it is counted as they count it, and the first run with --adopt that can adopt that data books the move, dated from the copies",
		p.named(s), w.key, w.why)
}

// adoptedCover is the run's project's moved entries among s whose data, in
// their class, the data adopted (data) counts all of: it is adopted in their
// place, from the snapshot, so left open they would be counted beside it,
// for good where a location they may have been moved to too holds data no
// run can adopt, which keeps them moved (#1979 review, round 4, F3). Only
// those the run leaves moved: one left open as unlisted may stand for data
// where S3 denied the run a listing. Those the data adopted counts less
// than stay open, and moved: they may stand for more than that data.
func (p *reconcilePlan) adoptedCover(data map[string]ListedClass, s []standing) []standing {
	moved := map[string]bool{}
	for _, r := range p.rep.Skipped {
		if r.Code == ReconcileMoved {
			moved[r.EntryID] = true
		}
	}
	by := map[string][]standing{}
	for _, x := range s {
		e := &p.out.Entries[x.entry]
		if _, _, open := e.openSize(); x.moved && open && moved[e.ID] && e.Project == p.req.Project {
			by[e.listedClass()] = append(by[e.listedClass()], x)
		}
	}
	var out []standing
	for _, class := range slices.Sorted(maps.Keys(by)) {
		m, ok := data[class]
		if !ok {
			continue
		}
		var bytes, objects int64
		measured := true
		for _, x := range by[class] {
			e := &p.out.Entries[x.entry]
			b, o, _ := e.openSize()
			bytes, objects, measured = bytes+b, objects+o, measured && e.measured()
		}
		if objects > 0 && m.Objects < objects || measured && m.Bytes < bytes {
			continue
		}
		out = append(out, by[class]...)
	}
	return out
}

// closeAdopted closes the entries covered (adoptedCover) as gone, at the
// snapshot, from when the data adopted under key in their place is counted.
func (p *reconcilePlan) closeAdopted(key string, covered []standing) {
	for _, x := range covered {
		e := &p.out.Entries[x.entry]
		p.closeWhole(x.entry, ReconcileGone, fmt.Sprintf("none of its upload's objects is stored under %q, where it is recorded, and its "+
			"upload's data in %q under %q, which it may have been moved to and counts no more than, is adopted into project %q in its place "+
			"(adopted), so it is closed at the snapshot, from when that data is counted: left open, it would be counted beside it",
			x.at, e.listedClass(), key, p.req.Project))
		p.rep.Skipped = slices.DeleteFunc(p.rep.Skipped, func(r ReconcileSkip) bool { return r.EntryID == e.ID })
	}
}

// unadoptable is why a run with --adopt doesn't adopt upload's data u,
// which the entries s may stand for part of, the projects owners' (owners):
// an entry of the upload recorded or closed within --min-age; refused; no
// final manifest; or stored within --min-age. "" when it adopts it.
func (p *reconcilePlan) unadoptable(upload string, u ListedUpload, s []standing, owners []string) (ReconcileCode, string) {
	return p.unadoptableFor(p.req.Project, upload, u, s, owners)
}

// unadoptableFor is unadoptable for a run of project. An open entry of the
// upload under a location the run doesn't list refuses it first, since no
// wait clears that (openUnlisted, #2053 review). Data that isn't ready
// (unready) is reported so before a refusal that names another project's
// run, which would adopt none of it either (#1979 review, round 6).
func (p *reconcilePlan) unadoptableFor(project, upload string, u ListedUpload, s []standing, owners []string) (ReconcileCode, string) {
	if why := p.openUnlisted(upload); why != "" {
		return ReconcileUntracked, why
	}
	if p.closedRecent[upload] {
		return ReconcileRecent, fmt.Sprintf("an entry of its upload was recorded or closed within %s of the snapshot, so the listing may not show the change yet; it isn't adopted; reconcile it again later", p.req.MinAge)
	}
	if code, why := p.unready(u); code != "" {
		return code, why
	}
	if why := p.refusedFor(project, upload, s, owners); why != "" {
		return ReconcileUntracked, why
	}
	return "", ""
}

// unready is why upload u's data can't be adopted yet, whichever run's it
// is, or "": it has no final manifest, or it was stored within --min-age.
func (p *reconcilePlan) unready(u ListedUpload) (ReconcileCode, string) {
	switch {
	case !u.Manifest:
		return ReconcileNoFinalManifest, "it has no final manifest: an upload still running, or interrupted, records itself when it completes"
	case !u.Newest.Before(p.cutoff):
		return ReconcileRecent, fmt.Sprintf("it was stored within %s of the snapshot, and its upload may be recording it now; reconcile it again later", p.req.MinAge)
	}
	return "", ""
}

// reconciled prices e, an entry reconcile opens, at at: as adoption prices a
// record (adopt), the AWS Price List's price where it answers, else the
// fallback table's, raised to the ledger's evidence of e's region (prem).
// It books no requests: the data was stored before, by something the
// ledger has no record of, or moved by a lifecycle rule, whose requests
// aren't counted (#1444 §4.3).
func (p accrualPricer) reconciled(e *AccrualEntry, prem premiums, at time.Time) {
	p.adopt(e, 0, prem, at)
	e.OneTime = pricelist.Amount{}
}

// errNothingPlanned ends a planned save (savePlannedLocked) whose plan has
// nothing to change: it writes nothing.
var errNothingPlanned = errors.New("nothing planned")

// savePlannedLocked writes what plan makes of the store's ledger, as a
// reconcile is written (#1477): plan is applied to each fresh read of the
// store (saveAccrualMerged), after the entries this book recorded and the
// legacy ledger are adopted into it at live prices, as every save adopts
// them, and the result is settled. So a change another writer saved in
// between is seen, and nothing is applied twice. plan returns false when it
// has nothing to change, and then nothing is written. With no store, plan
// is applied to the view. savePlannedLocked returns whether it wrote, and
// how many legacy records the save adopted. b.mu must be held.
func (b *accrualBook) savePlannedLocked(ctx context.Context, plan func(AccrualLedger) (AccrualLedger, bool, error)) (bool, int, error) {
	if b.store == nil {
		l, changed, err := plan(b.view)
		if err != nil || !changed {
			return false, 0, err
		}
		b.stored, b.pending = l, nil
		b.refreshLocked(b.now())
		return true, 0, nil
	}
	pricer := b.savePricerLocked(ctx)
	var adopted int
	written, err := saveAccrualMerged(b.store, nil, func(r accrualRead, _ int) (AccrualLedger, error) {
		if r.mirror || b.readLegacy == nil {
			return AccrualLedger{}, errAccrualFromMirror
		}
		legacy, tok, err := b.readLegacy()
		switch {
		case err != nil:
			return AccrualLedger{}, fmt.Errorf("read the budget store, to adopt it into the accrual ledger: %w", err)
		case tok == "":
			return AccrualLedger{}, errAccrualFromMirror
		}
		b.legacy = legacy
		l, err := applyOwnEntries(r.ledger, b.pending, legacy)
		if err != nil {
			return AccrualLedger{}, err
		}
		before := l
		l, _ = adoptLegacy(l, legacy, pricer, cmp.Or(r.now, b.now()))
		stored := make(map[string]bool, len(r.ledger.Entries))
		for _, e := range r.ledger.Entries {
			stored[e.ID] = true
		}
		adopted = 0
		for _, e := range l.Entries {
			if !stored[e.ID] && (e.Origin == AccrualAdopted || e.Origin == AccrualCarried) {
				adopted++
			}
		}
		planned, changed, err := plan(l)
		if err == nil && changed {
			b.trackRecapsLocked(before, planned) // #2280
		}
		switch {
		case err != nil:
			return AccrualLedger{}, err
		case !changed:
			return AccrualLedger{}, errNothingPlanned
		case r.now.IsZero():
			return planned, planned.Validate()
		}
		return planned.Settle(SettlementBoundary(r.now), r.now)
	}, b.wait)
	switch {
	case errors.Is(err, errNothingPlanned):
		return false, 0, nil
	case err != nil:
		if isAccrualProblem(err) {
			b.problem = err
		}
		b.refreshLocked(b.now())
		return false, 0, fmt.Errorf("save the accrual ledger: %w", err)
	}
	b.stored, b.pending, b.problem, b.mirror = written, nil, nil, false
	b.refreshLocked(b.now())
	b.noteRecapsLocked(written)
	return true, adopted, nil
}

// reconcile plans req against the ledger and, with apply, writes it
// (savePlannedLocked), the plan made again on each fresh read of the store.
// Without apply it plans against the view, and writes nothing. It refuses a
// ledger that can't be used (usable). A plan with no change writes nothing.
func (b *accrualBook) reconcile(ctx context.Context, req ReconcileRequest, apply bool) (ReconcileReport, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.unusableLocked(); err != nil {
		return ReconcileReport{}, fmt.Errorf("the accrual ledger can't be reconciled: %w", err)
	}
	ls, _ := b.store.(listingStore)
	if req.Start.unread != nil && apply {
		return ReconcileReport{}, fmt.Errorf("reconcile: read the listing record: %w", req.Start.unread)
	}
	req.listed = req.Start.listed
	pricer := b.pricer
	pricer.live = b.lookup.at(ctx)
	var rep ReconcileReport
	plan := func(l AccrualLedger) (AccrualLedger, bool, error) {
		prem := observedPremiums(l.Entries)
		planned, r, err := planReconcile(l, req, func(e *AccrualEntry) { pricer.reconciled(e, prem, req.At) }, pricer.repricing)
		rep = r
		return planned, len(r.Changes) > 0 || r.SightingsRecorded > 0 || r.SightingsRemoved > 0, err
	}
	if !apply {
		if _, _, err := plan(b.view); err != nil {
			return ReconcileReport{}, err
		}
		switch {
		case req.Start.unread != nil:
			rep.ListingRecordUnread = req.Start.unread.Error()
		case ls != nil:
			_, rep.ListingsRecorded = mergeListings(req.Start.listed, listingsOf(req, rep))
		}
		return rep, nil
	}
	wrote, adopted, err := b.savePlannedLocked(ctx, plan)
	if err != nil {
		return ReconcileReport{}, fmt.Errorf("reconcile: %w", err)
	}
	rep.Apply, rep.Written = true, wrote
	if wrote {
		rep.AdoptionsSaved = adopted
	}
	// The measures are the plan's that was written, made against the
	// ledger as that write read it (#2729).
	records := listingsOf(req, rep)
	if ls == nil || len(records) == 0 {
		return rep, nil
	}
	// The record is written after the ledger, so a failure leaves an older
	// one, which bounds a later move less tightly, or not at all, and never
	// wrongly (#2029). The report says what the ledger got (L2). A FilesAt
	// the run decided isn't kept (#2539): a later run decides from its
	// listing alone until one records it, so the error says to run again.
	n, err := ls.recordListings(records)
	if err != nil {
		ledger := "the accrual ledger had nothing to change"
		if wrote {
			ledger = "the accrual ledger was written"
		}
		return rep, fmt.Errorf("reconcile: %s, but %w, so a later move made by S3 Replication is bounded by an earlier listing, or none, "+
			"a later cut of an entry this run measured by the objects of an upload stored inside its upload's root is booked as "+
			"deleted, which errs high, and where this run kept a direct upload's files counted under the prefix cleaned (files_at), a "+
			"later run decides that from its listing alone until a run with --apply records it: run again with --apply once the cause "+
			"is fixed: %w", ledger, ErrListingsNotRecorded, err)
	}
	rep.ListingsRecorded = n
	return rep, nil
}

// Reconcile checks the accrual ledger against req's listings (#1477): what
// S3 stores of each upload, where its entries say it is. With apply it
// writes what it found, at req.At, as closes and new entries, applied to a
// fresh read of the store with a compare-and-swap, as every save is;
// without, it writes nothing. The report says what it changed, or would
// change, and what it left as it is, and why.
func (m *Manager) Reconcile(ctx context.Context, req ReconcileRequest, apply bool) (ReconcileReport, error) {
	return m.accrualBook().reconcile(ctx, req, apply)
}

// ReconcileSnapshot is now on the budget store's clock (S3's, at the last
// read that gave it), which a reconcile whose listings start now is dated
// at.
func (m *Manager) ReconcileSnapshot() time.Time {
	b := m.accrualBook()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.storeNowLocked()
}

// StartReconcile begins a reconcile, before any of its listings: its
// snapshot (ReconcileSnapshot), and the listing record as the store holds
// it now (ReconcileStart), which the request carries as Start. A record
// that can't be read is no bound, and refuses a run with --apply (#2066
// review, M1 and L3).
func (m *Manager) StartReconcile() ReconcileStart {
	b := m.accrualBook()
	b.mu.Lock()
	defer b.mu.Unlock()
	st := ReconcileStart{At: b.storeNowLocked()}
	if ls, ok := b.store.(listingStore); ok {
		var err error
		if st.listed, err = ls.loadListings(); err != nil {
			st.unread = unreadListings(err)
		}
	}
	return st
}

// ReconcileLocations is the locations of project's open entries (every
// project's for ""), each once, sorted, in s3://bucket[/prefix] form. An
// entry whose location isn't one is left out; a reconcile reports it.
func (m *Manager) ReconcileLocations(project string) []string {
	l := m.AccrualLedger()
	set := map[string]bool{}
	for _, i := range l.live() {
		e := &l.Entries[i]
		if e.Location == "" || project != "" && e.Project != project {
			continue
		}
		if _, _, open := e.openSize(); !open {
			continue
		}
		if key, err := canonicalLocation(e.Location); err == nil {
			set[key] = true
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// ReconcileOpenUploads is the upload IDs of the open entries recorded at
// location, every project's, each once, sorted: those a listing of location
// that finds none of their upload closes as gone (#2136), and those
// `budget reconcile` takes to own the objects under their roots there, of an
// upload nested in another's (#2694). An entry that stands for no upload's
// data (StandsForUpload) isn't one. None is for a location that isn't one,
// or is "".
func (m *Manager) ReconcileOpenUploads(location string) []string {
	want, err := canonicalLocation(location)
	if err != nil || want == "" {
		return nil
	}
	l := m.AccrualLedger()
	set := map[string]bool{}
	for _, i := range l.live() {
		e := &l.Entries[i]
		if e.UploadID == "" || !e.StandsForUpload() {
			continue
		}
		if key, err := canonicalLocation(e.Location); err == nil && key == want {
			set[e.UploadID] = true
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// StandsForUpload reports whether e is open and stands for its upload's
// data: not closed, and not carried, which stands for a project's trimmed
// records, no upload's (#1275), so no reconcile measures it, nor closes it as
// gone. It is the one rule by which a deletion's record (#2687) and a
// reconcile's listing (ReconcileOpenUploads, #2694) take an upload's open
// entry at a location to own the objects under its root there. The #2718
// review, round 4: reconcile took a carried entry's upload for one, and a
// deletion didn't, so the two could give one object to different entries;
// a reconcile left the objects out of the outer upload's count, and counted
// them in none.
func (e *AccrualEntry) StandsForUpload() bool {
	_, _, open := e.openSize()
	return open && e.Origin != AccrualCarried
}

// ReconcileOpenSizes is, by upload, what the open entries recorded at
// location, every project's, count there, summed by the class S3 lists
// their data in (#2480): what a listing there that agrees with them holds.
// A raw-basis entry counts its raw size. None is for a location that isn't
// one, or is "".
func (m *Manager) ReconcileOpenSizes(location string) map[string]map[string]ListedClass {
	want, err := canonicalLocation(location)
	if err != nil || want == "" {
		return nil
	}
	l := m.AccrualLedger()
	out := map[string]map[string]ListedClass{}
	for _, i := range l.live() {
		e := &l.Entries[i]
		if e.UploadID == "" {
			continue
		}
		bytes, objects, open := e.openSize()
		if !open {
			continue
		}
		if key, err := canonicalLocation(e.Location); err != nil || key != want {
			continue
		}
		if out[e.UploadID] == nil {
			out[e.UploadID] = map[string]ListedClass{}
		}
		class := e.listedClass()
		c := out[e.UploadID][class]
		out[e.UploadID][class] = ListedClass{Bytes: c.Bytes + bytes, Objects: c.Objects + objects}
	}
	return out
}
