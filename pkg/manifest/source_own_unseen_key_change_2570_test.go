package manifest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_AVersionJudgedByOlderDataSaysItsOwnWasntSeen pins
// #2570 (probe P4b of PR #2559's review round 3). A plaintext dataset whose
// data key changed between two syncs: v1's data and manifest are under Ka,
// v2's under Kds. With v2's own data not seen (missing, or S3 refusing its
// HEADs, as it does to a reader without s3:ListBucket), the guard judges v2's
// manifest by v1's data, under Ka, and refuses it. The refusal blamed the
// key: it said v2's manifest reads data under Ka but is stored under Kds, and
// nothing of v2's own data. It says now that v2's own data wasn't seen, and
// why, and to check that before trusting the manifest. It still fails closed:
// whether such a version is judged by the key its manifest records is #2570's
// design question, and isn't changed here. #2591 review: it says none of
// v2's own data under a KMS key was seen, as one object may have been seen
// outside KMS before a HEAD S3 refused (n1, U3); what to do when those
// objects really are missing (n2); and, under --trust-plaintext-manifest,
// that the manifest was trusted on request, not to check before trusting it
// (n3).
func TestManifestStorageGuard_AVersionJudgedByOlderDataSaysItsOwnWasntSeen(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v1 := chainVersion{id: "v1", manifest: sealedAt(ka), data: sealedData(ka), claim: ka.KMSKeyID}
	// v2 names its own chunk, which isn't stored, and v1's.
	v2 := chainVersion{id: "v2", manifest: sealedAt(kds), foreign: []string{chunkOf("v2"), chunkOf("v1")},
		claim: kds.KMSKeyID}
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	const unseen = "none of upload v2's own data under a KMS key was seen ("
	second := UploadKey("p", "v2", "shard-0/chunk-1.tar.zst")
	for _, tc := range []struct {
		name    string
		head    error  // the HEAD of v2's chunk fails so; nil when it isn't there
		outside bool   // v2's chunk is stored outside KMS, and the HEAD of its second fails so
		why     string // what the refusal says of why
	}{
		{name: "its own data missing",
			why: "none of its data objects looked for is there, the first s3://b/" + chunkOf("v2")},
		{name: "S3 refusing its HEADs", head: forbidden,
			why: "S3 answers 403 for an object the caller may not read (no s3:GetObject on it), and for a missing one " +
				"to a caller without s3:ListBucket"},
		{name: "one seen outside KMS, then S3 refusing a HEAD", head: forbidden, outside: true,
			why: "HEAD s3://b/" + second},
	} {
		build := func() (*storageFakeS3, *ReadChain) {
			chain := v2
			if tc.outside {
				chain.foreign = []string{chunkOf("v2"), second, chunkOf("v1")}
				chain.extra = map[string]storedObject{chunkOf("v2"): {ObjectEncryption{Algorithm: "AES256"}, sealedNow}}
			}
			f, c := buildChain([]chainVersion{chain, v1})
			switch {
			case tc.outside:
				f.headErr = map[string]error{second: tc.head}
			case tc.head != nil:
				f.headErr = map[string]error{chunkOf("v2"): tc.head}
			}
			return f, c
		}
		assertSaysUnseen := func(t *testing.T, err error) {
			t.Helper()
			require.Error(t, err, "it still fails closed")
			assert.ErrorIs(t, err, ErrManifestDowngrade)
			var ue *UnauthenticatedManifestError
			require.True(t, errors.As(err, &ue), "%v", err)
			assert.Equal(t, "v2", ue.UploadID)
			assert.Equal(t, "v1", ue.DataUploadID)
			assert.Contains(t, err.Error(), unseen, "the refusal says v2's own data wasn't seen")
			assert.Contains(t, err.Error(), tc.why, "and why")
			assert.Contains(t, err.Error(), "check that upload v2's data objects are there")
			assert.NotContains(t, err.Error(), "upload v2's own data wasn't seen", "n1: one may have been seen")
			// n2: and what to do when they really are missing.
			assert.Contains(t, err.Error(), "If they are missing, store them again, under "+kds.KMSKeyID+
				", the KMS key its manifest records, or write a full version")
			assert.Contains(t, err.Error(), "treat the dataset as tampered with")
		}
		t.Run(tc.name+", plain verify", func(t *testing.T) {
			f, c := build()
			assertSaysUnseen(t, NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).CheckHead(context.Background()))
		})
		t.Run(tc.name+", a read of v1's data through v2", func(t *testing.T) {
			f, c := build()
			g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).FailReads()
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
				Key: aws.String(chunkOf("v1"))})
			assertSaysUnseen(t, err)
		})
		t.Run(tc.name+", --trust-plaintext-manifest", func(t *testing.T) {
			f, c := build()
			g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).Trust(true).FailReads()
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
				Key: aws.String(chunkOf("v1"))})
			require.NoError(t, err)
			notes := strings.Join(g.Notes(), "\n")
			assert.Contains(t, notes, unseen, "the note says it too")
			// n3: it was trusted, so the note doesn't say to check before.
			assert.NotContains(t, notes, "before you trust the manifest")
			assert.Contains(t, notes, "You trusted the manifest on request: check that upload v2's data objects are "+
				"there")
		})
	}
	t.Run("its own data seen under Kds reads, as before", func(t *testing.T) {
		seen := v2
		seen.data = sealedData(kds)
		f, c := buildChain([]chainVersion{seen, v1})
		require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).CheckHead(context.Background()))
	})
	t.Run("a version that reads another's data, its own seen outside KMS, says nothing unseen", func(t *testing.T) {
		outside := v2
		outside.data = &storedObject{ObjectEncryption{Algorithm: "AES256"}, sealedNow}
		outside.foreign = []string{chunkOf("v1")}
		f, c := buildChain([]chainVersion{outside, v1})
		err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).CheckHead(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), unseen)
	})
}
