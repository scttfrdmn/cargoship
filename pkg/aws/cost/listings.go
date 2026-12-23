package cost

// The listing record (#2029): the latest listing of each location a
// reconcile with --apply listed in full, with each upload storing data there
// then, and for each, when a listing first found it there and the listing
// before, which found none of it. A move made by S3 Replication keeps the
// LastModified of what it copies, so its listing can't date it; but where a
// listing of where the upload is now found none of it there, every object
// of it there since was copied after that listing. With them, the measures
// that show an entry counted objects of an upload stored inside its
// upload's root (ListingMeasure, #2729). It is its own document beside the
// accrual ledger, which only reconcile reads and writes, so a budget gate's
// ledger load reads none of it.

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
)

// listingsFormat is the newest listing record document format this
// cargoship reads, the record's own, so a change of the accrual ledger's
// format leaves the record readable (#2066 review, N3). Format 1 is each
// location's latest listing, with each upload stored there then and its
// ListingUpload times. Format 2 adds ListingUpload.FilesAt (#2539), and a
// document is written in it only where an upload holds one (listingsDoc
// format): a release that reads format 1 alone drops the field, and a run
// of it then took the upload's entries at the prefix as typed to stand for
// the files again, which bills low. That release refuses a format 2
// document, so its reconcile --apply is refused, and asks for an upgrade;
// nothing else reads the record, so its uploads and budget gates don't
// change.
const listingsFormat = 2

// ListingRecord is the latest listing of one location by a reconcile with
// --apply: its snapshot, and each upload that stored data there, sorted.
// The listing began after the snapshot, so an object it didn't find was
// either not there then, or deleted before the listing reached it: one
// there when a later listing finds it was copied, or written, after the
// snapshot.
type ListingRecord struct {
	// Location is the location listed, in s3://bucket[/prefix] form.
	Location string `json:"location"`
	// At is the run's snapshot.
	At time.Time `json:"at"`
	// Uploads is each upload that stored data there, sorted by upload, each
	// once. A manifest, partial manifest or backup alone isn't the upload
	// stored.
	Uploads []ListingUpload `json:"uploads,omitempty"`
	// Measured is each open entry of an upload stored there whose open size
	// a run with --apply found to be what its listing measured of the
	// entry's class there, where that counted objects of uploads stored
	// inside the upload's root (ListedUpload.Within, #2729), sorted by
	// entry, each once.
	Measured []ListingMeasure `json:"measured,omitempty"`
}

// ListingMeasure is an entry's open size, as a listing measured it, by a
// run with --apply, where that listing counted objects of uploads stored
// inside its upload's root in the entry's class (ListedUpload.Within,
// #2729): while the entry is open at that size, with no close since, it
// counts them. A later run that leaves them out of the upload's
// (ListedUpload.Nested), and finds them as they were, closes its share of
// them as a count made twice (ReconcileNestedCounted), with no early
// deletion. It is carried by each later listing that leaves the entry so,
// and dropped once the entry isn't. A release before v0.55.0 drops the
// field when it writes the record, which costs only that: the cut is then
// booked as deleted, with its early deletion, which errs high.
type ListingMeasure struct {
	// Entry is the entry's ID.
	Entry string `json:"entry"`
	// At is the snapshot of the run that measured it.
	At time.Time `json:"at"`
	// Bytes and Objects are its open size then, as measured.
	Bytes   int64 `json:"bytes"`
	Objects int64 `json:"objects"`
	// Closes is how many closes the entry had then. A close since, however
	// it is dated (a run's with an earlier snapshot that wrote later, one
	// by hand, a deletion's), adds one, and the measure no longer holds.
	Closes int `json:"closes"`
	// Nested is, sorted, each once, the objects of uploads stored inside
	// its upload's root that the listing counted in that size
	// (ListedNested.Object).
	Nested []string `json:"nested"`
	// Beside is, sorted, each once, the objects beside its upload's files/
	// under the prefix path.Join cleans the location to that the listing
	// counted in that size (ListedUpload.Beside): while the measure holds,
	// a later run whose listing leaves them to the prefix cleaned's
	// (ListedUpload.CountedBeside) closes its share of them as a count made
	// twice (ReconcileCountedTwice), with no early deletion (#2768).
	Beside []string `json:"beside,omitempty"`
}

// ListingUpload is an upload the recorded listings of a location have found
// storing data there, each one since FirstListedAt (#2066 review, H1). Both
// times are written when a listing first finds it there, and carried
// unchanged by each later listing that finds it too; one that finds none of
// it drops them, and a listing that finds it there again records new ones.
type ListingUpload struct {
	// Upload is the upload's id.
	Upload string `json:"upload"`
	// FirstListedAt is the snapshot of the first of those listings.
	FirstListedAt time.Time `json:"first_listed_at"`
	// LastAbsentAt is the snapshot of the recorded listing just before it,
	// which found none of the upload there: every object of it there since
	// was copied, or written, after then. It is zero where the first listing
	// of the location recorded found the upload there already, which bounds
	// nothing.
	LastAbsentAt time.Time `json:"last_absent_at,omitzero"`
	// FilesAt, when it isn't "", is where the listing's run counted the
	// files a direct upload before v0.52.0 to this location, a prefix
	// path.Join changes, stored under the prefix cleaned: there, with the
	// upload's entry recorded there (ListedUpload.FilesAt, #2539). The
	// upload's entries here then stood for its own data here alone, not for
	// the files, and a later run keeps that so while an entry of the upload
	// is open there: an entry here, opened for copies of the files deleted
	// since, holds as much as the files, and was taken to stand for them,
	// so its data's deletion was booked nowhere. An upload is recorded with
	// one though nothing else of it is stored here, so that the decision
	// holds while an entry of it there stays open (listingsOf): that bounds
	// a later move here by S3 Replication less tightly, never wrongly. A run
	// that can't decide carries the decision on, moving no data (cmd's
	// carryFilesAt, #2558 review), and a record without it, moved aside or
	// not written, loses it: a later run decides from its listing alone.
	// Only a format 2 document holds it (listingsFormat).
	FilesAt string `json:"files_at,omitempty"`
}

// upload is the listing's record of upload, and whether it found its data
// there.
func (r ListingRecord) upload(upload string) (ListingUpload, bool) {
	i, found := slices.BinarySearchFunc(r.Uploads, upload, func(u ListingUpload, id string) int { return strings.Compare(u.Upload, id) })
	if !found {
		return ListingUpload{}, false
	}
	return r.Uploads[i], true
}

// absentSince is the latest recorded listing of the location that found
// none of upload there, and whether there is one: the listing itself, where
// it found none, or, where it found some, the one before the first of those
// that did (LastAbsentAt). Every object of upload there now was copied, or
// written, after it.
func (r ListingRecord) absentSince(upload string) (time.Time, bool) {
	u, found := r.upload(upload)
	if !found {
		return r.At, true
	}
	return u.LastAbsentAt, !u.LastAbsentAt.IsZero()
}

// measure is the record's measure of entry (ListingMeasure, #2729), and
// whether it holds one.
func (r ListingRecord) measure(entry string) (ListingMeasure, bool) {
	i, found := slices.BinarySearchFunc(r.Measured, entry, func(m ListingMeasure, id string) int { return strings.Compare(m.Entry, id) })
	if !found {
		return ListingMeasure{}, false
	}
	return r.Measured[i], true
}

// validate reports why m, the i-th measure of the listing of location at
// at, isn't one, after prev.
func (m ListingMeasure) validate(location string, at time.Time, i int, prev ListingMeasure) error {
	switch {
	case m.Entry == "":
		return fmt.Errorf("listing of %q measures an entry with no ID", location)
	case i > 0 && prev.Entry >= m.Entry:
		return fmt.Errorf("listing of %q: its measures aren't sorted by entry, each once (%q, then %q)", location, prev.Entry, m.Entry)
	case m.At.IsZero():
		return fmt.Errorf("listing of %q: its measure of entry %q records no time", location, m.Entry)
	case m.At.After(at):
		return fmt.Errorf("listing of %q: entry %q was measured at %s, after the listing, at %s", location, m.Entry,
			m.At.UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339))
	case m.Bytes < 0 || m.Objects < 0 || m.Closes < 0:
		return fmt.Errorf("listing of %q: its measure of entry %q is negative", location, m.Entry)
	case len(m.Nested) == 0 && len(m.Beside) == 0:
		return fmt.Errorf("listing of %q: its measure of entry %q counts no object of a nested upload, nor one beside its "+
			"upload's files/", location, m.Entry)
	case int64(len(m.Nested)+len(m.Beside)) > m.Objects:
		return fmt.Errorf("listing of %q: its measure of entry %q counts %d objects of nested uploads and beside its upload's "+
			"files/, more than its %d objects", location, m.Entry, len(m.Nested)+len(m.Beside), m.Objects)
	}
	for _, objects := range []struct {
		what string
		of   []string
	}{{"nested", m.Nested}, {"beside", m.Beside}} {
		for j, o := range objects.of {
			if o == "" || j > 0 && objects.of[j-1] >= o {
				return fmt.Errorf("listing of %q: its measure of entry %q: the %s objects aren't sorted, each once, none empty",
					location, m.Entry, objects.what)
			}
		}
	}
	return nil
}

// validate reports why r isn't a listing record.
func (r ListingRecord) validate() error {
	key, err := canonicalLocation(r.Location)
	switch {
	case err != nil:
		return fmt.Errorf("listing of %q: %w", r.Location, err)
	case key != r.Location:
		return fmt.Errorf("listing of %q: the location isn't in s3://bucket[/prefix] form (%s)", r.Location, key)
	case r.At.IsZero():
		return fmt.Errorf("listing of %q records no time", r.Location)
	}
	for i, u := range r.Uploads {
		switch {
		case u.Upload == "":
			return fmt.Errorf("listing of %q names an empty upload", r.Location)
		case i > 0 && r.Uploads[i-1].Upload >= u.Upload:
			return fmt.Errorf("listing of %q: its uploads aren't sorted, each once (%q, then %q)", r.Location, r.Uploads[i-1].Upload, u.Upload)
		case u.FirstListedAt.IsZero():
			return fmt.Errorf("listing of %q: upload %q records no first listing", r.Location, u.Upload)
		case u.FirstListedAt.After(r.At):
			return fmt.Errorf("listing of %q: upload %q was first listed at %s, after the listing, at %s", r.Location, u.Upload,
				u.FirstListedAt.UTC().Format(time.RFC3339), r.At.UTC().Format(time.RFC3339))
		case !u.LastAbsentAt.IsZero() && !u.LastAbsentAt.Before(u.FirstListedAt):
			return fmt.Errorf("listing of %q: upload %q was last listed absent at %s, not before it was first listed, at %s", r.Location, u.Upload,
				u.LastAbsentAt.UTC().Format(time.RFC3339), u.FirstListedAt.UTC().Format(time.RFC3339))
		}
		if u.FilesAt == "" {
			continue
		}
		if at, err := canonicalLocation(u.FilesAt); err != nil || at != u.FilesAt || at == r.Location {
			return fmt.Errorf("listing of %q: upload %q's files are counted at %q, which isn't another location in s3://bucket[/prefix] form",
				r.Location, u.Upload, u.FilesAt)
		}
	}
	for i, m := range r.Measured {
		var prev ListingMeasure
		if i > 0 {
			prev = r.Measured[i-1]
		}
		if err := m.validate(r.Location, r.At, i, prev); err != nil {
			return err
		}
	}
	return nil
}

// FilesAt is where the run that recorded the latest listing of location
// counted upload's files under the prefix cleaned (ListingUpload.FilesAt,
// #2539), as the record stood when s began, or "".
func (s ReconcileStart) FilesAt(location, upload string) string {
	key, err := canonicalLocation(location)
	if err != nil {
		return ""
	}
	u, _ := s.listed[key].upload(upload)
	return u.FilesAt
}

// listingSeen is one location a run listed in full, at its snapshot, with
// each upload storing data there, sorted, and where it counted the files of
// each of them that it counted elsewhere (listingsOf): what it records.
type listingSeen struct {
	location string
	at       time.Time
	uploads  []string
	filesAt  map[string]string // ListingUpload.FilesAt, by upload
	measured []ListingMeasure  // ListingRecord.Measured (#2729)
}

// listingsDoc is the listing record's document.
type listingsDoc struct {
	Format   int             `json:"format"`
	Listings []ListingRecord `json:"listings,omitempty"`
}

// decodeListings reads a listing record's document: by location, each
// record in form, sorted by location, each location once. A document of a
// newer format is errAccrualNewerFormat; any other that isn't one is an
// error, which the caller reports as corrupt.
func decodeListings(data []byte) (map[string]ListingRecord, error) {
	var probe struct {
		Format *int `json:"format"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, err
	}
	switch {
	case probe.Format == nil || *probe.Format < 1:
		return nil, errors.New(`it has no "format"`)
	case *probe.Format > listingsFormat:
		return nil, fmt.Errorf("%w: format %d, and this cargoship reads format %d", errAccrualNewerFormat, *probe.Format, listingsFormat)
	}
	var d listingsDoc
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, err
	}
	out := make(map[string]ListingRecord, len(d.Listings))
	for i, r := range d.Listings {
		if err := r.validate(); err != nil {
			return nil, err
		}
		if d.Format < 2 && slices.ContainsFunc(r.Uploads, func(u ListingUpload) bool { return u.FilesAt != "" }) {
			return nil, fmt.Errorf("listing of %q holds where an upload's files are counted, which only a format 2 document does", r.Location)
		}
		if i > 0 && d.Listings[i-1].Location >= r.Location {
			return nil, fmt.Errorf("its listings aren't sorted by location, each once (%q, then %q)", d.Listings[i-1].Location, r.Location)
		}
		r.At = r.At.UTC()
		for j := range r.Uploads {
			u := &r.Uploads[j]
			u.FirstListedAt, u.LastAbsentAt = u.FirstListedAt.UTC(), u.LastAbsentAt.UTC()
		}
		for j := range r.Measured {
			r.Measured[j].At = r.Measured[j].At.UTC()
		}
		out[r.Location] = r
	}
	return out, nil
}

// encodeListings renders records as their document, sorted by location, so
// the same records are the same bytes: format 2 where an upload holds
// FilesAt, and format 1 otherwise, which a release before v0.54.0 reads
// (listingsFormat). A measure (ListingRecord.Measured, #2729) needs no
// newer format: a release that drops it books the cut it would prove as
// deleted, with its early deletion, which errs high.
func encodeListings(records map[string]ListingRecord) ([]byte, error) {
	d := listingsDoc{Format: 1}
	for _, key := range slices.Sorted(maps.Keys(records)) {
		r := records[key]
		if slices.ContainsFunc(r.Uploads, func(u ListingUpload) bool { return u.FilesAt != "" }) {
			d.Format = listingsFormat
		}
		d.Listings = append(d.Listings, r)
	}
	return json.MarshalIndent(d, "", "  ")
}

// listingsError is the error for a listing record, where, that can't be
// read: a newer format's, or else one matching ErrBudgetStoreCorrupt.
func listingsError(where string, err error) error {
	if errors.Is(err, errAccrualNewerFormat) {
		return fmt.Errorf("listing record %s: %w", where, err)
	}
	return fmt.Errorf("%w: listing record %s: %v (cargoship will not overwrite it; moving it aside loses what it records: no listing "+
		"bounds a move made by S3 Replication until a run with --apply records another, and where it says a run kept a direct "+
		"upload's files counted under the prefix cleaned (files_at), a later run can take the upload's entry of its own data at the "+
		"prefix as typed to stand for those files once that data is deleted, and book the deletion nowhere)", ErrBudgetStoreCorrupt, where, err)
}

// unreadListings is err, why the listing record can't be read, with what
// to do for its cause (#2066 review, round 2): upgrade, for a record a newer
// cargoship wrote, which moving aside would lose; grant the access S3
// denied; and retry a read that failed. A corrupt record's error says to
// move it aside already, and what that loses (listingsError).
func unreadListings(err error) error {
	switch {
	case errors.Is(err, ErrBudgetStoreCorrupt):
		return err
	case errors.Is(err, errAccrualNewerFormat):
		return fmt.Errorf("%w; upgrade cargoship to a release that reads it: moving it aside would lose the newer release's record", err)
	case errors.Is(err, errAccrualAccessDenied):
		return fmt.Errorf("%w; grant that access, or run as an identity that has it", err)
	}
	return fmt.Errorf("%w; retry once the store can be read", err)
}

// mergeListings is have with seen recorded, against have as the write read
// it (#2066 review, round 1): each location's later listing, have's where
// the two are of the same time, and how many of seen it recorded: not one
// whose location's record is of the same listing or a later one (round 2). An upload the earlier record found there
// too keeps its times; one it didn't is first listed now, and last absent
// at the earlier record; and where there is no earlier record, it is first
// listed now with no time it was absent, which bounds nothing. An upload
// the later listing didn't find is dropped. Each upload's FilesAt is the
// later listing's: the run decides it again each time, or carries the
// record's on where it can't (#2539, cmd's carryFilesAt). So are its
// measures (ListingRecord.Measured, #2729): the run measures each entry
// again, or carries the record's measure on (measures).
func mergeListings(have map[string]ListingRecord, seen []listingSeen) (map[string]ListingRecord, int) {
	out := maps.Clone(have)
	if out == nil {
		out = map[string]ListingRecord{}
	}
	n := 0
	for _, s := range seen {
		cur, ok := out[s.location]
		if ok && !s.at.After(cur.At) {
			continue
		}
		r := ListingRecord{Location: s.location, At: s.at}
		for _, id := range s.uploads {
			u := ListingUpload{Upload: id, FirstListedAt: s.at}
			if was, found := cur.upload(id); found {
				u = was
			} else if ok {
				u.LastAbsentAt = cur.At
			}
			u.FilesAt = s.filesAt[id]
			r.Uploads = append(r.Uploads, u)
		}
		r.Measured = slices.Clone(s.measured)
		out[s.location] = r
		n++
	}
	return out, n
}

// listingStore keeps the listing record beside an accrual ledger.
type listingStore interface {
	// loadListings is the record, by location; none where there is none.
	loadListings() (map[string]ListingRecord, error)
	// recordListings records seen, each location's later listing kept
	// (mergeListings), against the record as it is when it writes, and
	// reports how many of seen it recorded.
	recordListings(seen []listingSeen) (int, error)
}

// listingsSibling is the listing record's file beside a local store's file:
// budgets.json's is budgets.accrual-listings.json, and a file not named
// .json gets .accrual-listings.json added.
func listingsSibling(path string) string {
	return strings.TrimSuffix(accrualSibling(path), ".accrual.json") + ".accrual-listings.json"
}

// listingsFile is the listing record's file.
func (s *localAccrualStore) listingsFile() (string, error) {
	path, err := s.budget.file()
	if err != nil {
		return "", err
	}
	return listingsSibling(path), nil
}

// readListingsFile reads the record at path: none when there is no file.
func readListingsFile(path string) (map[string]ListingRecord, error) {
	data, err := readStoreFile(path)
	if os.IsNotExist(err) {
		return map[string]ListingRecord{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read listing record %q: %w", path, err)
	}
	out, err := decodeListings(data)
	if err != nil {
		return nil, listingsError(fmt.Sprintf("%q", path), err)
	}
	return out, nil
}

func (s *localAccrualStore) loadListings() (map[string]ListingRecord, error) {
	path, err := s.listingsFile()
	if err != nil {
		return nil, err
	}
	return readListingsFile(path)
}

// recordListings merges seen into the file under its own lock, as the file
// is then, never writing over a file it can't read.
func (s *localAccrualStore) recordListings(seen []listingSeen) (int, error) {
	path, err := s.listingsFile()
	if err != nil {
		return 0, err
	}
	unlock, err := lockStoreFile(path)
	if err != nil {
		return 0, err
	}
	defer unlock()
	have, err := readListingsFile(path)
	if err != nil {
		return 0, err
	}
	merged, n := mergeListings(have, seen)
	if n == 0 {
		return 0, nil
	}
	data, err := encodeListings(merged)
	if err != nil {
		return 0, fmt.Errorf("encode listing record: %w", err)
	}
	if err := atomicWriteFile(path, data); err != nil {
		return 0, err
	}
	return n, nil
}

// listingsKey is the listing record's object, beside the ledger's.
func (s *s3AccrualStore) listingsKey() string { return s.prefix + accrualDir + "listings.json" }

// readListings reads the record and its ETag ("" when absent).
func (s *s3AccrualStore) readListings() (map[string]ListingRecord, string, error) {
	key := s.listingsKey()
	o := s.getObject(key)
	switch {
	case o.err != nil && isAccessDenied(o.err):
		return nil, "", s.accessError(key, "s3:GetObject", o.err)
	case o.err != nil:
		return nil, "", fmt.Errorf("read listing record s3://%s/%s: %w", s.bucket, key, o.err)
	case o.body == nil:
		return map[string]ListingRecord{}, "", nil
	}
	out, err := decodeListings(o.body)
	if err != nil {
		return nil, "", listingsError(fmt.Sprintf("s3://%s/%s", s.bucket, key), err)
	}
	return out, o.etag, nil
}

func (s *s3AccrualStore) loadListings() (map[string]ListingRecord, error) {
	out, _, err := s.readListings()
	return out, err
}

// listingAttempts is how many times recordListings reads, merges and writes
// the record before giving up to writers that keep changing it.
const listingAttempts = 5

// recordListings merges seen into the record with a conditional PUT,
// If-Match its ETag as read, or If-None-Match where it was absent; on a 412
// it reads the record again and merges into that, each upload's times
// worked out against the record as that attempt read it.
func (s *s3AccrualStore) recordListings(seen []listingSeen) (int, error) {
	var err error
	for range listingAttempts {
		var have map[string]ListingRecord
		var etag string
		if have, etag, err = s.readListings(); err != nil {
			return 0, err
		}
		merged, n := mergeListings(have, seen)
		if n == 0 {
			return 0, nil
		}
		data, encErr := encodeListings(merged)
		if encErr != nil {
			return 0, fmt.Errorf("encode listing record: %w", encErr)
		}
		switch err = s.put(s.listingsKey(), data, etag); {
		case err == nil:
			return n, nil
		case !errors.Is(err, ErrBudgetStoreConflict):
			return 0, err
		}
	}
	return 0, fmt.Errorf("record the listings: other writers kept changing the record: %w", err)
}

// listingsOf is what a run of req records: each location it listed in
// full, at its snapshot, with each upload storing data there, counted or
// not (ListedUpload.Held): one it left unmeasured is stored there, and
// recorded absent, it would bound a later run's move there from this
// snapshot, which errs low (#2106 delta review, L1). So is each whose files
// under the prefix cleaned it counted there, where it says (FilesAt,
// #2539), though nothing else of it is stored here. One S3 says is missing
// isn't recorded, since a wrong endpoint can say that of a bucket that
// exists; its older record stands. One S3 denied listing isn't in
// req.Listings. Each location's measures are rep's, the plan's of req
// (reconcilePlan.measures, #2729).
func listingsOf(req ReconcileRequest, rep ReconcileReport) []listingSeen {
	var out []listingSeen
	for _, ls := range req.Listings {
		if ls.BucketMissing {
			continue
		}
		key, err := canonicalLocation(ls.Location)
		if err != nil {
			continue
		}
		r := listingSeen{location: key, at: req.At.UTC(), measured: rep.measured[key]}
		for id, u := range ls.Uploads {
			if at, err := canonicalLocation(u.FilesAt); err == nil && at != "" && at != key {
				if r.filesAt == nil {
					r.filesAt = map[string]string{}
				}
				r.filesAt[id] = at
			} else if !u.Held() {
				continue
			}
			r.uploads = append(r.uploads, id)
		}
		slices.Sort(r.uploads)
		out = append(out, r)
	}
	return out
}
