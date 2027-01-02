//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestGhostshipScuttle_PurgesACaseVariantThatHasNoIAMIdentity pins #2730's
// review. IAM user names ignore case and writer ids don't, so IAM's user
// for writer NAS1 is writer nas1's, and #2711 made the scuttle refuse it,
// deleting nothing. With --purge-data that left NAS1's data and its
// config with no way to purge them. NAS1 has no IAM identity to revoke, so
// now the scuttle says so, leaves nas1's identity as it is, and purges
// NAS1's data and config.
//
// The emulator's IAM compares names exactly, so a proxy answers the
// scuttle's GetUser of NAS1's user as IAM does, with nas1's, and counts
// every other IAM call that names it.
func TestGhostshipScuttle_PurgesACaseVariantThatHasNoIAMIdentity(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	api := iam.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	nas1, err := fleet.MintWriter(ctx, api, "nas1", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",`+
		`"Action":"s3:PutObject","Resource":"arn:aws:s3:::b/writers/nas1/*"}]}`)
	require.NoError(t, err)
	t.Cleanup(func() { _ = fleet.ScuttleWriterIAM(context.Background(), api, "nas1") })

	purged := []string{"nas/writers/NAS1/status.json", "nas/writers/NAS1/uploads/u1/manifest.json",
		"nas/fleet/NAS1/config.yaml", "nas/fleet/NAS1/config.yaml.sig"}
	kept := []string{"nas/writers/nas1/status.json", "nas/fleet/nas1/config.yaml", "nas/fleet/nas1/config.yaml.sig"}
	putPurgeTestKeys(t, e, append(slices.Clone(purged), kept...)...)

	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	var gets int
	var others []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/" { // an IAM call
			body, rerr := io.ReadAll(r.Body)
			if rerr != nil {
				http.Error(w, rerr.Error(), http.StatusBadRequest)
				return
			}
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
			form, _ := url.ParseQuery(string(body))
			if strings.EqualFold(form.Get("UserName"), "cargoship-writer-nas1") {
				mu.Lock()
				defer mu.Unlock()
				if form.Get("Action") != "GetUser" {
					others = append(others, form.Get("Action"))
					w.WriteHeader(http.StatusForbidden)
					return
				}
				gets++
				w.Header().Set("Content-Type", "text/xml")
				_, _ = w.Write([]byte(`<GetUserResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><GetUserResult>` +
					`<User><Path>/cargoship/</Path><UserName>cargoship-writer-nas1</UserName><UserId>AIDANAS1</UserId>` +
					`<Arn>arn:aws:iam::123456789012:user/cargoship/cargoship-writer-nas1</Arn>` +
					`<CreateDate>2026-12-01T00:00:00Z</CreateDate></User></GetUserResult>` +
					`<ResponseMetadata><RequestId>2730</RequestId></ResponseMetadata></GetUserResponse>`))
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)

	// Without --purge-data nothing is done, and the refusal says how to purge.
	out, err := runGhostship(t, "scuttle", "NAS1", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), `writer "nas1"`)
	assert.Contains(t, err.Error(), "--purge-data")

	// A policy of NAS1's own name, which a mint before #2711 (v0.55.0)
	// created before it found nas1's user, held by no one: #3171, the
	// scuttle leaves it, as it leaves everything beside nas1's user, and
	// names it with the command to delete it (review).
	orphan, err := api.CreatePolicy(ctx, &iam.CreatePolicyInput{PolicyName: aws.String(fleet.WriterIdentityName("NAS1")),
		Path: aws.String("/cargoship/"), PolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
			`"Action":"s3:PutObject","Resource":"arn:aws:s3:::b/writers/NAS1/*"}]}`)})
	require.NoError(t, err)
	orphanARN := aws.ToString(orphan.Policy.Arn)

	out, err = runGhostship(t, "scuttle", "NAS1", "--purge-data", "s3://"+e.bucket+"/nas", "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, `Writer "NAS1" has no IAM identity of its own`)
	assert.Contains(t, out, `writer "nas1"'s`)
	assert.NotContains(t, out, "deleted policy")
	assert.Contains(t, out, "aws iam delete-policy --policy-arn "+orphanARN, "#3171 review: the scuttle names the policy it leaves")
	_, gerr := api.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(orphanARN)})
	assert.NoError(t, gerr, "the policy of NAS1's own name is left")
	assert.NotContains(t, out, "Revoked IAM identity")
	assert.Contains(t, out, "Purged 4 object(s)")
	mu.Lock()
	assert.Equal(t, 2, gets, "each scuttle read the user")
	assert.Empty(t, others, "nothing else was asked of nas1's user")
	mu.Unlock()
	for _, key := range purged {
		assert.False(t, purgeTestKeyExists(e, key), "the purge left writer NAS1's %s", key)
	}
	for _, key := range kept {
		assert.True(t, purgeTestKeyExists(e, key), "the purge deleted writer nas1's %s", key)
	}

	// nas1's identity is as it was minted.
	keys, err := api.ListAccessKeys(ctx, &iam.ListAccessKeysInput{UserName: aws.String(nas1.UserName)})
	require.NoError(t, err)
	require.Len(t, keys.AccessKeyMetadata, 1)
	assert.Equal(t, nas1.AccessKeyID, aws.ToString(keys.AccessKeyMetadata[0].AccessKeyId))
	attached, err := api.ListAttachedUserPolicies(ctx, &iam.ListAttachedUserPoliciesInput{UserName: aws.String(nas1.UserName)})
	require.NoError(t, err)
	require.Len(t, attached.AttachedPolicies, 1)
	assert.Equal(t, nas1.PolicyARN, aws.ToString(attached.AttachedPolicies[0].PolicyArn))
}
