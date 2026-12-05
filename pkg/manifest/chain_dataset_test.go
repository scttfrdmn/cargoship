package manifest

import (
	"context"
	"strings"
	"testing"
)

// TestResolveChain_AncestorOfAnotherDataset pins #1615: ResolveChain followed
// PreviousManifestID into any upload stored beside the HEAD. A planted
// manifest that names no data and links to an unrelated upload Y resolved to
// Y's files, and restore wrote them as the HEAD's. An ancestor that records a
// dataset other than the one the chain does is refused. A manifest that
// records none (written before #521) is still followed, as before.
func TestResolveChain_AncestorOfAnotherDataset(t *testing.T) {
	tests := []struct {
		name    string
		chain   []*Manifest // newest first
		wantErr string      // "" when the chain resolves
	}{
		{name: "one dataset",
			chain: []*Manifest{{UploadID: "v2", DatasetID: "d", PreviousManifestID: "v1"}, {UploadID: "v1", DatasetID: "d"}}},
		{name: "an ancestor of another dataset",
			chain:   []*Manifest{{UploadID: "x", DatasetID: "x", PreviousManifestID: "y"}, {UploadID: "y", DatasetID: "y"}},
			wantErr: `ancestor "y" records dataset y`},
		{name: "a deeper ancestor of another dataset",
			chain: []*Manifest{{UploadID: "v3", DatasetID: "d", PreviousManifestID: "v2"},
				{UploadID: "v2", DatasetID: "d", PreviousManifestID: "y"}, {UploadID: "y", DatasetID: "y"}},
			wantErr: `ancestor "y" records dataset y`},
		{name: "a legacy chain records none",
			chain: []*Manifest{{UploadID: "v2", PreviousManifestID: "v1"}, {UploadID: "v1"}}},
		{name: "a version written after #521 over a legacy chain",
			chain: []*Manifest{{UploadID: "v3", DatasetID: "v1", PreviousManifestID: "v2"},
				{UploadID: "v2", PreviousManifestID: "v1"}, {UploadID: "v1"}}},
		{name: "a legacy HEAD over versions of two datasets",
			chain: []*Manifest{{UploadID: "x", PreviousManifestID: "v2"},
				{UploadID: "v2", DatasetID: "d", PreviousManifestID: "y"}, {UploadID: "y", DatasetID: "y"}},
			wantErr: `ancestor "y" records dataset y`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := map[string]*Manifest{}
			for _, m := range tc.chain[1:] {
				store[m.UploadID] = m
			}
			got, err := ResolveChain(context.Background(), tc.chain[0], chainFetch(store))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ResolveChain: %v", err)
				}
				if len(got) != len(tc.chain) {
					t.Fatalf("resolved %d versions, want %d", len(got), len(tc.chain))
				}
				return
			}
			if err == nil {
				t.Fatalf("a chain into another dataset resolved (%d versions)", len(got))
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
