package manifestcache

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRewrites_ListedRoundTrips: the S3 time a record keeps of each version
// (#1847 review round 2) reads back as saved, in UTC, and a record without
// one, as a build before it wrote, reads back with none.
func TestRewrites_ListedRoundTrips(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	listed := time.Date(2026, 12, 7, 9, 30, 15, 0, time.FixedZone("PST", -8*3600))
	require.NoError(t, s.SaveRewrites(k, []Rewrite{
		{UploadID: "v1", At: time.Now(), Objects: []string{"p/uploads/v1/a"}, Listed: listed},
		{UploadID: "v2", At: time.Now(), Objects: []string{"p/uploads/v2/a"}},
	}))
	rs, err := s.LoadRewrites(k)
	require.NoError(t, err)
	require.Len(t, rs, 2)
	assert.True(t, rs[0].Listed.Equal(listed))
	assert.Equal(t, time.UTC, rs[0].Listed.Location())
	assert.True(t, rs[1].Listed.IsZero(), "a version recorded without a time has none")

	data, err := os.ReadFile(s.RewritesPath(k))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), `"listed"`), "a zero time isn't written")
	assert.Contains(t, string(data), `"listed":"2026-12-07T17:30:15Z"`)
}
