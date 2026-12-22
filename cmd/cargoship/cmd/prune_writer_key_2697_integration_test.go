//go:build integration

package cmd

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_StoresTheCompactionOfDataOutsideKMSUnderNoWritersKey pins #2697:
// the compaction of a chain none of whose data is under a KMS key was stored
// as the version's manifest object is, under its KMS key when it has one.
// Whoever stored that manifest chose that key: anyone with PutObject could
// store it under a key of their own the operator may use, and prune stored
// the dataset's one manifest of the versions it deleted under it, with the
// operator's credentials. Once the key's owner revoked the grant, nothing
// could read it. The compaction is stored with SSE-S3 now, which needs no
// key, and vouches for no data under one.
func TestPrune_StoresTheCompactionOfDataOutsideKMSUnderNoWritersKey(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	const prefix = "compaction-writer-key-2697"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2697 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 2697 b\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	head := vs[0]
	if head.PreviousManifestID == "" {
		head = vs[1]
	}
	current := manifest.UploadKey(prefix, head.UploadID, manifest.ManifestFileNameGZ)

	// The head's manifest, stored again as it is under a key its writer chose.
	writers := e.newKey(t)
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(current), Body: bytes.NewReader(e.objectBody(t, current)),
		ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(writers)})
	require.NoError(t, err)
	require.Equal(t, writers, e.manifestSSEKey(t, prefix, head.UploadID), "the manifest is under the writer's key")

	var asked, askedKey atomic.Value
	compactionHook(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") == "" &&
			strings.HasSuffix(r.URL.Path, "/"+current)
	}, true, func(r *http.Request) {
		asked.Store(r.Header.Get("X-Amz-Server-Side-Encryption"))
		askedKey.Store(r.Header.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"))
	})
	out, err := e.prune2614(t, prefix, head.DatasetID)
	t.Log(out)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload")
	assert.Equal(t, string(types.ServerSideEncryptionAes256), asked.Load(),
		"the compaction asks for SSE-S3, not for the key its manifest's writer chose")
	assert.Empty(t, askedKey.Load(), "it names no KMS key")
	assert.Empty(t, e.manifestSSEKey(t, prefix, head.UploadID), "the compaction is under no KMS key")
	// A read trusts it as it trusted the chain: none of its data is under a key.
	e.restoresAll2141(t, prefix, head.UploadID, map[string]string{
		"a.txt": "cargoship-test 2697 a\n", "b.txt": "cargoship-test 2697 b\n"})
}
