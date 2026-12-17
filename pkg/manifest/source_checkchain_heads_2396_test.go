package manifest

import (
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// headsByKey is a storageFakeS3 that counts the HEADs of each key.
type headsByKey struct {
	*storageFakeS3
	mu sync.Mutex
	n  map[string]int
}

// HeadObject counts the HEAD of in's key, then makes it.
func (h *headsByKey) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	h.mu.Lock()
	h.n[aws.ToString(in.Key)]++
	h.mu.Unlock()
	return h.storageFakeS3.HeadObject(ctx, in, opts...)
}

// TestManifestStorageGuard_CheckChainHEADsAnObjectOnce pins #2396 item 2,
// its second half. sync's check of the chain (CheckChain) judges a
// plaintext version that names no data of its own against the data below
// it, which takes a HEAD of the older version's object (ownOf), and then,
// as that version names the object under the older version's root, judges
// the object again (checkForeign), with a second HEAD of it, on every sync.
// The guard now HEADs each object once.
func TestManifestStorageGuard_CheckChainHEADsAnObjectOnce(t *testing.T) {
	chain := []chainVersion{
		{id: "v2", manifest: sealedAt(sealedK1), foreign: []string{chunkOf("v1")}, claim: sealedK1.KMSKeyID},
		{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID},
	}
	f, c := buildChain(chain)
	h := &headsByKey{storageFakeS3: f, n: map[string]int{}}
	g := NewManifestStorageGuard(h, "b", "p", "v2").Chain(c)
	require.NoError(t, g.CheckChain(context.Background()))
	assert.Equal(t, 1, h.n[chunkOf("v1")], "HEADs of v1's object: %v", h.n)
}
