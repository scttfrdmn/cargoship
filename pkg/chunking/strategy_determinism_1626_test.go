package chunking

import (
	"fmt"
	"strings"
	"testing"
)

// chunkLayout is chunks as the resume index sees them (#1626): each chunk's
// files, in order. resumeIndex.storedChunkFor skips a chunk only when its file
// set matches a stored one's exactly.
func chunkLayout(chunks []Chunk) []string {
	out := make([]string, len(chunks))
	for i, c := range chunks {
		paths := make([]string, len(c.Files))
		for j, f := range c.Files {
			paths[j] = f.Path
		}
		out[i] = strings.Join(paths, ",")
	}
	return out
}

// TestGroupFilesIntoChunks_IsDeterministic pins #1626: groupByDirectory, which
// the default "mixed" strategy calls, ranged over a map of directories, so the
// same files were grouped into different chunks from run to run. A resume of a
// tree of several directories then matched almost none of the stored chunks,
// and uploaded nearly all of them again.
func TestGroupFilesIntoChunks_IsDeterministic(t *testing.T) {
	var files []File
	for d := range 8 {
		for f := range 50 {
			dir := fmt.Sprintf("/src/dir-%d", d)
			files = append(files, File{Path: fmt.Sprintf("%s/f-%02d", dir, f), Size: 1024, Directory: dir})
		}
	}
	// A file larger than the threshold, so "mixed" packs both kinds.
	files = append(files, File{Path: "/src/big", Size: 64 << 10, Directory: "/src"})

	for _, strategy := range []string{"mixed", "", "directory"} {
		t.Run("strategy "+strategy, func(t *testing.T) {
			s := NewAdaptiveChunkingStrategy(&ChunkingConfig{GroupingStrategy: strategy, LargeFileThreshold: 32 << 10})
			first, err := s.GroupFilesIntoChunks(files, 16<<10)
			if err != nil {
				t.Fatal(err)
			}
			want := chunkLayout(first)
			if len(want) < 2 {
				t.Fatalf("want several chunks, got %d", len(want))
			}
			differed := 0
			const runs = 20
			for range runs {
				again, err := s.GroupFilesIntoChunks(files, 16<<10)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Join(chunkLayout(again), "\n") != strings.Join(want, "\n") {
					differed++
				}
			}
			if differed > 0 {
				t.Errorf("%d of %d groupings of the same files differed from the first", differed, runs)
			}
		})
	}
}

// TestGroupByDirectory_KeepsEachDirectoryTogether: with the directories in a
// fixed order, each directory's files are contiguous in the chunks, in the
// order they were given.
func TestGroupByDirectory_KeepsEachDirectoryTogether(t *testing.T) {
	files := []File{
		{Path: "/s/b/1", Size: 1, Directory: "/s/b"},
		{Path: "/s/a/1", Size: 1, Directory: "/s/a"},
		{Path: "/s/b/2", Size: 1, Directory: "/s/b"},
		{Path: "/s/1", Size: 1},
		{Path: "/s/a/2", Size: 1, Directory: "/s/a"},
	}
	s := NewAdaptiveChunkingStrategy(&ChunkingConfig{GroupingStrategy: "directory"})
	chunks, err := s.GroupFilesIntoChunks(files, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(chunkLayout(chunks), "|")
	if want := "/s/1,/s/a/1,/s/a/2,/s/b/1,/s/b/2"; got != want {
		t.Errorf("chunks %q, want %q", got, want)
	}
}
