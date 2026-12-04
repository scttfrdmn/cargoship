package chunking

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// fixedTierSelector picks one class for every file.
type fixedTierSelector struct{ class types.StorageClass }

func (f fixedTierSelector) SelectTier(time.Time, time.Time) types.StorageClass { return f.class }

// TestTierAwareChunker_KeepsEveryGroup: the chunker made chunks only for the
// classes in its fixed tier order, so a file grouped in any other class (a
// stored class a resume groups it in, #1516, or a selector's default class
// outside the order) was left out of every chunk, and so out of the upload.
func TestTierAwareChunker_KeepsEveryGroup(t *testing.T) {
	files := []File{
		{Path: "/src/a.dat", Size: 10, Metadata: map[string]string{StoredTierKey: string(types.StorageClassOnezoneIa)}},
		{Path: "/src/b.dat", Size: 10},
		{Path: "/src/c.dat", Size: 10, Metadata: map[string]string{StoredTierKey: string(types.StorageClassGlacier)}},
	}
	c := NewTierAwareChunker(&mockChunkingStrategy{chunkSize: 1 << 20}, fixedTierSelector{types.StorageClassReducedRedundancy}, 0)
	chunks, err := c.GroupFilesIntoChunks(files, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]types.StorageClass{}
	for _, ch := range chunks {
		for _, f := range ch.Files {
			got[f.Path] = ch.PreAssignedTier
		}
	}
	want := map[string]types.StorageClass{
		"/src/a.dat": types.StorageClassOnezoneIa,
		"/src/b.dat": types.StorageClassReducedRedundancy,
		"/src/c.dat": types.StorageClassGlacier,
	}
	if len(got) != len(want) {
		t.Fatalf("chunked %d of %d files: %v", len(got), len(want), got)
	}
	for p, class := range want {
		if got[p] != class {
			t.Errorf("%s: chunked in %q, want %q", p, got[p], class)
		}
	}
	// The fixed order first, then the others by name: deterministic IDs.
	var order []types.StorageClass
	for _, ch := range chunks {
		order = append(order, ch.PreAssignedTier)
	}
	wantOrder := []types.StorageClass{types.StorageClassGlacier, types.StorageClassOnezoneIa, types.StorageClassReducedRedundancy}
	for i := range wantOrder {
		if i >= len(order) || order[i] != wantOrder[i] {
			t.Fatalf("chunk order %v, want %v", order, wantOrder)
		}
	}
}
