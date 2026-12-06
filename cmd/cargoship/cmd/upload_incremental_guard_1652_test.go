package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRefuseIncrementalDowngrade pins #1652's rule for the encryption of the
// version an `upload --incremental` writes: no weaker than its
// --prev-manifest's, as sync's (#990). Another key is a rotation.
func TestRefuseIncrementalDowngrade(t *testing.T) {
	const key, other = "arn:aws:kms:us-east-1:123456789012:key/a", "arn:aws:kms:us-east-1:123456789012:key/b"
	tests := []struct {
		name            string
		enc             *manifest.EncryptionMetadata
		kmsKeyID        string
		encryptManifest bool
		want            string // "" = allowed
	}{
		{"an unencrypted parent", nil, "", false, ""},
		{"encryption added", nil, key, true, ""},
		{"the same key", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}, key, false, ""},
		{"another key", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}, other, false, ""},
		{"the key dropped", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key}, "", false, "--kms-key-id"},
		{"the manifest encryption kept", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key, ManifestEncrypted: true}, key, true, ""},
		{"the manifest encryption dropped", &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key, ManifestEncrypted: true}, key, false, "--encrypt-manifest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prev := &manifest.Manifest{UploadID: "20261205-parent", Encryption: tt.enc}
			err := refuseIncrementalDowngrade(prev, tt.kmsKeyID, tt.encryptManifest, incrementalWay{})
			if tt.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.ErrorContains(t, err, tt.want)
			assert.ErrorContains(t, err, "upload 20261205-parent")
			assert.ErrorContains(t, err, "without --incremental")
			assertResumedWay(t, refuseIncrementalDowngrade(prev, tt.kmsKeyID, tt.encryptManifest, resumedWay), tt.want)
		})
	}
}

// resumedWay is the incrementalWay of a resumed upload.
var resumedWay = incrementalWay{resumed: "20261206-resumed"}

// assertResumedWay checks that err, a refusal of an upload resuming
// resumedWay's, names --force-restart as the way past it, and neither pass,
// a flag the resume keeps as the upload started, nor uploading without
// --incremental, which it refuses (#1652 review round 3).
func assertResumedWay(t *testing.T, err error, pass string) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorContains(t, err, "--force-restart")
	assert.ErrorContains(t, err, "upload 20261206-resumed")
	assert.NotContains(t, err.Error(), "pass "+pass)
	assert.NotContains(t, err.Error(), "upload without --incremental")
}

// TestRefuseHeadDowngrade pins the #1652 review's rule for the HEAD a new
// version follows: no weaker than it either. --prev-manifest's own version
// is refuseIncrementalDowngrade's, so it is skipped here.
func TestRefuseHeadDowngrade(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:123456789012:key/a"
	plain := &manifest.Manifest{UploadID: "u1", VersionOrdinal: 1}
	encrypted := &manifest.Manifest{UploadID: "u2", VersionOrdinal: 2,
		Encryption: &manifest.EncryptionMetadata{Enabled: true, DataKMSKeyID: key, ManifestEncrypted: true}}
	way := incrementalWay{}
	assert.NoError(t, refuseHeadDowngrade(nil, "u1", "", false, way))
	assert.NoError(t, refuseHeadDowngrade([]*manifest.Manifest{plain}, "u0", "", false, way))
	assert.NoError(t, refuseHeadDowngrade([]*manifest.Manifest{encrypted}, "u2", "", false, way), "--prev-manifest's is judged elsewhere")
	assert.NoError(t, refuseHeadDowngrade([]*manifest.Manifest{encrypted}, "u1", key, true, way))
	err := refuseHeadDowngrade([]*manifest.Manifest{plain, encrypted}, "u1", key, false, way)
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.ErrorContains(t, err, "version 2 of this dataset (upload u2)")
	assert.ErrorContains(t, err, "--encrypt-manifest")
	assert.ErrorContains(t, err, "without --incremental")
	assertResumedWay(t, refuseHeadDowngrade([]*manifest.Manifest{plain, encrypted}, "u1", key, false, resumedWay), "--encrypt-manifest")
}

// headsOnly is a manifest.S3ObjectReader whose HEADs head answers, by key,
// and which does no GET.
type headsOnly func(key string) (*s3.HeadObjectOutput, error)

func (h headsOnly) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, errors.New("cargoship-test: no GET")
}

func (h headsOnly) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return h(aws.ToString(in.Key))
}

// storedAs answers a HEAD of the one manifest name given with out, and of any
// other key with 404; with failing, every HEAD fails with it.
func storedAs(name string, out *s3.HeadObjectOutput, failing error) headsOnly {
	return func(key string) (*s3.HeadObjectOutput, error) {
		switch {
		case failing != nil:
			return nil, failing
		case name != "" && strings.HasSuffix(key, "/"+name):
			return out, nil
		}
		return nil, &smithy.GenericAPIError{Code: "NotFound", Message: "cargoship-test 404"}
	}
}

// TestRefuseUnreadHeadDowngrade pins the #1652 review's third finding: a
// manifest under the destination that can't be read may be the HEAD a new
// version follows, so the new version is held to the encryption it is stored
// with, as HEADs show it, and to the strongest when they can't.
func TestRefuseUnreadHeadDowngrade(t *testing.T) {
	const key = "arn:aws:kms:us-east-1:123456789012:key/a"
	unread := []manifest.UnreadableManifest{{UploadID: "u9", Err: errors.New("cargoship-test can't decrypt")}}
	underKMS := &s3.HeadObjectOutput{ServerSideEncryption: types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(key)}
	tests := []struct {
		name            string
		c               headsOnly
		kmsKeyID        string
		encryptManifest bool
		want            string // "" = allowed
	}{
		{"an encrypted manifest, weaker", storedAs(manifest.EncryptedManifestFileNameGZ, &s3.HeadObjectOutput{}, nil), key, false,
			"--kms-key-id and --encrypt-manifest"},
		{"an encrypted manifest, as strong", storedAs(manifest.EncryptedManifestFileNameGZ, &s3.HeadObjectOutput{}, nil), key, true, ""},
		{"a plaintext one under a KMS key, without one", storedAs(manifest.ManifestFileNameGZ, underKMS, nil), "", false, "pass --kms-key-id to"},
		{"a plaintext one under a KMS key, with one", storedAs(manifest.ManifestFileNameGZ, underKMS, nil), key, false, ""},
		{"a plaintext one under neither", storedAs(manifest.ManifestFileNameGZ, &s3.HeadObjectOutput{}, nil), "", false, ""},
		{"deleted since it was listed", storedAs("", nil, nil), "", false, ""},
		{"HEADs that fail", storedAs("", nil, &smithy.GenericAPIError{Code: "InternalError", Message: "cargoship-test 500"}), key, false,
			"can't be shown not to have an encrypted manifest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := refuseUnreadHeadDowngrade(context.Background(), tt.c, "b", "p", unread, tt.kmsKeyID, tt.encryptManifest, incrementalWay{})
			if tt.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err))
			assert.ErrorContains(t, err, "upload u9")
			assert.ErrorContains(t, err, "cargoship-test can't decrypt")
			assert.ErrorContains(t, err, tt.want)
			assert.ErrorContains(t, err, "without --incremental")
			assertResumedWay(t, refuseUnreadHeadDowngrade(context.Background(), tt.c, "b", "p", unread, tt.kmsKeyID,
				tt.encryptManifest, resumedWay), "--kms-key-id")
		})
	}
}

// TestNoManifestThere pins the shape of manifest.LocateManifest's errors
// that locateManifest and unreadEncryption tell apart (#1652 review): its
// "has no manifest" when every HEAD found nothing, which wraps nothing, and a
// HEAD's failure, which wraps it.
func TestNoManifestThere(t *testing.T) {
	ctx := context.Background()
	_, err := manifest.LocateManifest(ctx, storedAs("", nil, nil), "b", "p", "u1", true)
	require.Error(t, err)
	assert.True(t, noManifestThere(err), "%v", err)

	_, err = manifest.LocateManifest(ctx, storedAs("", nil, &smithy.GenericAPIError{Code: "InternalError", Message: "cargoship-test 500"}),
		"b", "p", "u1", true)
	require.Error(t, err)
	assert.False(t, noManifestThere(err), "%v", err)
	assert.False(t, noManifestThere(nil))
}

// TestUpload_TrustPlaintextManifestNeedsIncremental pins #1652's flag to the
// one thing it shapes, as #1464 does for the others: without --incremental
// nothing is built on, so nothing is judged.
func TestUpload_TrustPlaintextManifestNeedsIncremental(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))
	configHome(t, "") // a fake S3 endpoint, so nothing reaches AWS
	out, err := runRootAll(t, "upload", src, "s3://b/p", "--ignore-budget", "--trust-plaintext-manifest")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "--trust-plaintext-manifest applies only with --incremental")
}
