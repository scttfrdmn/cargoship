package manifest

import (
	"reflect"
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
