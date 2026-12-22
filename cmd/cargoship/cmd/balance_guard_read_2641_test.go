package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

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
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, guardReadFailed(tc.err), "%v", tc.err)
		})
	}
}
