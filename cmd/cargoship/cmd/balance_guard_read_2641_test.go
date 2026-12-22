package cmd

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// opFailure2641 is an operation of service that failed with code, as the
// SDK returns one.
func opFailure2641(service, op, code string) error {
	return &smithy.OperationError{ServiceID: service, OperationName: op,
		Err: &smithy.GenericAPIError{Code: code, Message: "cargoship-test 2641"}}
}

// truncated2641 is an operation of service whose response was cut short, as
// the SDK returns one when it can't read the response in full.
func truncated2641(service, op string) error {
	return &smithy.OperationError{ServiceID: service, OperationName: op,
		Err: &smithy.DeserializationError{Err: io.ErrUnexpectedEOF}}
}

// outOfRetries2641 is an operation of service that S3 throttled until the
// SDK's retry quota ran out: the throttle joined to the quota's error, which
// has no code, as the retryer joins them.
func outOfRetries2641(service, op string) error {
	return &smithy.OperationError{ServiceID: service, OperationName: op, Err: errors.Join(
		&smithy.GenericAPIError{Code: "SlowDown", Message: "cargoship-test 2641"},
		fmt.Errorf("failed to get rate limit token, %w", ratelimit.QuotaExceededError{Available: 0, Requested: 5}))}
}

// unknown2641 is an error type nothing in balance knows.
type unknown2641 struct{}

func (unknown2641) Error() string {
	return "cargoship-test 2641: an error of a type balance doesn't know"
}

// TestGuardReadFailed pins the #2641 review, round 9: balance takes an error
// of the guard's CheckChain or DataKey as a read S3 or KMS failed, the run's
// error, only when it holds no refusal and each of its parts is such a read.
// CheckChain joins its refusals with the HEADs it couldn't make, each
// "ErrManifestUnchecked: upload ID: S3's error", so one refusal, or one
// object that isn't there, keeps the whole a refusal.
func TestGuardReadFailed(t *testing.T) {
	slow := opFailure2641("S3", "HeadObject", "SlowDown")
	denied := opFailure2641("S3", "HeadObject", "AccessDenied")
	gone := opFailure2641("S3", "HeadObject", "NotFound")
	unchecked := func(id string, err error) error {
		return fmt.Errorf("%w: upload %s: %w", manifest.ErrManifestUnchecked, id, err)
	}
	refusal := fmt.Errorf("%w: upload u's data is stored with SSE-KMS", manifest.ErrManifestDowngrade)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"a throttled HEAD of the data", errors.Join(unchecked("u", fmt.Errorf("HEAD s3://b/k: %w", slow))), true},
		{"a denied HEAD of another upload's manifest",
			errors.Join(unchecked("u", fmt.Errorf("HEAD s3://b/m: %w", denied))), true},
		{"DataKey's denied HEAD", fmt.Errorf("HEAD s3://b/k: %w", denied), true},
		{"a network error", errors.Join(unchecked("u", &net.OpError{Op: "dial", Err: errors.New("refused")})), true},
		{"a cancel", errors.Join(unchecked("u", fmt.Errorf("HEAD s3://b/k: %w", context.Canceled))), true},
		{"two failed reads", errors.Join(unchecked("u", slow), unchecked("v", denied)), true},
		{"a refusal", errors.Join(refusal), false},
		{"a refusal beside a failed read", errors.Join(unchecked("u", slow), refusal), false},
		{"an object that isn't there", errors.Join(unchecked("u", gone)), false},
		{"a failed read beside an object that isn't there", errors.Join(unchecked("u", slow), unchecked("v", gone)), false},
		{"data stored over", errors.Join(unchecked("u", manifest.ErrDataStoredOver)), false},
		{"a failed read beside data stored over",
			errors.Join(unchecked("u", slow), unchecked("v", manifest.ErrDataStoredOver)), false},
		{"the guard given no chain", fmt.Errorf("%w: the guard was given no version chain",
			manifest.ErrManifestUnchecked), false},
		{"a ciphertext KMS finds isn't its key's",
			fmt.Errorf("decrypt: %w", opFailure2641("KMS", "Decrypt", "InvalidCiphertextException")), false},
		// The #2641 review, round 10, 2: a join wrapped once is judged by
		// its parts too.
		{"a wrapped join of a failed read and an object that isn't there",
			fmt.Errorf("upload u: %w", errors.Join(slow, gone)), false},
		{"a wrapped join of two failed reads", fmt.Errorf("upload u: %w", errors.Join(slow, denied)), true},
		{"a join in a join", errors.Join(unchecked("u", slow), fmt.Errorf("v: %w", errors.Join(denied, gone))), false},
		// The #2641 review, round 11: a fault is only what balance knows to
		// be one. A response cut short, a throttle that ran the SDK out of
		// retries, and an error of a type nothing knows are reads that
		// failed, beside an object that isn't there too.
		{"a HEAD whose response was cut short", errors.Join(unchecked("u", truncated2641("S3", "HeadObject"))), true},
		{"a HEAD throttled past the SDK's retries", errors.Join(unchecked("u", outOfRetries2641("S3", "HeadObject"))), true},
		{"DataKey's HEAD throttled past the SDK's retries",
			fmt.Errorf("HEAD s3://b/k: %w", outOfRetries2641("S3", "HeadObject")), true},
		{"an error of a type nothing knows", errors.Join(unchecked("u", unknown2641{})), true},
		{"an error of a type nothing knows beside an object that isn't there",
			errors.Join(unchecked("u", unknown2641{}), unchecked("v", gone)), false},
		{"a throttle past the SDK's retries beside a refusal", errors.Join(unchecked("u",
			outOfRetries2641("S3", "HeadObject")), refusal), false},
		{"data that isn't there", errors.Join(unchecked("u", fmt.Errorf("HEAD s3://b/k: %w",
			manifest.ErrDataObjectMissing))), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, guardReadFailed(tc.err), "%v", tc.err)
		})
	}
}

// TestChainReadFailed pins the #2641 review, round 10, 1: the errors of a
// read of one manifest are of the places it may be, its current key, and
// where a release before v0.44.0 stored it (#2486). It is the manifest's
// fault only when each of them is: not there, or not a manifest. A read S3
// or KMS failed at any of them is the run's error.
func TestChainReadFailed(t *testing.T) {
	slow := opFailure2641("S3", "GetObject", "SlowDown")
	denied := opFailure2641("S3", "GetObject", "AccessDenied")
	gone := fmt.Errorf("failed to download manifest from S3: %w",
		&smithy.OperationError{ServiceID: "S3", OperationName: "GetObject", Err: &types.NoSuchKey{}})
	rooted := func(err error) error {
		return &manifest.RootedReadRefusedError{NotFound: gone, Bucket: "b", Prefix: "p", UploadID: "u", Err: err}
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, false},
		{"not there", gone, false},
		{"throttled", fmt.Errorf("fetch ancestor: %w", slow), true},
		{"not there, and throttled where it may be too", fmt.Errorf("fetch ancestor: %w", errors.Join(gone, slow)), true},
		{"not there, and denied where a release before v0.44.0 stored it", fmt.Errorf("fetch: %w", rooted(denied)), true},
		{"not there in either place", errors.Join(gone, gone), false},
		// As manifest.downloadPlaintextManifestAt and FromJSONCompressed
		// wrap it.
		{"not a manifest", fmt.Errorf("manifest s3://b/k exists but could not be parsed: %w",
			fmt.Errorf("failed to create gzip reader: %w", gzip.ErrHeader)), false},
		{"a cancel", fmt.Errorf("fetch: %w", context.Canceled), true},
		{"a network error", &net.OpError{Op: "read", Err: errors.New("connection reset")}, true},
		{"a ciphertext KMS finds isn't its key's", opFailure2641("KMS", "Decrypt", "InvalidCiphertextException"), false},
		// The #2641 review, round 11: a fault is only what balance knows to
		// be one, and bytes that don't decode are one only once read in full.
		{"a response cut short", fmt.Errorf("download manifest s3://b/k: %w", truncated2641("S3", "GetObject")), true},
		{"a body cut short", fmt.Errorf("download manifest s3://b/k: %w", io.ErrUnexpectedEOF), true},
		{"a response the SDK can't decode", &smithy.OperationError{ServiceID: "KMS", OperationName: "Decrypt",
			Err: &smithy.DeserializationError{Err: &json.SyntaxError{}}}, true},
		{"throttled past the SDK's retries", fmt.Errorf("fetch ancestor: %w", outOfRetries2641("S3", "GetObject")), true},
		{"an error of a type nothing knows", fmt.Errorf("fetch ancestor: %w", unknown2641{}), true},
		{"not there, and an error of a type nothing knows where it may be too",
			fmt.Errorf("fetch ancestor: %w", errors.Join(gone, unknown2641{})), true},
		{"JSON that isn't a manifest", fmt.Errorf("failed to unmarshal JSON: %w", &json.SyntaxError{}), false},
		{"gzip whose checksum doesn't match", fmt.Errorf("failed to decompress JSON: %w", gzip.ErrChecksum), false},
		{"a manifest of another upload", fmt.Errorf("resolve chain: ancestor \"u\": %w",
			&manifest.UploadIDMismatchError{}), false},
		{"a manifest of another dataset", &manifest.ChainDatasetMismatchError{UploadID: "u", Parent: "v"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, chainReadFailed(tc.err), "%v", tc.err)
		})
	}
}
