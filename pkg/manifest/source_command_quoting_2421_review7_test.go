package manifest

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// commandFlags are the flags a key refusal's commands give a value to.
var commandFlags = []string{"--trust-manifest-key", "--kms-key-id", "--sse-kms-key-id", "--key-id", "--key", "--bucket"}

// assertQuotedAfterFlags asserts that msg gives no flag one of raw as it is,
// and gives each of quoted in its shell-quoted form.
func assertQuotedAfterFlags(t *testing.T, msg string, raw []string, quoted ...string) {
	t.Helper()
	for _, flag := range commandFlags {
		for _, v := range raw {
			assert.NotContains(t, msg, flag+" "+v, "%s takes %q quoted", flag, v)
		}
	}
	for _, v := range quoted {
		assert.Contains(t, msg, shellarg.Quote(v))
	}
}

// TestManifestKeyError_QuotesTheValuesItsCommandsName pins #2421's review
// 7. The alias refusal's commands named the object to head-object, which a
// manifest names, and the alias, which a plaintext manifest records, as they
// are: a key with a space or an apostrophe broke the command a user pastes,
// and a manifest anyone who may write to the bucket stored could name one
// that runs what it likes in the user's shell. Each value a refusal's command
// gives a flag is now quoted for the shell (shellarg.Quote, as #2441 quotes
// cmd's), in the alias refusal and in each other way past a key refusal.
func TestManifestKeyError_QuotesTheValuesItsCommandsName(t *testing.T) {
	const (
		object = "p/uploads/v2/it's a chunk.tar.zst"
		k      = "arn:aws:kms:us-west-2:111122223333:key/it's one"
		k2     = "arn:aws:kms:us-west-2:111122223333:key/it's two"
		data   = "p/uploads/v1/a b.tar.zst"
	)
	pre44 := kmsManifestsSince.Add(-24 * time.Hour)
	now := plaintextOverEncryptedSince.Add(time.Hour)

	// The aliases a plaintext manifest may record: NamesOneKey takes
	// anything that names no one key for one.
	for _, alias := range []string{"alias/it's mine; touch pwned", "alias/$(id)"} {
		t.Run("the alias refusal, through the guard: "+alias, func(t *testing.T) {
			checkQuotedAliasRefusal(t, alias, object, k, pre44, now)
		})
	}

	sse := ObjectEncryption{Algorithm: "AES256"}
	for _, tc := range []struct {
		name   string
		err    *ManifestKeyError
		quoted []string
	}{
		{name: "data outside KMS", quoted: []string{k},
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Key: k, DataKey: data, Data: &sse}},
		{name: "a keyless incremental's change of key", quoted: []string{k, k2},
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Key: k, Want: k2, Over: "v2",
				Keyless: true}},
		{name: "a change of key between sealed versions", quoted: []string{k, k2},
			err: &ManifestKeyError{UploadID: "v2", Location: "s3://b/p/uploads/v2/m", Key: k, Want: k2, Parent: "v1",
				Sealed: true}},
		{name: "a recorded change of key", quoted: []string{k, k2},
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Key: k, Want: k2, Over: "v2",
				Recorded: true}},
		{name: "a change of key to a plaintext version's", quoted: []string{k, k2},
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Key: k, Want: k2, Over: "v2"}},
		{name: "one key", quoted: []string{k},
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Key: k, DataKey: data}},
		{name: "a writer, data S3 names no key for", quoted: []string{k2},
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Writer: k, Want: k2,
				DataKey: data, Over: "v2"}},
		{name: "a writer, a plaintext version's data", quoted: []string{k},
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Writer: k2, Key: k, Want: k2,
				DataKey: data, Over: "v2"}},
		{name: "a writer, a sealed version", quoted: []string{k},
			err: &ManifestKeyError{UploadID: "v1", Location: "s3://b/p/uploads/v1/m", Writer: k2, Key: k, Want: k2,
				Over: "v2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertQuotedAfterFlags(t, tc.err.Error(), []string{k, k2, data}, tc.quoted...)
		})
	}
}

// checkQuotedAliasRefusal is the alias refusal of the test above, for a v2
// that records alias and names object, over v1 sealed under k.
func checkQuotedAliasRefusal(t *testing.T, alias, object, k string, pre44, now time.Time) {
	t.Helper()
	f := &storageFakeS3{objects: map[string]storedObject{
		object:                                   {ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: k}, pre44},
		chunkOf("v1"):                            {ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: k}, now},
		UploadKey("p", "v2", ManifestFileNameGZ): {ObjectEncryption{Algorithm: "AES256"}, pre44},
		UploadKey("p", "v1", EncryptedManifestFileNameGZ): {ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: k}, now},
	}}
	v2 := &Manifest{UploadID: "v2", Prefix: "p", PreviousManifestID: "v1",
		Encryption: &EncryptionMetadata{DataKMSKeyID: alias}, Chunks: []ChunkEntry{{S3Key: object}}}
	v1 := &Manifest{UploadID: "v1", Prefix: "p", Encryption: &EncryptionMetadata{DataKMSKeyID: k},
		Chunks: []ChunkEntry{{S3Key: chunkOf("v1")}}}
	srcs := map[string]ManifestSource{
		"v2": {Bucket: "b", Key: UploadKey("p", "v2", ManifestFileNameGZ)},
		"v1": {Bucket: "b", Key: UploadKey("p", "v1", EncryptedManifestFileNameGZ), Encrypted: true, KeyID: k},
	}
	err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(NewReadChain("p", []*Manifest{v2, v1}, srcs)).
		CheckHead(context.Background())
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	msg := err.Error()
	require.Contains(t, msg, "records its data under "+alias, "the test tests nothing otherwise")
	assert.Contains(t, msg, "head-object --bucket b --key "+shellarg.Quote(object)+" --region REGION")
	assert.Contains(t, msg, "describe-key --key-id "+shellarg.Quote(alias)+" --region REGION")
	assert.Contains(t, msg, "--trust-manifest-key "+shellarg.Quote(k))
	assert.Contains(t, msg, "sync --force --kms-key-id "+shellarg.Quote(k)+" --encrypt-manifest")
	assertQuotedAfterFlags(t, msg, []string{object, alias, k}, object, alias, k)
	if runtime.GOOS != "windows" {
		assert.Contains(t, msg, `--key 'p/uploads/v2/it'\''s a chunk.tar.zst' --region REGION`)
		assert.Contains(t, msg, "--key-id '"+strings.ReplaceAll(alias, "'", `'\''`)+"' --region REGION")
	}
}
