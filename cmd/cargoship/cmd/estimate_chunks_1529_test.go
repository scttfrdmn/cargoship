package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/aws/s3"
)

// tinyFilesTree writes n files of 1 KiB and returns its root.
func tinyFilesTree(t *testing.T, n int) string {
	t.Helper()
	root := t.TempDir()
	body := []byte("cargoship-test " + strings.Repeat("x", 1024-len("cargoship-test ")))
	for i := range n {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("f%05d.txt", i)), body, 0o600))
	}
	return root
}

// estimateHeadline runs estimate --offline-pricing --format json on src and
// returns its cost estimate.
func estimateHeadline(t *testing.T, src string, args ...string) (archives int, uploadCost float64) {
	t.Helper()
	configHome(t, "") // a fake endpoint, so nothing reaches AWS
	out, _, err := runRootSplit(t, append([]string{"estimate", src, "--offline-pricing", "--format", "json"}, args...)...)
	require.NoError(t, err, out)
	var doc struct {
		CostEstimate struct {
			ArchiveCount    int     `json:"archive_count"`
			TotalUploadCost float64 `json:"total_upload_cost"`
		} `json:"cost_estimate"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &doc), out)
	return doc.CostEstimate.ArchiveCount, doc.CostEstimate.TotalUploadCost
}

// TestEstimate_PricesEveryChunk pins #1529: the headline upload cost was one
// PUT, whatever the tree: estimate priced the whole tree as one archive.
// Upload packs 2,500 small files into a chunk for each scanner batch of
// 1,000 files, three chunks, each one PUT.
func TestEstimate_PricesEveryChunk(t *testing.T) {
	src := tinyFilesTree(t, 2500)
	archives, cost := estimateHeadline(t, src)
	assert.Equal(t, 3, archives, "the chunks upload would store")
	assert.InDelta(t, 3*pricingfallback.PutRequestPrice(cargoconfig.StorageClassStandard)/1000, cost, 1e-12)

	out, _, err := runRootSplit(t, "estimate", src, "--offline-pricing")
	require.NoError(t, err, out)
	assert.Contains(t, out, "(one-time, 3 requests)")
	assert.Contains(t, out, "Objects: 3 (the chunks upload packs the files into)")
}

// TestEstimate_DirectTreeIsAPutAFile pins #1529 for a tree upload stores
// direct: one object, and one PutObject, per file.
func TestEstimate_DirectTreeIsAPutAFile(t *testing.T) {
	src := tinyFilesTree(t, 10)
	archives, cost := estimateHeadline(t, src, "--storage-class", "STANDARD_IA")
	assert.Equal(t, 10, archives, "upload stores a small tree one object per file")
	assert.InDelta(t, 10*pricingfallback.PutRequestPrice(cargoconfig.StorageClassStandardIA)/1000, cost, 1e-12)

	out, _, err := runRootSplit(t, "estimate", src, "--offline-pricing")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Objects: 10 (upload stores this tree direct, one object per file)")
}

// TestGenerateUploadOptimization_TimesEveryArchive pins #1529: the estimated
// duration was the first archive's alone.
func TestGenerateUploadOptimization_TimesEveryArchive(t *testing.T) {
	one := []s3.Archive{{Key: "chunk-0", Size: 100 << 20, StorageClass: "STANDARD"}}
	three := append(append([]s3.Archive{}, one...), one[0], one[0])
	d1 := generateUploadOptimization(one).EstimatedDuration
	d3 := generateUploadOptimization(three).EstimatedDuration
	require.Positive(t, d1)
	assert.InDelta(t, float64(3*d1), float64(d3), float64(time.Millisecond), "three chunks take three times one: %v and %v", d1, d3)
}
