//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/encryption"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_ReadsTheKeyOfItsDataAgainBeforeItStores pins the #2638 review,
// round 7, 1: of a chain --trust-plaintext-manifest let a version of
// through, prune found the key of the compaction's data once, before it
// planned, and stored the compaction by that answer. Here the version is a
// head stored under the planter's key, whose own data, c.txt again, and the
// data below it are under the dataset's key, so the compaction is to be
// stored as the head is, under the planter's key, which a read refuses over
// that data. The data is stored over under the
// planter's key between the plan and the compaction: stored by the plan's
// answer, the compaction was under the key of the data it names, and every
// read after trusted it with no flag. Prune reads the key again before it
// stores, and a read without the flag refuses what it stored.
func TestPrune_ReadsTheKeyOfItsDataAgainBeforeItStores(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key, planter := e.newKey(t), e.newKey(t)
	const prefix = "trusted-stored-over-2638"
	v1, v2 := e.keyedDataset2614(t, prefix, key)
	head := e.genuineOver2638(t, prefix, key, v2, v2)
	headKey := manifest.UploadKey(prefix, head.UploadID, manifest.ManifestFileNameGZ)
	storeUnder := func(k, under string) {
		t.Helper()
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader(e.objectBody(t, k)), ServerSideEncryption: types.ServerSideEncryptionAwsKms,
			SSEKMSKeyId: aws.String(under)})
		require.NoError(t, err)
	}
	storeUnder(headKey, planter)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + head.UploadID
	out, err := runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, "a read refuses the head:\n%s", out)

	var data []string
	for _, m := range []*manifest.Manifest{head, v2, v1} {
		data = append(data, namedDataKeys2614(m, prefix)...)
	}
	require.NotEmpty(t, data)
	// The plan HEADs the head's manifest as it judges the chain; the first
	// GET of it after that is the compaction's, once the plan is made.
	var headed, fired atomic.Bool
	compactionHook(t, func(r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/"+headKey) {
			return false
		}
		if r.Method == http.MethodHead {
			headed.Store(true)
			return false
		}
		return r.Method == http.MethodGet && headed.Load()
	}, true, func(*http.Request) {
		fired.Store(true)
		for _, k := range data {
			storeUnder(k, planter)
		}
	})

	// The #2697 review: --kms-key-id vouches for the head's key, or prune
	// refuses to store anything under it, before it plans
	// (TestPrune_ATrustedManifestUnderAWritersKey).
	out, err = e.prune2614(t, prefix, v2.DatasetID, "--trust-plaintext-manifest", "--kms-key-id", planter)
	t.Log(out)
	require.True(t, fired.Load(), "the data was stored over between the plan and the compaction:\n%s", out)
	if err == nil {
		require.Contains(t, out, "Compacted upload")
		assert.False(t, encryption.SameKey(e.manifestSSEKey(t, prefix, head.UploadID), planter),
			"the compaction isn't stored under the key its data is under now")
	}
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, "a read without the flag refuses what prune stored, as it refused the head:\n%s", out)
}
