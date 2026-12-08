package cost

// The listing record (#2029): the latest listing of each location a
// reconcile with --apply listed in full, with each upload storing data there
// then. A move made by S3 Replication keeps the LastModified of what it
// copies, so its listing can't date it; but where an earlier listing of
// where the upload is now found none of it there, the copy was made after
// that listing. It is its own document beside the accrual ledger, which
// only reconcile reads and writes, so a budget gate's ledger load reads
// none of it.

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

// ListingRecord is the latest listing of one location by a reconcile with
// --apply: its snapshot, and each upload that stored data there, sorted.
// The listing began after the snapshot, so an upload it didn't find had
// none of its data there at the snapshot.
type ListingRecord struct {
	// Location is the location listed, in s3://bucket[/prefix] form.
	Location string `json:"location"`
	// At is the run's snapshot.
	At time.Time `json:"at"`
	// Uploads is each upload that stored data there, sorted, each once. A
	// manifest, partial manifest or backup alone isn't the upload stored.
	Uploads []string `json:"uploads,omitempty"`
}

// holds reports whether the listing found upload's data there.
func (r ListingRecord) holds(upload string) bool {
	_, found := slices.BinarySearch(r.Uploads, upload)
	return found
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
		case u == "":
			return fmt.Errorf("listing of %q names an empty upload", r.Location)
		case i > 0 && r.Uploads[i-1] >= u:
			return fmt.Errorf("listing of %q: its uploads aren't sorted, each once (%q, then %q)", r.Location, r.Uploads[i-1], u)
		}
	}
	return nil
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
	case *probe.Format > accrualFormat:
		return nil, fmt.Errorf("%w: format %d, and this cargoship reads format %d", errAccrualNewerFormat, *probe.Format, accrualFormat)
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
		if i > 0 && d.Listings[i-1].Location >= r.Location {
			return nil, fmt.Errorf("its listings aren't sorted by location, each once (%q, then %q)", d.Listings[i-1].Location, r.Location)
		}
		r.At = r.At.UTC()
		out[r.Location] = r
	}
	return out, nil
}

// encodeListings renders records as their document, sorted by location, so
// the same records are the same bytes.
func encodeListings(records map[string]ListingRecord) ([]byte, error) {
	d := listingsDoc{Format: accrualFormat}
	for _, key := range slices.Sorted(maps.Keys(records)) {
		d.Listings = append(d.Listings, records[key])
	}
	return json.MarshalIndent(d, "", "  ")
}

// listingsError is the error for a listing record, where, that can't be
// read: a newer format's, or else one matching ErrBudgetStoreCorrupt.
func listingsError(where string, err error) error {
	if errors.Is(err, errAccrualNewerFormat) {
		return fmt.Errorf("listing record %s: %w", where, err)
	}
	return fmt.Errorf("%w: listing record %s: %v (cargoship will not overwrite it)", ErrBudgetStoreCorrupt, where, err)
}

// mergeListings is have with recs recorded: each location's later listing,
// have's where the two are of the same time. It reports whether that
// changed anything.
func mergeListings(have map[string]ListingRecord, recs []ListingRecord) (map[string]ListingRecord, bool) {
	out := maps.Clone(have)
	if out == nil {
		out = map[string]ListingRecord{}
	}
	changed := false
	for _, r := range recs {
		if cur, ok := out[r.Location]; ok && !r.At.After(cur.At) {
			continue
		}
		out[r.Location], changed = r, true
	}
	return out, changed
}

// listingStore keeps the listing record beside an accrual ledger.
type listingStore interface {
	// loadListings is the record, by location; none where there is none.
	loadListings() (map[string]ListingRecord, error)
	// recordListings records recs, each location's later listing kept
	// (mergeListings), against the record as it is when it writes.
	recordListings(recs []ListingRecord) error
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

// recordListings merges recs into the file under its own lock, never
// writing over a file it can't read.
func (s *localAccrualStore) recordListings(recs []ListingRecord) error {
	path, err := s.listingsFile()
	if err != nil {
		return err
	}
	unlock, err := lockStoreFile(path)
	if err != nil {
		return err
	}
	defer unlock()
	have, err := readListingsFile(path)
	if err != nil {
		return err
	}
	merged, changed := mergeListings(have, recs)
	if !changed {
		return nil
	}
	data, err := encodeListings(merged)
	if err != nil {
		return fmt.Errorf("encode listing record: %w", err)
	}
	return atomicWriteFile(path, data)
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

// recordListings merges recs into the record with a conditional PUT,
// If-Match its ETag as read, or If-None-Match where it was absent; on a 412
// it reads the record again and merges into that.
func (s *s3AccrualStore) recordListings(recs []ListingRecord) error {
	var err error
	for range listingAttempts {
		var have map[string]ListingRecord
		var etag string
		if have, etag, err = s.readListings(); err != nil {
			return err
		}
		merged, changed := mergeListings(have, recs)
		if !changed {
			return nil
		}
		data, encErr := encodeListings(merged)
		if encErr != nil {
			return fmt.Errorf("encode listing record: %w", encErr)
		}
		if err = s.put(s.listingsKey(), data, etag); !errors.Is(err, ErrBudgetStoreConflict) {
			return err
		}
	}
	return fmt.Errorf("record the listings: other writers kept changing the record: %w", err)
}

// listingsOf is what a run of req records: each location it listed in
// full, at its snapshot, with each upload storing data there. One S3 says
// is missing isn't recorded, since a wrong endpoint can say that of a
// bucket that exists; its older record stands. One S3 denied listing isn't
// in req.Listings.
func listingsOf(req ReconcileRequest) []ListingRecord {
	var out []ListingRecord
	for _, ls := range req.Listings {
		if ls.BucketMissing {
			continue
		}
		key, err := canonicalLocation(ls.Location)
		if err != nil {
			continue
		}
		r := ListingRecord{Location: key, At: req.At.UTC()}
		for id, u := range ls.Uploads {
			if len(u.Data) > 0 {
				r.Uploads = append(r.Uploads, id)
			}
		}
		slices.Sort(r.Uploads)
		out = append(out, r)
	}
	return out
}
