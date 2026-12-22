//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestEmulatorKeepsTwinKeysApart2715 guards the emulator pin in go.mod
// (#2715, #2142). Substrate before v0.136.0 stored an object's body in an
// afero MemMapFs at "/" + bucket + "/" + key, and MemMapFs cleans that path,
// so x//y/k and x/y/k, or /p/k and p/k, shared one body while their metadata
// and listings stayed apart: a PUT of either replaced the body of both, and
// in an unversioned bucket a DELETE of either removed it. Real S3 keys an
// object by its exact key, so these are four distinct objects. Many of this
// package's tests hold both spellings of a rooted or cleaned prefix; on an
// emulator that aliases them, they pass or fail for the wrong reason. This
// test fails on such an emulator, so a downgrade of the pin can't go unseen.
func TestEmulatorKeepsTwinKeysApart2715(t *testing.T) {
	twins := []struct{ name, a, b string }{
		{"cleaned", "x//y/k", "x/y/k"},
		{"rooted", "/p/k", "p/k"},
	}
	for _, versioned := range []bool{false, true} {
		for _, tc := range twins {
			name := tc.name + "/unversioned"
			if versioned {
				name = tc.name + "/versioned"
			}
			t.Run(name, func(t *testing.T) {
				e := newUploadEmulator(t)
				ctx := context.Background()
				if versioned {
					_, err := e.s3.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(e.bucket),
						VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}})
					require.NoError(t, err)
				}
				bodyA, bodyB := "body stored at "+tc.a, "body stored at "+tc.b
				e.put2715(t, tc.a, bodyA)
				e.put2715(t, tc.b, bodyB)

				got, err := e.get2715(tc.a)
				assert.NoError(t, err, "GET %q", tc.a)
				assert.Equal(t, bodyA, got, "GET %q returns the body PUT to %q", tc.a, tc.b)
				got, err = e.get2715(tc.b)
				assert.NoError(t, err, "GET %q", tc.b)
				assert.Equal(t, bodyB, got, "GET %q", tc.b)

				_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(tc.b)})
				require.NoError(t, err, "DELETE %q", tc.b)
				got, err = e.get2715(tc.a)
				assert.NoError(t, err, "GET %q after a DELETE of %q", tc.a, tc.b)
				assert.Equal(t, bodyA, got, "GET %q after a DELETE of %q", tc.a, tc.b)
				_, err = e.get2715(tc.b)
				assert.True(t, manifest.IsNotFound(err), "GET %q after its DELETE: %v", tc.b, err)
			})
		}
	}
}

// put2715 stores body at key.
func (e *uploadEmulator) put2715(t *testing.T, key, body string) {
	t.Helper()
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader([]byte(body))})
	require.NoError(t, err, "PUT %q", key)
}

// get2715 returns the body a GET of key reads.
func (e *uploadEmulator) get2715(key string) (string, error) {
	out, err := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	if err != nil {
		return "", err
	}
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	return string(b), err
}
