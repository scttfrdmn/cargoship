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
// design question, and isn't changed here.
func TestManifestStorageGuard_AVersionJudgedByOlderDataSaysItsOwnWasntSeen(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v1 := chainVersion{id: "v1", manifest: sealedAt(ka), data: sealedData(ka), claim: ka.KMSKeyID}
	// v2 names its own chunk, which isn't stored, and v1's.
	v2 := chainVersion{id: "v2", manifest: sealedAt(kds), foreign: []string{chunkOf("v2"), chunkOf("v1")},
		claim: kds.KMSKeyID}
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	const unseen = "upload v2's own data wasn't seen ("
	for _, tc := range []struct {
		name string
		head error  // the HEAD of v2's chunk fails so; nil when it isn't there
		why  string // what the refusal says of why
	}{
		{name: "its own data missing",
			why: "none of its data objects looked for is there, the first s3://b/" + chunkOf("v2")},
		{name: "S3 refusing its HEADs", head: forbidden,
			why: "S3 answers 403 for an object the caller may not read (no s3:GetObject on it), and for a missing one " +
				"to a caller without s3:ListBucket"},
	} {
		build := func() (*storageFakeS3, *ReadChain) {
			f, c := buildChain([]chainVersion{v2, v1})
			if tc.head != nil {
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
			assert.Contains(t, strings.Join(g.Notes(), "\n"), unseen, "the note says it too")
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
