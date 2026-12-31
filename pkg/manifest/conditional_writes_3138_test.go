package manifest

import (
	"context"
	"crypto/md5" //nolint:gosec // the ETag S3 gives a one-PUT object, as a store would
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noConditionalStore is an S3-compatible store that doesn't implement
// conditional writes: it answers 501 NotImplemented to any request with
// If-Match or If-None-Match, and stores and serves every other PUT and GET.
type noConditionalStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	refused int // conditional requests answered 501
	stored  int // PUTs stored
}

func (s *noConditionalStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "" {
		s.refused++
		writeS3Error(w, http.StatusNotImplemented, "NotImplemented")
		return
	}
	switch r.Method {
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		s.objects[r.URL.Path] = body
		s.stored++
		w.Header().Set("ETag", etagOf(body))
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		body, ok := s.objects[r.URL.Path]
		if !ok {
			writeS3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", etagOf(body))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(body)
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func etagOf(body []byte) string {
	sum := md5.Sum(body) //nolint:gosec // nosemgrep: go.lang.security.audit.crypto.use_of_weak_crypto.use-of-md5 -- a test store's ETag
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// object is what the store holds at key, under bucket b.
func (s *noConditionalStore) object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, ok := s.objects["/b/"+key]
	return body, ok
}

// hostAt is the Hostname of the manifest the store holds at key.
func (s *noConditionalStore) hostAt(t *testing.T, key string) string {
	t.Helper()
	m, err := FromJSONCompressed(mustObject(t, s, key))
	require.NoError(t, err)
	return m.Hostname
}

func mustObject(t *testing.T, s *noConditionalStore, key string) []byte {
	t.Helper()
	body, ok := s.object(key)
	require.True(t, ok, "an object is stored at %s", key)
	return body
}

// conditionalWritesUnsupportedText is what the error of a conditional write
// such a store refuses says (#3138).
const conditionalWritesUnsupportedText = "this S3-compatible store doesn't support conditional writes " +
	"(If-None-Match / If-Match), which CargoShip requires so that two writers can't silently overwrite a manifest"

// TestConditionalWrites_FailClosedOnAStoreWithout pins #3138. A CreateOnly
// or IfUnchanged manifest write that a store answered NotImplemented was sent
// again as a plain PutObject, so two rewriters from one read both stored
// theirs, the last one winning, and a CreateOnly write replaced the manifest
// at its key. Each now fails, naming the store's missing feature, and
// nothing is sent again or stored.
func TestConditionalWrites_FailClosedOnAStoreWithout(t *testing.T) {
	ctx := context.Background()
	const id = "20261230-0123456789abcdef"
	key := UploadKey("p", id, ManifestFileNameGZ)
	newManifest := func(host string) *Manifest {
		return &Manifest{UploadID: id, Bucket: "b", Prefix: "p", Version: "2.0", Hostname: host}
	}
	failsClosed := func(t *testing.T, store *noConditionalStore, err error) {
		t.Helper()
		if !assert.Error(t, err, "the write is refused") {
			return
		}
		assert.True(t, errors.Is(err, ErrConditionalWritesUnsupported), "%v", err)
		assert.Contains(t, err.Error(), conditionalWritesUnsupportedText)
		assert.Contains(t, err.Error(), "s3://b/"+key)
		assert.False(t, errors.Is(err, ErrManifestExists) || errors.Is(err, ErrManifestChanged), "%v", err)
		store.mu.Lock()
		defer store.mu.Unlock()
		assert.Equal(t, 1, store.refused, "the conditional write is sent once")
	}

	t.Run("CreateOnly at a free key", func(t *testing.T) {
		store := &noConditionalStore{objects: map[string][]byte{}}
		var sent SentObject
		err := newManifest("a").UploadToS3(ctx, storeClient(t, store), true, CreateOnly(), RecordSent(&sent))
		failsClosed(t, store, err)
		_, ok := store.object(key)
		assert.False(t, ok, "nothing is stored")
		_, ok = sent.Stamp()
		assert.False(t, ok, "a write that failed stored nothing")
	})

	t.Run("CreateOnly over another upload's manifest", func(t *testing.T) {
		store := &noConditionalStore{objects: map[string][]byte{}}
		client := storeClient(t, store)
		require.NoError(t, newManifest("winner").UploadToS3(ctx, client, true))
		err := newManifest("loser").UploadToS3(ctx, client, true, CreateOnly())
		failsClosed(t, store, err)
		assert.Equal(t, "winner", store.hostAt(t, key), "the manifest at the key is the winner's")
	})

	t.Run("IfUnchanged, two rewriters from one read", func(t *testing.T) {
		store := &noConditionalStore{objects: map[string][]byte{}}
		client := storeClient(t, store)
		require.NoError(t, newManifest("original").UploadToS3(ctx, client, true))
		read, src, err := DownloadFromS3WithOptions(ctx, client, nil, "b", "p", id, DownloadOptions{ETag: true})
		require.NoError(t, err)
		require.Equal(t, key, src.Key)
		require.NotEmpty(t, src.ETag, "the read has an ETag, so the write is conditional (If-Match)")

		read.Hostname = "first-rewriter"
		failsClosed(t, store, read.UploadToS3(ctx, client, true, IfUnchanged(src)))
		read.Hostname = "second-rewriter"
		err = read.UploadToS3(ctx, client, true, IfUnchanged(src))
		assert.True(t, errors.Is(err, ErrConditionalWritesUnsupported), "%v", err)
		assert.Equal(t, "original", store.hostAt(t, key), "neither rewrite is stored, so neither replaces the other")
	})

	t.Run("IfUnchanged of a manifest read at a later key", func(t *testing.T) {
		store := &noConditionalStore{objects: map[string][]byte{}}
		// A read that tried key first, found nothing, and read the
		// uncompressed manifest: the write is If-None-Match at key.
		src := ManifestSource{Bucket: "b", Key: UploadKey("p", id, ManifestFileName), ETag: `"cargoship-test"`}
		err := newManifest("rewriter").UploadToS3(ctx, storeClient(t, store), true, IfUnchanged(src))
		failsClosed(t, store, err)
		_, ok := store.object(key)
		assert.False(t, ok, "nothing is stored")
	})

	t.Run("StoreNotBefore", func(t *testing.T) {
		store := &noConditionalStore{objects: map[string][]byte{}}
		client := storeClient(t, store)
		require.NoError(t, newManifest("original").UploadToS3(ctx, client, true))
		_, src, err := DownloadFromS3WithOptions(ctx, client, nil, "b", "p", id, DownloadOptions{ETag: true})
		require.NoError(t, err)
		store.mu.Lock()
		puts := store.stored
		store.mu.Unlock()
		_, err = StoreNotBefore(ctx, client, "b", "p", id, src, time.Now(), IfUnchanged(src))
		failsClosed(t, store, err)
		got, err := FromJSONCompressed(mustObject(t, store, key))
		require.NoError(t, err)
		assert.True(t, got.NotBefore.IsZero(), "the stamp isn't stored")
		store.mu.Lock()
		defer store.mu.Unlock()
		assert.Equal(t, puts, store.stored, "no plain PUT followed the refused one")
	})
}

// TestConditionalWrites_TheErrorSaysWhatTheStoreLacks pins the wording a
// user reads, start to end, for a CreateOnly write such a store refuses.
func TestConditionalWrites_TheErrorSaysWhatTheStoreLacks(t *testing.T) {
	store := &noConditionalStore{objects: map[string][]byte{}}
	m := &Manifest{UploadID: "20261230-0123456789abcdef", Bucket: "b", Prefix: "p", Version: "2.0"}
	err := m.UploadToS3(context.Background(), storeClient(t, store), true, CreateOnly())
	require.Error(t, err)
	msg := err.Error()
	i := strings.Index(msg, conditionalWritesUnsupportedText)
	require.GreaterOrEqual(t, i, 0, msg)
	assert.Contains(t, msg[i:], "NotImplemented", "the store's own answer is kept")
	assert.Contains(t, msg[i:], "the store refused the conditional write of s3://b/")
	// The #3146 review, round 2: an earlier attempt, whose answer was lost,
	// may have stored the write, so the error doesn't say nothing was.
	assert.NotContains(t, msg, "nothing was stored")
}
