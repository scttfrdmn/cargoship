package cmd

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestNewListResult covers the `list --json` document (#1300) without the
// emulator: totals are the upload's, files are only the listed ones, and an
// incomplete upload has no completed_at.
func TestNewListResult(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	m := &manifest.Manifest{UploadID: "20261201-a1b2c3d4", CreatedAt: created,
		TotalFiles: 3, TotalBytes: 300, TotalChunks: 2, ShardCount: 4}
	files := []manifest.FileEntry{{Path: "/src/a.log", Size: 100, ModTime: created, ChunkID: 1, ShardID: 2, S3Key: "k/chunk-1"}}

	t.Run("incomplete upload", func(t *testing.T) {
		r := newListResult(m, "b", "p", "*.log", 120, files)
		assert.Equal(t, int64(3), r.TotalFiles, "the upload's total, not the match count")
		assert.Equal(t, int64(120), r.CompressedBytes)
		assert.Equal(t, 2, r.Chunks)
		assert.Equal(t, 4, r.Shards)
		require.Len(t, r.Files, 1)
		assert.Equal(t, listFileJSON{Path: "/src/a.log", Size: 100, ModTime: created, ChunkID: 1, ShardID: 2, S3Key: "k/chunk-1"}, r.Files[0])

		b, err := json.Marshal(r)
		require.NoError(t, err)
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(b, &raw))
		assert.NotContains(t, raw, "completed_at", "an incomplete upload has no completion time")
		assert.Contains(t, raw, "pattern")
	})

	t.Run("complete upload, no matches, no pattern", func(t *testing.T) {
		done := m.CreatedAt.Add(time.Minute)
		mc := *m
		mc.CompletedAt = done
		r := newListResult(&mc, "b", "p", "", 0, nil)
		require.NotNil(t, r.CompletedAt)
		assert.Equal(t, done, *r.CompletedAt)

		b, err := json.Marshal(r)
		require.NoError(t, err)
		assert.Contains(t, string(b), `"files":[]`, "no matches is an empty list, not null")
		assert.NotContains(t, string(b), `"pattern"`)
	})
}

// TestPricingRowSource: the table labels rows only when the sources differ
// (#1300).
func TestPricingRowSource(t *testing.T) {
	sources := map[string]map[string]string{
		"storage_per_gb_month": {"GLACIER": "fallback_pricing", "STANDARD": "aws_pricing_api"},
		"requests":             {"put_per_1000": "aws_pricing_api"},
	}
	mixed := map[string]interface{}{"source": "mixed", "price_sources": sources}
	assert.Equal(t, "  (fallback_pricing)", pricingRowSource(mixed, "storage_per_gb_month", "GLACIER"))
	assert.Equal(t, "  (aws_pricing_api)", pricingRowSource(mixed, "requests", "put_per_1000"))
	assert.Empty(t, pricingRowSource(mixed, "requests", "get_per_1000"), "an unknown row gets no label")

	single := map[string]interface{}{"source": "fallback_pricing", "price_sources": sources}
	assert.Empty(t, pricingRowSource(single, "storage_per_gb_month", "GLACIER"), "one source: the Source line says it")
}
