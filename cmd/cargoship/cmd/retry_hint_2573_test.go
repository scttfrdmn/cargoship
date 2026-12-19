package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRetryCheckHint_NotForDataBelowASealedVersionThatStaysSo pins #2573's
// review, N2. A read, verify --deep and plain verify ended the refusal of a
// version left unchecked for data below it that wasn't seen (#2569), or was
// stored over (#2541), with retryCheckHint, "run the command again": objects
// missing, a HEAD S3 refuses and data stored over stay so, and the refusal
// names the ways out. Its hint names them too (lostDataHint). A check a retry
// may get past keeps retryCheckHint, beside it too. Round 2: for a HEAD S3
// refused, the hint names the permissions to give first (N5, deniedDataHint),
// and beside a refusal the flags it names are followed by what no flag gets
// past (N6, lostDataSuffix); a retryable part wrapped once keeps the retry
// hint (N4, h10). Round 3: that suffix names the permissions first for a
// HEAD S3 refused (n1, deniedDataSuffix), and a retryable part beside a lost
// one gets both hints with no refusal too, as it does beside one (n2). PR
// #2582 review round 4, R3-N1: an alias that kms:DescribeKey failed to
// resolve for a reason a retry gets again (an invalid ARN, a cancelled
// request) took retryCheckHint, though a retry gets it again, and lostDataHint
// would name the ways out of data lost, which it isn't. It gets aliasFixHint,
// which says to fix what the failure names first. PR #2585 review round 2,
// R2-n3: a cancelled request isn't a failure that repeats, so it gets
// retryCheckHint, not aliasFixHint.
func TestRetryCheckHint_NotForDataBelowASealedVersionThatStaysSo(t *testing.T) {
	loc := "s3://b/p/uploads/v3/manifest.encrypted.json.gz"
	unseen := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1", Unseen: true,
		Err: errors.New("none of its data objects looked for is there")}
	denied := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1", Unseen: true, Denied: true,
		Err: errors.New("HEAD s3://b/p/uploads/v1/shard-0/chunk-0.tar.zst: api error Forbidden")}
	storedOver := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1",
		Err: fmt.Errorf("HEAD s3://b/p/uploads/v1/shard-0/chunk-0.tar.zst: %w", manifest.ErrDataStoredOver)}
	failedBelow := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1",
		Err: errors.New("HEAD s3://b/p/uploads/v1/shard-0/chunk-0.tar.zst: api error SlowDown")}
	// PR #2582 review round 2, B2: data outside KMS under a manifest that
	// records a key stays so too.
	outside := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1",
		Err: fmt.Errorf("%w: upload v1's data object ...", manifest.ErrDataOutsideRecordedKey)}
	// PR #2582 review round 3, N2: an alias KMS may not fail to resolve
	// again, which a retry may get past.
	aliasFailed := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1",
		Err: fmt.Errorf("%w: upload v1's manifest records its data under alias/dataset, and kms:DescribeKey of it "+
			"failed: api error ThrottlingException", manifest.ErrAliasUnresolved)}
	aliasThrottled := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1",
		Err: &manifest.AliasUnresolvedError{UploadID: "v1", Alias: "alias/dataset", Passing: true,
			Err: errors.New("api error ThrottlingException: Rate exceeded")}}
	// Round 4, R3-N1: one it fails to resolve for any other reason, which
	// a retry gets again until what it names is fixed.
	aliasRepeats := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1",
		Err: &manifest.AliasUnresolvedError{UploadID: "v1", Alias: "alias/dataset",
			Err: errors.New("api error InvalidArnException: Invalid arn")}}
	aliasCancelled := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1",
		Err: &manifest.AliasUnresolvedError{UploadID: "v1", Alias: "alias/dataset",
			Err: fmt.Errorf("operation error KMS: DescribeKey: %w", context.Canceled)}}
	failed := &manifest.ManifestUncheckedError{UploadID: "v1", Err: errors.New("api error SlowDown")}
	flat := errors.New("HEAD s3://b/p/uploads/v1/shard-0/chunk-1.tar.zst: api error SlowDown")
	plain := &manifest.UnauthenticatedManifestError{UploadID: "v2"}

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "data unseen below a sealed version", err: unseen, want: lostDataHint},
		{name: "a HEAD S3 refused below a sealed version", err: denied, want: deniedDataHint + lostDataHint},
		{name: "a HEAD S3 refused, beside data unseen", err: errors.Join(unseen, denied),
			want: deniedDataHint + lostDataHint},
		{name: "data stored over below a sealed version", err: storedOver, want: lostDataHint},
		{name: "data outside KMS under a recorded key below a sealed version", err: outside, want: lostDataHint},
		{name: "a refusal and data outside KMS under a recorded key", err: errors.Join(plain, outside),
			want: trustPlaintextHint + "; " + lostDataSuffix},
		{name: "two such, in one join", err: errors.Join(unseen, storedOver), want: lostDataHint},
		{name: "wrapped", err: fmt.Errorf("restore refused: %w", unseen), want: lostDataHint},
		{name: "a HEAD below a sealed version that failed", err: failedBelow, want: retryCheckHint},
		{name: "an alias below a sealed version KMS may not fail to resolve again", err: aliasFailed,
			want: retryCheckHint},
		{name: "an alias KMS throttled", err: aliasThrottled, want: retryCheckHint},
		{name: "an alias with an invalid ARN", err: aliasRepeats, want: aliasFixHint},
		{name: "an alias whose request was cancelled", err: aliasCancelled, want: retryCheckHint},
		{name: "a refusal and an alias with an invalid ARN", err: errors.Join(plain, aliasRepeats),
			want: trustPlaintextHint + "; " + aliasFixHint},
		{name: "an alias with an invalid ARN beside a HEAD that failed", err: errors.Join(aliasRepeats, failed),
			want: retryCheckHint + "; " + aliasFixHint},
		{name: "an alias with an invalid ARN beside data unseen", err: errors.Join(aliasRepeats, unseen),
			want: aliasFixHint + "; " + lostDataSuffix},
		{name: "a HEAD below a sealed version that failed, wrapped", err: fmt.Errorf("x: %w", failedBelow),
			want: retryCheckHint},
		{name: "a HEAD that failed", err: failed, want: retryCheckHint},
		{name: "data unseen beside a HEAD that failed", err: errors.Join(unseen, failed),
			want: retryCheckHint + "; " + lostDataSuffix},
		{name: "a HEAD S3 refused beside a HEAD that failed", err: errors.Join(denied, failed),
			want: retryCheckHint + "; " + deniedDataSuffix},
		{name: "a refusal and data unseen", err: errors.Join(plain, unseen),
			want: trustPlaintextHint + "; " + lostDataSuffix},
		{name: "a refusal and a HEAD S3 refused", err: errors.Join(plain, denied),
			want: trustPlaintextHint + "; " + deniedDataSuffix},
		{name: "a refusal, data unseen and a HEAD that failed", err: errors.Join(plain, unseen, failed),
			want: trustPlaintextHint + "; " + retryCheckHint + "; " + lostDataSuffix},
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
	assert.Equal(t, deniedDataHint+lostDataHint, uncheckedHint(denied))
	assert.Equal(t, lostDataHint, uncheckedHint(errors.Join(unseen, storedOver)))
	assert.Equal(t, lostDataHint, uncheckedHint(outside))
	assert.Contains(t, lostDataHint, "under the KMS key its manifest records", "n2")
	// PR #2585 review round 2: below a manifest that records no key, data
	// stored again under a key the manifest isn't stored under is stored
	// over (#2562), so the way out stores its manifests too.
	for _, way := range []string{lostDataHint, lostDataSuffix, deniedDataSuffix} {
		assert.Contains(t, way, "when it records none, under the dataset's, and its manifests too unless they are "+
			"stored under it already")
	}
	assert.Equal(t, retryCheckHint+"; "+lostDataSuffix, uncheckedHint(errors.Join(unseen, flat)),
		"the flat failure may not repeat, and the rest no retry gets past")
	assert.Equal(t, retryCheckHint, uncheckedHint(flat))
	assert.Equal(t, retryCheckHint, uncheckedHint(failed))
	assert.NotContains(t, lostDataHint, "run the command again")
	// PR #2582 review round 4, R3-N1.
	assert.Equal(t, aliasFixHint, uncheckedHint(aliasRepeats))
	assert.Equal(t, retryCheckHint, uncheckedHint(aliasThrottled))
	assert.NotContains(t, aliasFixHint, "store the data", "an alias that isn't resolved is no data lost")
	// PR #2585 review round 2, R2-n3.
	assert.Equal(t, retryCheckHint, uncheckedHint(aliasCancelled))
	assert.NotContains(t, uncheckedHint(aliasCancelled), aliasFixHint, "a cancelled request doesn't repeat")
}

// TestPlainVerify_SaysWhatGetsPastWhatItLeftUnchecked pins #2573's review
// round 2, N4 (h6): plain verify's "not fully checked" line, under a
// refusal, gives the hint for what it left unchecked, lostDataHint for data
// below a sealed version that wasn't seen, as its "not checked" line does
// alone; deniedDataHint first for a HEAD S3 refused (N5), and retryCheckHint
// for a HEAD that failed.
func TestPlainVerify_SaysWhatGetsPastWhatItLeftUnchecked(t *testing.T) {
	loc := "s3://b/p/uploads/v3/manifest.encrypted.json.gz"
	unseen := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1", Unseen: true,
		Err: errors.New("none of its data objects looked for is there")}
	denied := &manifest.ManifestUncheckedError{UploadID: "v3", Location: loc, Below: "v1", Unseen: true, Denied: true,
		Err: errors.New("HEAD s3://b/p/uploads/v1/shard-0/chunk-0.tar.zst: api error Forbidden")}
	failed := &manifest.ManifestUncheckedError{UploadID: "v1", Err: errors.New("api error SlowDown")}
	plain := &manifest.UnauthenticatedManifestError{UploadID: "v2"}
	for _, tc := range []struct {
		name string
		err  error
		line string // the line that says what it left unchecked
		hint string
	}{
		{name: "a refusal beside data unseen", err: errors.Join(plain, unseen),
			line: "   Manifest storage: not fully checked: ", hint: lostDataHint},
		{name: "a refusal beside a HEAD S3 refused", err: errors.Join(plain, denied),
			line: "   Manifest storage: not fully checked: ", hint: deniedDataHint + lostDataHint},
		{name: "a refusal beside a HEAD that failed", err: errors.Join(plain, failed),
			line: "   Manifest storage: not fully checked: ", hint: retryCheckHint},
		{name: "a refusal beside data unseen and a HEAD that failed", err: errors.Join(plain, unseen, failed),
			line: "   Manifest storage: not fully checked: ", hint: retryCheckHint + "; " + lostDataSuffix},
		{name: "data unseen alone", err: unseen, line: "   Manifest storage: not checked: ", hint: lostDataHint},
		{name: "a HEAD S3 refused alone", err: denied, line: "   Manifest storage: not checked: ",
			hint: deniedDataHint + lostDataHint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			printStorageCheck(&b, tc.err)
			out := b.String()
			_, after, ok := strings.Cut(out, tc.line)
			require.True(t, ok, "it says what it left unchecked:\n%s", out)
			assert.Contains(t, after, "\n   💡 "+tc.hint+"\n", "the way past it follows:\n%s", out)
			if !strings.Contains(tc.hint, retryCheckHint) {
				assert.NotContains(t, after, retryCheckHint, "running it again gets past nothing here:\n%s", out)
			}
		})
	}
	t.Run("nothing", func(t *testing.T) {
		var b strings.Builder
		printStorageCheck(&b, nil)
		assert.Empty(t, b.String())
	})
}
