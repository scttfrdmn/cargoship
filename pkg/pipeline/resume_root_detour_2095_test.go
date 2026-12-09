package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDirectFileStored_AKeyStoredBeforeTheFixAtARootDetour pins the #2107
// review's Medium. A direct run before #2052 path.Join-ed the prefix into
// each file's key, so under a prefix that cleans to the bucket root, x/.., it
// stored and recorded the file at the bucket root's uploads/<id>/files/….
// A resume took that key, the pre-#2052 form of its own, for the file's, and
// skipped the file. The readers don't read it there: nothing tells such a
// key from a bucket-root upload's, so they scope it under the prefix as typed
// (manifest.cleanedPrefix), where nothing was written, and restore and
// verify --deep failed on every such file. The resume sends it again now, at
// its key under the prefix as typed. Every row also checks that the resume
// skips a file exactly when the readers read it at the key its entry
// records.
func TestDirectFileStored_AKeyStoredBeforeTheFixAtARootDetour(t *testing.T) {
	mode := uint32(0o640)
	a := chunking.File{Path: "/src/a", Size: 1, ModTime: t0}
	for _, tc := range []struct {
		name, prefix, recorded, key string
		want                        bool
	}{
		{"x/.. stored at the bucket root", "x/..", "uploads/u/files/a", "x/../uploads/u/files/a", false},
		{". stored at the bucket root", ".", "uploads/u/files/a", "./uploads/u/files/a", false},
		{"x/y/../.. stored at the bucket root", "x/y/../..", "uploads/u/files/a", "x/y/../../uploads/u/files/a", false},
		{"x//.. stored at the bucket root", "x//..", "uploads/u/files/a", "x//../uploads/u/files/a", false},
		// Stored by this build, under the prefix as typed.
		{"x/.. stored as typed", "x/..", "x/../uploads/u/files/a", "x/../uploads/u/files/a", true},
		// #2052: a prefix that cleans to another one.
		{"x//y", "x//y", "x/y/uploads/u/files/a", "x//y/uploads/u/files/a", true},
		{"x/../y", "x/../y", "y/uploads/u/files/a", "x/../y/uploads/u/files/a", true},
		{"a/../uploads, which cleans to uploads", "a/../uploads", "uploads/uploads/u/files/a",
			"a/../uploads/uploads/u/files/a", true},
		{"the bucket root", "", "uploads/u/files/a", "uploads/u/files/a", true},
		// A resume state before #1012 carries the prefix as typed.
		{"/p, saved before #1012", "/p", "/p/uploads/u/files/a", "p/uploads/u/files/a", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorded := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u", Prefix: tc.prefix,
				SourcePath: "/src", Files: []manifest.FileEntry{
					{Path: "/src/a", Size: 1, ModTime: t0, S3Key: tc.recorded, Mode: &mode},
				}}
			for _, skip := range []bool{false, true} {
				head := &fakeHead{size: 1}
				p := &Pipeline{config: &PipelineConfig{ResumeMode: true, SkipExisting: skip}, resumeIdx: newResumeIndex(recorded)}
				got, err := p.directFileStored(context.Background(), a, tc.key, head, "bkt")
				require.NoError(t, err)
				assert.Equal(t, tc.want, got, "skip-existing %v", skip)
			}
			read := manifest.NewObjectKeys(recorded, tc.prefix).Key(tc.recorded)
			assert.Equal(t, tc.want, read == strings.TrimLeft(tc.recorded, "/"),
				"the readers read the file at %s; the resume skips it only if that is the key its entry records", read)
		})
	}
}
