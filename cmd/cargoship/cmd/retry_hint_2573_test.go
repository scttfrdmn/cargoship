package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
	"github.com/stretchr/testify/assert"
)

// TestRetryCheckHint_NotForDataBelowASealedVersionThatStaysSo pins #2573's
// review, N2. A read, verify --deep and plain verify ended the refusal of a
// version left unchecked for data below it that wasn't seen (#2569), or was
// stored over (#2541), with retryCheckHint, "run the command again": objects
// missing, a HEAD S3 refuses and data stored over stay so, and the refusal
// names the ways out. Its hint names them too (lostDataHint). A check a retry
// may get past keeps retryCheckHint, beside it too.
func TestRetryCheckHint_NotForDataBelowASealedVersionThatStaysSo(t *testing.T) {
	loc := "s3://b/p/uploads/v3/manifest.encrypted.json.gz"
	unseen := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1", Unseen: true,
		Err: errors.New("none of its data objects looked for is there")}
	denied := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1", Unseen: true,
		Err: errors.New("HEAD s3://b/p/uploads/v1/shard-0/chunk-0.tar.zst: api error Forbidden")}
	storedOver := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1",
		Err: fmt.Errorf("HEAD s3://b/p/uploads/v1/shard-0/chunk-0.tar.zst: %w", manifest.ErrDataStoredOver)}
	failedBelow := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1",
		Err: errors.New("HEAD s3://b/p/uploads/v1/shard-0/chunk-0.tar.zst: api error SlowDown")}
	failed := &manifest.ManifestUncheckedError{UploadID: "v1", Err: errors.New("api error SlowDown")}
	flat := errors.New("HEAD s3://b/p/uploads/v1/shard-0/chunk-1.tar.zst: api error SlowDown")
	plain := &manifest.UnauthenticatedManifestError{UploadID: "v2"}

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "data unseen below a sealed version", err: unseen, want: lostDataHint},
		{name: "a HEAD S3 refused below a sealed version", err: denied, want: lostDataHint},
		{name: "data stored over below a sealed version", err: storedOver, want: lostDataHint},
		{name: "two such, in one join", err: errors.Join(unseen, storedOver), want: lostDataHint},
		{name: "wrapped", err: fmt.Errorf("restore refused: %w", unseen), want: lostDataHint},
		{name: "a HEAD below a sealed version that failed", err: failedBelow, want: retryCheckHint},
		{name: "a HEAD that failed", err: failed, want: retryCheckHint},
		{name: "data unseen beside a HEAD that failed", err: errors.Join(unseen, failed), want: retryCheckHint},
		{name: "a refusal and data unseen", err: errors.Join(plain, unseen), want: trustPlaintextHint},
		{name: "a refusal and a HEAD that failed", err: errors.Join(plain, failed),
			want: trustPlaintextHint + "; " + retryCheckHint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, manifestTrustHint(tc.err), "a read's and verify --deep's hint")
			assert.Equal(t, tc.want, jobTrustHint(tc.err, &restore.Job{}), "restore jobs download's")
		})
	}

	// Plain verify's lines: its CheckHead joins a HEAD that failed flat
	// beside what it left unchecked (#2527 review, F1), which a retry may
	// get past.
	assert.Equal(t, lostDataHint, uncheckedHint(unseen))
	assert.Equal(t, lostDataHint, uncheckedHint(errors.Join(unseen, storedOver)))
	assert.Equal(t, retryCheckHint, uncheckedHint(errors.Join(unseen, flat)), "the flat failure may not repeat")
	assert.Equal(t, retryCheckHint, uncheckedHint(flat))
	assert.Equal(t, retryCheckHint, uncheckedHint(failed))
	assert.NotContains(t, lostDataHint, "run the command again")
}
