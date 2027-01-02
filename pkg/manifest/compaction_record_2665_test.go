package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNoteCompactionBackup pins the review of #2665, round 4, finding 2: a
// compacted manifest records nothing that says it was compacted but its
// merged entries' keys, so a compaction whose merged entries are all in a
// layout EntryOwners doesn't recognize is told by the backup dataset prune
// keeps beside it. With one, those entries are no upload's it can tell.
func TestNoteCompactionBackup(t *testing.T) {
	legacyUpload := func() *Manifest {
		m := chunkedVersion("v2", "", 2, "/s/a", "/s/b")
		unattributedKeys(m, "v2")
		return m
	}
	const bak = "p/uploads/v2/manifest.json.gz" + CompactionBackupSuffix
	ownsLegacy := func(t *testing.T, m *Manifest) bool {
		t.Helper()
		owners := NewEntryOwners(m)
		var own, other int
		for _, c := range m.Chunks {
			if !strings.HasPrefix(c.S3Key, "legacy/") {
				continue
			}
			if owners.Own(c.S3Key) {
				own++
			} else {
				other++
			}
		}
		require.Positive(t, own+other, "the test needs a chunk in a layout EntryOwners doesn't recognize")
		require.True(t, own == 0 || other == 0, "one answer for every such chunk")
		return own > 0
	}

	t.Run("its backup: taken for one that may list another upload's entries", func(t *testing.T) {
		s := newCheckStore()
		s.put(bak, []byte("{}"), time.Now())
		m := legacyUpload()
		require.True(t, ownsLegacy(t, m))
		key, err := NoteCompactionBackup(context.Background(), s, m, "b", "p")
		require.NoError(t, err)
		assert.Equal(t, bak, key)
		assert.False(t, ownsLegacy(t, m))
		n, _ := UnattributedEntries(m)
		assert.Equal(t, 4, n, "two chunks and two files")
	})

	// The review of #2665, round 6, finding 1: prune's advice said to delete
	// the backup, so since v0.55.0 a compaction records itself, and needs no
	// backup to be told.
	t.Run("it records its compaction: no backup needed, and nothing read", func(t *testing.T) {
		s := newCheckStore()
		m := legacyUpload()
		m.Compaction = &CompactionRecord{CompactedAt: time.Now().UTC(), CargoshipVersion: "0.55.0"}
		data, err := m.ToJSON()
		require.NoError(t, err)
		m, err = FromJSON(data)
		require.NoError(t, err)
		require.NotNil(t, m.Compaction, "it survives a write and a read")
		assert.False(t, ownsLegacy(t, m))
		key, err := NoteCompactionBackup(context.Background(), s, m, "b", "p")
		require.NoError(t, err)
		assert.Empty(t, key)
		assert.Empty(t, s.heads, "nothing is read")
		assert.False(t, ownsLegacy(t, m))
		n, _ := UnattributedEntries(m)
		assert.Equal(t, 4, n, "two chunks and two files")
	})

	t.Run("no backup: wholly its own", func(t *testing.T) {
		s := newCheckStore()
		m := legacyUpload()
		key, err := NoteCompactionBackup(context.Background(), s, m, "b", "p")
		require.NoError(t, err)
		assert.Empty(t, key)
		assert.True(t, ownsLegacy(t, m))
		assert.Contains(t, s.heads, bak, "it looked")
	})

	// The review of #2665, round 5: S3 answers a HEAD of a missing key with
	// 403 to a caller without s3:ListBucket, so the error names it, for the
	// caller to tell a missing backup from a denied one.
	t.Run("a HEAD denied: an error, and not taken for gone", func(t *testing.T) {
		s := newCheckStore()
		s.failHead[bak] = &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		m := legacyUpload()
		_, err := NoteCompactionBackup(context.Background(), s, m, "b", "p")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "couldn't tell whether dataset prune compacted upload v2")
		assert.Contains(t, err.Error(), "the HEAD of its compaction backup s3://b/"+bak+" failed")
		assert.Contains(t, err.Error(), "AccessDenied")
		assert.Contains(t, err.Error(), "s3:ListBucket")
		assert.True(t, ownsLegacy(t, m), "not taken for compacted: m is left as it was read")
	})

	for _, tc := range []struct {
		name string
		m    *Manifest
	}{
		{"every key names its upload", chunkedVersion("v2", "", 2, "/s/a", "/s/b")},
		{"an incremental version", func() *Manifest {
			m := chunkedVersion("v2", "v1", 2, "/s/a")
			unattributedKeys(m, "v2")
			return m
		}()},
		{"a direct upload", &Manifest{Version: ManifestVersion, UploadID: "v2", Bucket: "b", Prefix: "p",
			Files: []FileEntry{{Path: "/s/notes.txt", Size: 1, S3Key: "p/notes.txt"}}}},
	} {
		t.Run(tc.name+": nothing to look for", func(t *testing.T) {
			s := newCheckStore()
			s.put(bak, []byte("{}"), time.Now())
			key, err := NoteCompactionBackup(context.Background(), s, tc.m, "b", "p")
			require.NoError(t, err)
			assert.Empty(t, key)
			assert.Empty(t, s.heads, "nothing is read")
		})
	}
}

// checkStore is an in-memory bucket of the objects NoteCompactionBackup
// HEADs: objects by key, with when each was stored, and the HEADs made.
type checkStore struct {
	objects  map[string][]byte
	modified map[string]time.Time
	failHead map[string]error // by key: what a HEAD of it returns
	heads    []string
}

func newCheckStore() *checkStore {
	return &checkStore{objects: map[string][]byte{}, modified: map[string]time.Time{}, failHead: map[string]error{}}
}

func (s *checkStore) put(key string, body []byte, at time.Time) {
	s.objects[key], s.modified[key] = body, at
}

func (s *checkStore) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	key := aws.ToString(in.Key)
	s.heads = append(s.heads, key)
	if err := s.failHead[key]; err != nil {
		return nil, err
	}
	body, ok := s.objects[key]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "The specified key does not exist."}
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(int64(len(body))), LastModified: aws.Time(s.modified[key])}, nil
}
