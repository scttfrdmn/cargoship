package cmd

import (
	"fmt"
	"path"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// TestJobTargets_AFileNamedTwiceIsCountedOnce pins the #2714 review of
// #2702. BatchRestore restores a file a job names twice once, but the
// download counted the files its failures may be by every name
// (filesReading), so onlyUnchecked compared them with more files than were
// read. Of a job naming 20 files twice each, by basename and by full path,
// whose objects couldn't be checked first, a download that failed those 20
// and one more, really, past the 20 reasons the stats keep, fitted the real
// failure in the 20 names over, and left the job ready, as if only
// unchecked reads failed. The targets name each file once, so the 20 are
// counted, and the real failure fails the job.
func TestJobTargets_AFileNamedTwiceIsCountedOnce(t *testing.T) {
	m := &manifest.Manifest{UploadID: "u1", SourcePath: "/src/data"}
	var once, twice []string
	for i := range 20 {
		p := fmt.Sprintf("/src/data/f%02d.bin", i)
		m.Files = append(m.Files, manifest.FileEntry{Path: p, Size: 1, S3Key: fmt.Sprintf("uploads/u1/f%02d.bin", i)})
		once = append(once, p)
		twice = append(twice, path.Base(p), p)
	}
	m.Files = append(m.Files, manifest.FileEntry{Path: "/src/data/real.bin", Size: 1, S3Key: "uploads/u1/real.bin"})
	twice = append(twice, "real.bin", "/src/data/real.bin", "not-recorded.bin", "not-recorded.bin")
	se := oneCallExtractor(m, nil)
	unchecked := se.ChunkKeysForPaths(once)
	require.Len(t, unchecked, 20)

	targets, err := jobTargets(se, m, &restore.Job{ID: "j1", Selection: restore.SelectionCriteria{FilePaths: twice}})
	require.NoError(t, err)
	var wantTargets []string
	for i := range 20 {
		wantTargets = append(wantTargets, fmt.Sprintf("f%02d.bin", i))
	}
	assert.Equal(t, append(wantTargets, "real.bin", "not-recorded.bin", "not-recorded.bin"), targets,
		"each file named once, by its first name; a name of no file is kept, for the restore to fail")

	n := filesReading(se, targets, nil, unchecked)
	assert.Equal(t, int64(20), n, "the files read from the unchecked objects, each once")

	reason := `S3 GetObject "k": ` + uncheckedRead + `: HeadObject "k": 403`
	stats := &manifest.RestoreStats{Failed: 21, Errors: slices.Repeat([]string{reason}, 20)}
	assert.False(t, onlyUnchecked(stats, n), "the real failure isn't one of the unchecked reads")
}
