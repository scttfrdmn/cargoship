//go:build integration

package cmd

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunOneSync_MoveToTheAWSManagedKeyIsRefused pins #2936. A cycle
// refused the next version of a dataset whose data is under a customer
// managed key only when its config dropped the key. One whose config moved
// the key to the AWS managed key alias/aws/s3 stored that version under it,
// where s3:GetObject alone reads it, and a pulled config's widening check
// (#2884) doesn't stop it when the agent has no saved baseline, as on a first
// start. The cycle is refused now, as for a dropped key, and writes nothing;
// drop_encryption is the way past, as there.
func TestRunOneSync_MoveToTheAWSManagedKeyIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2936 a\n", "b.txt": "cargoship-test 2936 b\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	p.enc = syncEncryption{kmsKeyID: key, kmsClient: e.kms}
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	touchFile(t, src, "a.txt", "cargoship-test 2936 a, v2\n", time.Now().Add(-time.Hour))
	before := e.keys(t, p.prefix)

	for _, managed := range []string{"alias/aws/s3", "arn:aws:kms:us-east-1:000000000000:alias/aws/s3"} {
		run := p
		run.enc = syncEncryption{kmsKeyID: managed, kmsClient: e.kms}
		_, err := runOneSync(ctx, run)
		require.Error(t, err, "a move to %s must not store the next version under it", managed)
		t.Log(err)
		assert.True(t, errors.Is(err, ErrUsage), "a config problem: %v", err)
		assert.Contains(t, err.Error(), "the version this cycle builds on (upload "+first.Result.UploadID+")")
		assert.Contains(t, err.Error(), managed+", the AWS managed key")
		assert.Contains(t, err.Error(), "s3_config.kms_key_id")
		assert.Contains(t, err.Error(), "drop_encryption: true")
		assert.Equal(t, before, e.keys(t, p.prefix), "nothing is written")
	}

	// drop_encryption says the move is meant: a new dataset under aws/s3.
	run := p
	run.enc, run.dropEncryption = syncEncryption{kmsKeyID: "alias/aws/s3", kmsClient: e.kms}, true
	dropped, err := runOneSync(ctx, run)
	require.NoError(t, err)
	assert.Empty(t, dropped.PrevUploadID, "a new dataset")
}
