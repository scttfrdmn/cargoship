package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// aliasHeads is an S3 client whose HEAD of each key returns heads' answer.
type aliasHeads map[string]*s3.HeadObjectOutput

// GetObject reads nothing: the commands that read only manifests read none.
func (h aliasHeads) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return nil, errors.New("no GET expected")
}

// HeadObject returns the HEAD of in's key.
func (h aliasHeads) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if out, ok := h[aws.ToString(in.Key)]; ok {
		return out, nil
	}
	return nil, &s3types.NotFound{}
}

// staticVerdict is a guard's verdict: its refusal and notes.
type staticVerdict struct {
	err   error
	notes []string
}

func (v staticVerdict) Err() error      { return v.err }
func (v staticVerdict) Notes() []string { return v.notes }

// TestKeysRefusal_ARecordedAliasIsNoChangeOfKey pins #2421's review 5, nit
// 2. A plaintext version written before v0.44.0 that records an alias is
// refused by the key of the encrypted version below it, one key, and the
// refusal says so. But each command that prints a key refusal added its
// generic hint, "a change of key is trusted only with both keys ... with
// each key's ARN", which says the opposite, and may lead the user to
// resolve the alias and pass its ARN too. A refusal that is only of that
// kind gets a hint that defers to the refusal; one with another key
// refusal keeps the generic hint.
func TestKeysRefusal_ARecordedAliasIsNoChangeOfKey(t *testing.T) {
	const k = "arn:aws:kms:us-west-2:111122223333:key/mine"
	ctx := context.Background()
	pre44 := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	v1 := &manifest.Manifest{UploadID: "v1", Prefix: "p", Encryption: &manifest.EncryptionMetadata{DataKMSKeyID: k}}
	v2 := &manifest.Manifest{UploadID: "v2", Prefix: "p", PreviousManifestID: "v1",
		Encryption: &manifest.EncryptionMetadata{DataKMSKeyID: "alias/mine"}}
	srcs := map[string]manifest.ManifestSource{
		"v1": {Bucket: "b", Key: "p/uploads/v1/manifest.encrypted.json.gz", Encrypted: true, KeyID: k},
		"v2": {Bucket: "b", Key: "p/uploads/v2/manifest.json.gz"},
	}
	heads := aliasHeads{"p/uploads/v2/manifest.json.gz": {ServerSideEncryption: s3types.ServerSideEncryptionAwsKms,
		SSEKMSKeyId: aws.String("arn:aws:kms:us-west-2:111122223333:key/bucket-default"), LastModified: aws.Time(pre44)}}
	notes, alias := manifest.CheckListedManifestKeys(ctx, heads, []*manifest.Manifest{v2, v1}, srcs, nil)
	require.ErrorIs(t, alias, manifest.ErrManifestKeyNotTrusted)
	require.Contains(t, alias.Error(), "records its data under alias/mine", "the test tests nothing otherwise")
	changed := &manifest.ManifestKeyError{UploadID: "v3", Location: "s3://b/p/uploads/v3/manifest.encrypted.json.gz",
		Key: "arn:aws:kms:us-west-2:111122223333:key/two", Want: k, Parent: "v2", Sealed: true}

	for _, tc := range []struct {
		name    string
		err     error
		generic bool
	}{
		{name: "a recorded alias", err: alias},
		{name: "and a change of key", err: errors.Join(alias, changed), generic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w, shown, read bytes.Buffer
			printed := map[string]string{}
			printed["dvc export"] = keysRefusal(&w, "dvc export", notes, tc.err).Error()
			warnManifestKeys(&shown, notes, tc.err)
			printed["dataset list"] = shown.String()
			printed["restore"] = readRefusal(&read, staticVerdict{err: tc.err, notes: notes}, "restore", 0, "").Error()
			// As restore jobs download prints it (restore_jobs.go).
			printed["restore jobs download"] = fmt.Errorf("restore refused: %w; %s", tc.err,
				jobTrustHint(tc.err, &restore.Job{RefusedChunkKeys: []string{"p/a"}})).Error()
			for what, out := range printed {
				if tc.generic {
					assert.Contains(t, out, trustKeyHint, what)
					continue
				}
				assert.Contains(t, out, "pass --trust-manifest-key "+k, what+": the refusal's own way")
				assert.NotContains(t, out, "a change of key is trusted only with both keys", what)
				assert.NotContains(t, out, "each key's ARN", what)
				// Review 6, nit 3: the refusal says it, and the hint
				// after it doesn't again.
				assert.Equal(t, 1, strings.Count(strings.ToLower(out), "this is no change of key"), what+": "+out)
				assert.Contains(t, out, "the refusal names one key", what)
			}
		})
	}
}
