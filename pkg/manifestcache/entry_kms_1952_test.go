package manifestcache

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSave_KMS pins #1952 review G3: an entry records whether S3 reported
// SSE-KMS on the writes that stored its version, as WithKMS says, a Refresh
// keeps it, and the next Save records what it is given, not what the entry
// before it recorded.
func TestSave_KMS(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	m := testManifest()
	require.NoError(t, s.Save(k, m, "test", WithKMS(true)))
	_, rec, err := s.LoadExpired(k)
	require.NoError(t, err)
	assert.True(t, rec.KMS)

	require.NoError(t, s.Refresh(k, m.UploadID, []string{m.UploadID}, nil))
	_, rec, err = s.LoadRecorded(k, 0)
	require.NoError(t, err)
	assert.True(t, rec.KMS, "a refresh keeps it")

	require.NoError(t, s.Save(k, m, "test"))
	_, rec, err = s.LoadExpired(k)
	require.NoError(t, err)
	assert.False(t, rec.KMS)
}

// TestSave_KeepCachedAt pins #1952 review's nit on #1757: an entry saved
// with KeepCachedAt over one that had expired has expired too, and one saved
// over none is cached now.
func TestSave_KeepCachedAt(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	old := time.Now().Add(-DefaultMaxAge - time.Hour).UTC()
	writeRawEntry(t, s, k, func(e *Entry) { e.CachedAt = old })

	next := *testManifest()
	next.UploadID, next.PreviousManifestID = "20261002-120000-abcd1234", testManifest().UploadID
	next.Files = append(next.Files, manifest.FileEntry{Path: "/share/data/c.txt", Size: 3})
	require.NoError(t, s.Save(k, &next, "test", KeepCachedAt()))
	_, err := s.Load(k, 0)
	require.ErrorIs(t, err, ErrExpired, "saved over an expired entry, it has expired too")
	got, _, err := s.LoadExpired(k)
	require.NoError(t, err)
	assert.Equal(t, next.UploadID, got.UploadID)
	e, err := s.entry(k)
	require.NoError(t, err)
	assert.True(t, e.CachedAt.Equal(old))

	fresh := newTestStore(t)
	require.NoError(t, fresh.Save(k, testManifest(), "test", KeepCachedAt()))
	_, err = fresh.Load(k, 0)
	assert.NoError(t, err, "with no entry before it, it is cached now")
}
