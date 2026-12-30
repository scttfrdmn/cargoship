package cost

// Where the budget gate's reservations are kept (#2880): a document of their
// own, which no cargoship before v0.56.0 reads or writes.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// reservationsName is the reservations' object under an S3 store's
// accrualDir.
const reservationsName = "reservations.json"

func (s localStore) reservationStore() reservationStore { return &localReservationStore{budget: s} }

func (s *s3Store) reservationStore() reservationStore {
	return &s3ReservationStore{client: s.client, bucket: s.bucket, prefix: s.prefix}
}

// reservationSibling is the reservations' file beside a local store's file:
// budgets.json's is budgets.reservations.json, and a file not named .json
// gets .reservations.json added.
func reservationSibling(path string) string {
	if base, ok := strings.CutSuffix(path, ".json"); ok {
		return base + ".reservations.json"
	}
	return path + ".reservations.json"
}

// localReservationStore is a local store's reservations: one document in the
// sibling file (reservationSibling), written atomically under a lock file of
// its own, its token a content hash of the file a load read. It gives no
// time: the Manager's clock is the store's.
type localReservationStore struct {
	budget localStore
}

func (s *localReservationStore) file() (string, error) {
	path, err := s.budget.file()
	if err != nil {
		return "", err
	}
	return reservationSibling(path), nil
}

func (s *localReservationStore) where() string {
	path, err := s.file()
	if err != nil {
		return "the budget gate's reservations"
	}
	return fmt.Sprintf("%q", path)
}

// loadReservations reads the file: a missing one is none, with the absent
// token; one that can't be used is reservationsDocError's.
func (s *localReservationStore) loadReservations(context.Context) (reservationRead, error) {
	path, err := s.file()
	if err != nil {
		return reservationRead{}, err
	}
	return readReservationFile(path)
}

func readReservationFile(path string) (reservationRead, error) {
	data, err := readStoreFile(path)
	if os.IsNotExist(err) {
		return reservationRead{token: localTokenAbsent}, nil
	}
	if isStoreDocTooLarge(err) {
		return reservationRead{}, reservationsDocError(fmt.Sprintf("%q", path), err)
	}
	if err != nil {
		return reservationRead{}, fmt.Errorf("read budget gate reservations %q: %w", path, err)
	}
	d, err := decodeReservationDoc(data)
	if err != nil {
		return reservationRead{}, reservationsDocError(fmt.Sprintf("%q", path), err)
	}
	return reservationRead{doc: d, token: localToken(data)}, nil
}

// saveReservations writes d, under the file's lock, if the file is still
// the one tok was read from. It never writes over a file it can't read.
func (s *localReservationStore) saveReservations(_ context.Context, d reservationDoc, tok Token) error {
	path, err := s.file()
	if err != nil {
		return err
	}
	data, err := encodeReservationDoc(d)
	if err != nil {
		return fmt.Errorf("encode budget gate reservations: %w", err)
	}
	unlock, err := lockStoreFile(path)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := readReservationFile(path)
	if err != nil {
		return err
	}
	if tok != current.token {
		return fmt.Errorf("save budget gate reservations %q: %w", path, ErrBudgetStoreConflict)
	}
	return atomicWriteFile(path, data)
}

// s3ReservationStore is an S3 store's reservations: <prefix>accrual/v1/
// reservations.json, written with a conditional PUT.
type s3ReservationStore struct {
	client s3API
	bucket string
	prefix string
}

func (s *s3ReservationStore) key() string { return s.prefix + accrualDir + reservationsName }

func (s *s3ReservationStore) where() string { return "s3://" + s.bucket + "/" + s.key() }

// accessError is errAccrualAccessDenied for action on the reservations,
// naming the policy the store needs: accrual/*, as the ledger's.
func (s *s3ReservationStore) accessError(action string, err error) error {
	return (&s3AccrualStore{bucket: s.bucket, prefix: s.prefix}).accessError(s.key(), action, err)
}

// loadReservations reads the object: an absent one is none, with the
// absent token. The time is the response's Date. A read S3 denies may be of
// an object that doesn't exist (createDenied).
func (s *s3ReservationStore) loadReservations(ctx context.Context) (reservationRead, error) {
	out, err := s.get(ctx)
	if isAccessDenied(err) {
		return s.createDenied(ctx, err)
	}
	return s.read(out, err)
}

func (s *s3ReservationStore) get(ctx context.Context) (*s3.GetObjectOutput, error) {
	return s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s.key())})
}

// createDenied answers denied, S3's 403 to the reservations' read, which it
// gives for an object that doesn't exist to credentials whose s3:ListBucket
// doesn't cover it, not 404 (#2880 review, round 6): as an s3:prefix
// condition can leave it out. The object is created, empty, with a
// conditional PUT (If-None-Match: *), and read as that: none, at its ETag,
// at the response's time. A 412 says it exists, and it is read again. So
// does a 409 ConditionalRequestConflict (#2880 review, round 9), another
// gate's create in progress; while that read is still denied, as before the
// other create lands, the create is tried again, up to reservationAttempts
// times. A read still denied, and a create S3 refuses, are
// errAccrualAccessDenied, naming s3:ListBucket with the rest.
func (s *s3ReservationStore) createDenied(ctx context.Context, denied error) (reservationRead, error) {
	data, err := encodeReservationDoc(reservationDoc{})
	if err != nil {
		return reservationRead{}, fmt.Errorf("encode budget gate reservations: %w", err)
	}
	for attempt := 0; ; attempt++ {
		put, err := s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s.key()),
			Body: bytes.NewReader(data), IfNoneMatch: aws.String("*")})
		if err == nil {
			return reservationRead{token: Token(aws.ToString(put.ETag)), now: responseDate(put.ResultMetadata)}, nil
		}
		if !isWriteConflict(err) {
			return reservationRead{}, s.createError(denied, err)
		}
		out, gerr := s.get(ctx)
		if !isAccessDenied(gerr) {
			return s.read(out, gerr)
		}
		if !isRequestConflict(err) {
			return reservationRead{}, s.accessError("s3:GetObject", fmt.Errorf("%w; they exist: the conditional PUT that "+
				"would create them got 412", gerr))
		}
		if attempt+1 >= reservationAttempts || ctx.Err() != nil {
			return reservationRead{}, s.accessError("s3:GetObject", fmt.Errorf("%w; another gate is creating them: the "+
				"conditional PUT that would create them got 409 ConditionalRequestConflict, %d times", gerr, attempt+1))
		}
		waitReservation(ctx, attempt)
	}
}

// createError is createDenied's error for a create S3 answered with err,
// not a conflict, the read having been denied.
func (s *s3ReservationStore) createError(denied, err error) error {
	if isAccessDenied(err) {
		return s.accessError("s3:GetObject", fmt.Errorf("%w; and s3:PutObject of them, the conditional PUT "+
			"that creates them should they not exist, was refused too: %w", denied, err))
	}
	return s.accessError("s3:GetObject", fmt.Errorf("%w; and the conditional PUT that creates them, "+
		"should they not exist, failed: %w", denied, err))
}

// viewReservations reads the object as loadReservations does, but never
// creates it: a command that only reads the reservations (GateReservations,
// `budget status`) writes nothing. A read S3 denies is the error.
func (s *s3ReservationStore) viewReservations(ctx context.Context) (reservationRead, error) {
	out, err := s.get(ctx)
	return s.read(out, err)
}

// read is the reservations as get got them, out or err.
func (s *s3ReservationStore) read(out *s3.GetObjectOutput, err error) (reservationRead, error) {
	if err != nil {
		switch {
		case isNotFound(err):
			return reservationRead{token: localTokenAbsent, now: errorDate(err)}, nil
		case isAccessDenied(err):
			return reservationRead{}, s.accessError("s3:GetObject", err)
		}
		return reservationRead{}, fmt.Errorf("read %s: %w", s.where(), err)
	}
	defer func() { _ = out.Body.Close() }()
	data, err := readBounded(out.Body, objectSize(out.ContentLength), maxStoreDocBytes)
	if isStoreDocTooLarge(err) {
		return reservationRead{}, reservationsDocError(s.where(), err)
	}
	if err != nil {
		return reservationRead{}, fmt.Errorf("read %s: %w", s.where(), err)
	}
	d, err := decodeReservationDoc(data)
	if err != nil {
		return reservationRead{}, reservationsDocError(s.where(), err)
	}
	return reservationRead{doc: d, token: Token(aws.ToString(out.ETag)), now: responseDate(out.ResultMetadata)}, nil
}

// saveReservations writes d if the object is still at tok's ETag
// (If-Match), or still absent for the absent token (If-None-Match: *). A
// 412, or a 409 ConditionalRequestConflict (isWriteConflict, #2880 review,
// round 9), is ErrBudgetStoreConflict, so the caller reads the reservations
// again and retries.
func (s *s3ReservationStore) saveReservations(ctx context.Context, d reservationDoc, tok Token) error {
	data, err := encodeReservationDoc(d)
	if err != nil {
		return fmt.Errorf("encode budget gate reservations: %w", err)
	}
	in := &s3.PutObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s.key()), Body: bytes.NewReader(data)}
	if tok == localTokenAbsent || tok == "" {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = aws.String(string(tok))
	}
	_, err = s.client.PutObject(ctx, in)
	switch {
	case err == nil:
		return nil
	case isWriteConflict(err):
		return fmt.Errorf("conditional put %s: %w (%w)", s.where(), ErrBudgetStoreConflict, err)
	case isAccessDenied(err):
		return s.accessError("s3:PutObject", err)
	}
	return fmt.Errorf("conditional put %s: %w", s.where(), err)
}
