package manifest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuilder_ReplaceFile pins #2310 in the builder. A resumed upload
// preloads the entries its interrupted run stored, and AddFile keeps them
// (#447). ReplaceFile, for a file a resumed --enable-dedup run records as a
// copy, replaces the stored entry instead: its old bytes, modification time
// and object. It counts the file once, as found again (#1959), and Replaced
// lists the replaced entry when it named an object of its own, which no entry
// may name now. ReplaceDuplicate replaces only a preloaded duplicate's entry,
// for a file that isn't a copy now.
func TestBuilder_ReplaceFile(t *testing.T) {
	then := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := then.Add(time.Hour)
	stored := FileEntry{Path: "b.dat", Size: 40, ModTime: then, Checksum: "old",
		S3Key: "uploads/u/shard-1/chunk-1.tar.zst", ChunkID: 1}
	storedCopy := FileEntry{Path: "c.dat", Size: 30, ModTime: then, IsDuplicate: true, DuplicateOfHash: "h",
		S3Key: "uploads/u/shard-0/chunk-0.tar.zst", OriginalS3Key: "uploads/u/shard-0/chunk-0.tar.zst", Mode: new(uint32(0o644))}
	asCopy := func(path string, size int64) FileEntry {
		return FileEntry{Path: path, Size: size, ModTime: now, IsDuplicate: true, DuplicateOfHash: "a's", Checksum: "a's",
			ChunkID: -1, ShardID: -1, Mode: new(uint32(0o644))}
	}
	asItself := func(path string, size int64) FileEntry {
		return FileEntry{Path: path, Size: size, ModTime: now, ChunkID: -1, ShardID: -1}
	}

	for _, tc := range []struct {
		name      string
		replace   func(*Builder) bool // reports whether the call replaced, for ReplaceDuplicate
		want      FileEntry           // the entry the builder holds for the path
		replaced  []FileEntry
		wantBytes int64
		wantFiles int
		rescanned bool // the call records the scan found the preloaded file again
	}{
		{"a stored file that is a copy now", func(b *Builder) bool { b.ReplaceFile(asCopy("b.dat", 50)); return true },
			asCopy("b.dat", 50), []FileEntry{stored}, 80, 2, true},
		{"a stored copy that is a copy still", func(b *Builder) bool { b.ReplaceFile(asCopy("c.dat", 30)); return true },
			asCopy("c.dat", 30), nil, 70, 2, true}, // a copy's object is its original's
		{"a new file", func(b *Builder) bool { b.ReplaceFile(asCopy("new.dat", 5)); return true },
			asCopy("new.dat", 5), nil, 75, 3, false},
		{"a stored copy that is no longer one", func(b *Builder) bool { return b.ReplaceDuplicate(asItself("c.dat", 12)) },
			asItself("c.dat", 12), nil, 52, 2, true},
		{"a stored file that is itself still", func(b *Builder) bool { return !b.ReplaceDuplicate(asItself("b.dat", 41)) },
			stored, nil, 70, 2, false}, // AddFileBatch records it, as before
		{"a new file that is itself", func(b *Builder) bool { return !b.ReplaceDuplicate(asItself("new.dat", 5)) },
			FileEntry{}, nil, 70, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBuilderFromExisting(&Manifest{UploadID: "u", Files: []FileEntry{stored, storedCopy}})
			require.NoError(t, err)
			require.True(t, tc.replace(b))
			m := b.Build()
			var got FileEntry
			for _, f := range m.Files {
				if f.Path == tc.want.Path {
					got = f
				}
			}
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.replaced, b.Replaced())
			assert.Equal(t, tc.wantBytes, m.TotalBytes)
			assert.Equal(t, int64(tc.wantFiles), m.TotalFiles)
			assert.Len(t, m.Files, tc.wantFiles, "each file once")
			if tc.rescanned {
				assert.NotContains(t, b.Unscanned(), tc.want.Path+"#0", "found again by the scan")
			}
		})
	}
}
