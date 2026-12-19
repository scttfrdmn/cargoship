//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// kmsDenyingDescribeKey2582 returns a KMS client for the emulator that KMS
// refuses kms:DescribeKey, as the write-only policy `ghostship init --mint`
// mints allows none, and serves every other request.
func kmsDenyingDescribeKey2582(t *testing.T) *kms.Client {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") == "TrentService.DescribeKey" {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"cargoship-test 2582: not authorized to `+
				`perform kms:DescribeKey"}`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return kms.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(srv.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
}

// TestRunOneSync_AWriteOnlyWriterGivenAnAliasSealsOverItsOwnPlaintextDataset
// pins N1 of PR #2582's security review, round 2: #2573's write-only writer,
// given its key as an alias, as the docs give kms_key_id, and allowed no
// kms:DescribeKey. Its plaintext versions record the alias. S3 refuses it
// each HEAD of their data, so it judges them by that record alone, and it
// resolved its own alias to the key's ARN with the request it seals under
// it with: the alias, which it couldn't resolve with kms:DescribeKey, was a
// key it didn't trust, and every cycle that sealed over its own dataset was
// refused. The alias as the writer is given it is its own key.
func TestRunOneSync_AWriteOnlyWriterGivenAnAliasSealsOverItsOwnPlaintextDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	key := e.newKey(t)
	alias := fmt.Sprintf("alias/cargoship-test-2582-wo-%d", time.Now().UnixNano())
	_, err := e.kms.CreateAlias(ctx, &kms.CreateAliasInput{AliasName: aws.String(alias), TargetKeyId: aws.String(key)})
	require.NoError(t, err)
	denying := kmsDenyingDescribeKey2582(t)
	_, err = denying.DescribeKey(ctx, &kms.DescribeKeyInput{KeyId: aws.String(alias)})
	require.Error(t, err, "this writer may make no kms:DescribeKey")

	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2582 a\n"})
	p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", manifestObjectsOnly("writers/w1")))
	p.enc = syncEncryption{kmsKeyID: alias, kmsClient: denying}
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "cycle 1, plaintext manifests")
	require.NotNil(t, res.Result)
	v1 := res.Result.UploadID

	p.enc.encryptManifest = true // encrypt_manifest turned on
	for i, name := range []string{"c2.txt", "c3.txt"} {
		cycle := i + 2
		touchFile(t, src, name, "cargoship-test 2582 "+name+"\n", time.Now().Add(-time.Hour))
		res, err := runOneSync(ctx, p)
		require.NoError(t, err, "cycle %d, encrypt_manifest on: a write-only writer given an alias builds on its own "+
			"dataset", cycle)
		require.NotNil(t, res.Result, "cycle %d writes a version", cycle)
		if cycle == 2 {
			assert.Contains(t, res.ParentNote, "this writer couldn't check the data of upload "+v1)
			assert.NotContains(t, res.ParentNote, "couldn't resolve", "its own key, with no kms:DescribeKey")
		}
	}
	assert.Len(t, encryptedVersions(t, e, p.prefix), 2, "cycles 2 and 3 are sealed")
}
