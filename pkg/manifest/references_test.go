package manifest

import (
	"reflect"
	"slices"
	"testing"
)

// TestOwnObjectKeys: chunk and file keys, resolved against the prefix and
// deduplicated; empty keys dropped.
func TestOwnObjectKeys(t *testing.T) {
	m := &Manifest{
		Prefix: "ds", Bucket: "bkt",
		Chunks: []ChunkEntry{{S3Key: "uploads/u2/shard-0/chunk-0.tar.zst"}},
		Files: []FileEntry{
			{Path: "a", S3Key: "uploads/u2/shard-0/chunk-0.tar.zst"},
			{Path: "b", S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}, // a compacted entry
			{Path: "c"},
		},
	}
	got := OwnObjectKeys(m, "ds")
	want := []string{"ds/uploads/u2/shard-0/chunk-0.tar.zst", "ds/uploads/u1/shard-0/chunk-0.tar.zst"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("OwnObjectKeys = %v, want %v", got, want)
	}
	// Read from a copy at another prefix, the keys are the copy's.
	got = OwnObjectKeys(m, "copy")
	want = []string{"copy/uploads/u2/shard-0/chunk-0.tar.zst", "copy/uploads/u1/shard-0/chunk-0.tar.zst"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("OwnObjectKeys at the copy = %v, want %v", got, want)
	}
	if OwnObjectKeys(nil, "ds") != nil {
		t.Error("OwnObjectKeys(nil) should be nil")
	}
}

// TestReferencingUploads pins #1022: a compacted version has no parent, so the
// chain guard can't see that it reads its former ancestor's objects; this does.
func TestReferencingUploads(t *testing.T) {
	v1 := &Manifest{UploadID: "u1", Prefix: "ds", Files: []FileEntry{{Path: "base", S3Key: "ds/uploads/u1/files/base"}}}
	v2 := &Manifest{UploadID: "u2", Prefix: "ds", Files: []FileEntry{ // compacted: no parent
		{Path: "base", S3Key: "ds/uploads/u1/files/base"},
		{Path: "a", S3Key: "ds/uploads/u2/files/a"},
	}}
	v3 := &Manifest{UploadID: "u3", Prefix: "ds", PreviousManifestID: "u2", Files: []FileEntry{{Path: "c", S3Key: "ds/uploads/u3/files/c"}}}
	all := []*Manifest{v1, v2, nil, v3}

	if deps := DependentUploads("u1", all); len(deps) != 0 {
		t.Fatalf("fixture: the chain guard should see no dependent of u1, got %v", deps)
	}
	if got := ReferencingUploads(OwnObjectKeys(v1, "ds"), all, "ds", "u1"); !reflect.DeepEqual(got, []string{"u2"}) {
		t.Errorf("ReferencingUploads(u1's objects) = %v, want [u2]", got)
	}
	if got := ReferencingUploads(OwnObjectKeys(v3, "ds"), all, "ds", "u3"); len(got) != 0 {
		t.Errorf("nothing else reads u3's objects, got %v", got)
	}
	if got := ReferencingUploads(nil, all, "ds", "u1"); got != nil {
		t.Errorf("no keys → no referencing uploads, got %v", got)
	}
}

// TestReferencingUploads_CreditsAlternateKeys pins #1666: an object is named
// at every key a read may find it at (ObjectKeys), as keysNotNamedBy counts
// it, so a manifest that names one of the keys a delete removes only at its
// alternate form still refers to it. ReferencingUploads matched resolved keys
// only, so the #1022 guard didn't refuse, and the delete removed an object a
// surviving manifest reads.
func TestReferencingUploads_CreditsAlternateKeys(t *testing.T) {
	tests := []struct {
		name   string
		prefix string
		m      *Manifest
		keys   []string // what the delete removes
	}{
		{"the key an earlier balance stored a chunk at (#1637)", "uploads",
			&Manifest{UploadID: "u2", Prefix: "uploads", Version: "2.3",
				Chunks: []ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-rebalance-3.tar.zst"}}},
			[]string{"uploads/u1/shard-0/chunk-rebalance-3.tar.zst"}},
		{"the pre-#1012 twin of a chunk (#1105)", "p",
			&Manifest{UploadID: "u2", Prefix: "p", Version: "2.3",
				Chunks: []ChunkEntry{{S3Key: "uploads/u1/shard-0/chunk-0.tar.zst"}}},
			[]string{"p//uploads/u1/shard-0/chunk-0.tar.zst"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			own := OwnObjectKeys(tc.m, tc.prefix)
			for _, k := range tc.keys {
				if slices.Contains(own, k) {
					t.Fatalf("fixture: %s names %s at its key, not only at an alternate", tc.m.UploadID, k)
				}
			}
			if got := ReferencingUploads(tc.keys, []*Manifest{tc.m}, tc.prefix, "u1"); !reflect.DeepEqual(got, []string{"u2"}) {
				t.Errorf("ReferencingUploads(%v) = %v, want [u2]: u2 reads the object at %v", tc.keys, got, own)
			}
		})
	}
}
