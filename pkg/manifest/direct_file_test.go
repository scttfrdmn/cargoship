package manifest

import (
	"slices"
	"testing"
	"time"
)

// TestRecordDirect pins #1015's manifest side: a direct file's entry takes
// the key, checksum, size and modification time of what was sent, and the
// upload's byte total follows the size. #1628: and its MD5 and mode, in the
// same call.
func TestRecordDirect(t *testing.T) {
	b, err := NewBuilder("u", "/src", "b", "p", "r")
	if err != nil {
		t.Fatal(err)
	}
	scanned := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b.AddFile(FileEntry{Path: "/src/a", Size: 10, ModTime: scanned, ChunkID: -1})
	b.AddFile(FileEntry{Path: "/src/b", Size: 5, ModTime: scanned})

	sent := scanned.Add(time.Minute)
	b.RecordDirect("/src/a", DirectFileRecord{S3Key: "p/uploads/u/files/a", Checksum: "abc", ContentHash: "md5",
		Size: 12, ModTime: sent, Mode: 0o600})
	b.RecordDirect("/src/b", DirectFileRecord{S3Key: "p/uploads/u/files/b", Size: 5, ModTime: scanned, Mode: 0o644})
	b.RecordDirect("/src/missing", DirectFileRecord{S3Key: "k", Checksum: "x", Size: 1, ModTime: sent}) // no entry: no-op

	m := b.Build()
	a := m.Files[0]
	if a.S3Key != "p/uploads/u/files/a" || a.Checksum != "abc" || a.ContentHash != "md5" || a.Size != 12 ||
		!a.ModTime.Equal(sent) || a.ChunkID != 0 || a.Mode == nil || *a.Mode != 0o600 {
		t.Fatalf("entry a = %+v", a)
	}
	if m.Files[1].Checksum != "" || m.Files[1].ContentHash != "" || m.Files[1].Size != 5 {
		t.Fatalf("entry b = %+v (an empty checksum or MD5 must leave none)", m.Files[1])
	}
	if m.TotalBytes != 17 {
		t.Fatalf("TotalBytes = %d, want 17 (follows the sent size)", m.TotalBytes)
	}
}

// TestBuilder_DirectSettersUseFirstEntryForPath pins what the path index
// (#1342) must keep from the scan it replaced: each per-path setter updates
// the first entry recorded for the path, on a fresh builder and on a resumed
// one, and the manifest's file order is unchanged.
func TestBuilder_DirectSettersUseFirstEntryForPath(t *testing.T) {
	scanned := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sent := scanned.Add(time.Minute)
	fresh := func(t *testing.T) *Builder {
		t.Helper()
		b, err := NewBuilder("u", "/src", "b", "p", "r")
		if err != nil {
			t.Fatal(err)
		}
		b.AddFileBatch([]FileEntry{
			{Path: "/src/z", Size: 1, ModTime: scanned},
			{Path: "/src/split", Size: 8, ModTime: scanned, PartIndex: 0, TotalParts: 2},
			{Path: "/src/split", Size: 8, ModTime: scanned, PartIndex: 1, TotalParts: 2},
		})
		b.AddFile(FileEntry{Path: "/src/a", Size: 1, ModTime: scanned}) // after the batch
		return b
	}
	resumed := func(t *testing.T) *Builder {
		t.Helper()
		prev := fresh(t).Build()
		for i := range prev.Files {
			prev.Files[i].S3Key = "stored" // storedFiles keeps only stored entries
		}
		b, err := NewBuilderFromExisting(prev)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, build := range map[string]func(*testing.T) *Builder{"fresh": fresh, "resumed": resumed} {
		t.Run(name, func(t *testing.T) {
			b := build(t)
			for _, p := range []string{"/src/a", "/src/split", "/src/missing"} {
				b.RecordDirect(p, DirectFileRecord{S3Key: "key" + p, Checksum: "sha" + p, ContentHash: "md5" + p,
					Size: 2, ModTime: sent, Mode: 0o640})
			}
			b.UpdateFileS3KeyByPath("/src/z", 0, "key/src/z", "sha/src/z")

			m := b.Build()
			var order []string
			for _, f := range m.Files {
				order = append(order, f.Path)
			}
			if want := []string{"/src/z", "/src/split", "/src/split", "/src/a"}; !slices.Equal(order, want) {
				t.Fatalf("file order = %v, want %v", order, want)
			}
			for _, i := range []int{1, 3} {
				f := m.Files[i]
				if f.S3Key != "key"+f.Path || f.Checksum != "sha"+f.Path || f.ContentHash != "md5"+f.Path || f.Mode == nil || *f.Mode != 0o640 || f.Size != 2 {
					t.Errorf("entry %d = %+v, want every setter applied", i, f)
				}
			}
			if f := m.Files[2]; f.Mode != nil || f.ContentHash != "" || f.Size != 8 {
				t.Errorf("second part of /src/split = %+v, want it untouched (the first entry for a path is updated)", f)
			}
			if f := m.Files[0]; f.S3Key != "key/src/z" || f.Checksum != "sha/src/z" {
				t.Errorf("/src/z = %+v, want UpdateFileS3KeyByPath applied", f)
			}
		})
	}
}

// TestBuilder_DirectSettersAfterReorder: Build hands out the live manifest,
// so a caller can reorder its files; a setter must still update the entry for
// its path, not whatever now sits at the indexed position.
func TestBuilder_DirectSettersAfterReorder(t *testing.T) {
	b, err := NewBuilder("u", "/src", "b", "p", "r")
	if err != nil {
		t.Fatal(err)
	}
	b.AddFileBatch([]FileEntry{{Path: "/src/a", Size: 1}, {Path: "/src/b", Size: 1}})
	m := b.Build()
	m.Files[0], m.Files[1] = m.Files[1], m.Files[0]

	b.RecordDirect("/src/a", DirectFileRecord{S3Key: "k", Size: 1, Mode: 0o600})
	if m.Files[1].Path != "/src/a" || m.Files[1].Mode == nil || *m.Files[1].Mode != 0o600 || m.Files[0].Mode != nil {
		t.Fatalf("files = %+v, want only /src/a's mode set", m.Files)
	}
}
