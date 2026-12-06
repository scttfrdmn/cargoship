package cmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSyncParent_CheckData: a parent is missing data when an object its own
// entries name is at none of the keys a read finds it at, of those its
// listing covers (#1638).
func TestSyncParent_CheckData(t *testing.T) {
	const (
		parent   = "20261206-00000000000000b2"
		ancestor = "20261206-00000000000000a1"
	)
	own := "uploads/" + parent + "/"
	rebalanced := own + "shard-1/chunk-rebalance-3.tar.zst"
	tests := []struct {
		name, bucket, prefix string
		files                []string // S3Keys, one file each
		listed               []string
		lost                 []string // nil: no error
		named                int
	}{
		{name: "every object listed", bucket: "b", prefix: "p",
			files:  []string{own + "files/a.txt", own + "files/b.txt"},
			listed: []string{"p/" + own + "files/a.txt", "p/" + own + "files/b.txt"}},
		{name: "one object gone", bucket: "b", prefix: "p",
			files:  []string{own + "files/a.txt", own + "files/b.txt"},
			listed: []string{"p/" + own + "files/a.txt"},
			lost:   []string{"p/" + own + "files/b.txt"}, named: 2},
		{name: "every object gone, a chunk named twice", bucket: "b", prefix: "p",
			files: []string{own + "shard-0/chunk-0.tar.zst", own + "shard-0/chunk-0.tar.zst", own + "files/c.txt"},
			lost:  []string{"p/" + own + "files/c.txt", "p/" + own + "shard-0/chunk-0.tar.zst"}, named: 2},
		{name: "stored at its pre-#1012 key", bucket: "b", prefix: "p",
			files:  []string{own + "shard-0/chunk-0.tar.zst"},
			listed: []string{"p//" + own + "shard-0/chunk-0.tar.zst"}},
		{name: "an ancestor's object isn't the parent's to check", bucket: "b", prefix: "p",
			files:  []string{"uploads/" + ancestor + "/files/a.txt", own + "files/b.txt"},
			listed: []string{"p/" + own + "files/b.txt"}},
		{name: "at the bucket root", bucket: "b",
			files: []string{own + "files/a.txt"},
			lost:  []string{own + "files/a.txt"}, named: 1},
		// Its prior key (#1637) is outside the parent's roots, so not listed:
		// the chunk may be there.
		{name: "an alternate the listing doesn't cover", bucket: "uploads", prefix: "p",
			files: []string{rebalanced}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: parent, Bucket: tt.bucket, Prefix: tt.prefix}
			for _, k := range tt.files {
				m.Files = append(m.Files, manifest.FileEntry{Path: k, S3Key: k})
				if strings.Contains(k, "/shard-") {
					m.Chunks = append(m.Chunks, manifest.ChunkEntry{S3Key: k})
				}
			}
			p := &syncParent{bucket: tt.bucket, prefix: tt.prefix, uploadID: parent, objects: map[string]string{}}
			for _, k := range tt.listed {
				p.objects[k] = `"etag"`
			}
			err := p.checkData(m)
			if tt.lost == nil {
				assert.NoError(t, err)
				return
			}
			var lost *parentDataLostError
			require.True(t, errors.As(err, &lost), "%v", err)
			assert.Equal(t, tt.lost, lost.lost)
			assert.Equal(t, tt.named, lost.named)
			assert.Contains(t, err.Error(), "cargoship delete s3://"+tt.bucket+"/"+manifest.UploadsPrefix(tt.prefix)+parent+"`")
			assert.Contains(t, lost.cacheWarning(), "full version")
		})
	}
}
