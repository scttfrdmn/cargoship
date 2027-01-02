package pipeline

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDirectUploaderStage_BuildS3Key_UnderTheManifestsRoot pins #2052. A
// prefix keeps an interior "//", or a "." or ".." segment, as typed
// (s3://b/x//y gives x//y), and the upload's chunks and manifests are keyed
// under it: x//y/uploads/<id>/…. buildS3Key path.Join-ed it, which collapsed
// it, so a direct upload's files landed under x/y/uploads/<id>/files/…, a
// key space of their own. A resume's sweep, `budget reconcile` and the
// transfer-mode listing list the upload's root and never saw them, and
// s3://b/x/y showed data that belonged to no upload there. Each file is now
// under the root its manifest is under (manifest.UploadKey), the first of the
// roots a resume sweeps, and a normalized prefix's keys are as before.
func TestDirectUploaderStage_BuildS3Key_UnderTheManifestsRoot(t *testing.T) {
	root := filepath.Join(string(filepath.Separator)+"src", "root")
	for _, tc := range []struct {
		prefix, want string
	}{
		{"x//y", "x//y/uploads/u/files/d/a.txt"},
		{"x/./y", "x/./y/uploads/u/files/d/a.txt"},
		{"x/../y", "x/../y/uploads/u/files/d/a.txt"},
		{"x///y", "x///y/uploads/u/files/d/a.txt"},
		// As before #2052.
		{"p", "p/uploads/u/files/d/a.txt"},
		{"a/b", "a/b/uploads/u/files/d/a.txt"},
		{"", "uploads/u/files/d/a.txt"},
		// A resume state saved before #1012 carries the prefix as typed; its
		// manifests are under p/uploads/<id>/, and so were its files.
		{"p/", "p/uploads/u/files/d/a.txt"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			up := &DirectUploaderStage{config: &DirectUploaderConfig{Prefix: tc.prefix, UploadID: "u", SourcePath: root}}
			got := up.buildS3Key(filepath.Join(root, "d", "a.txt"))
			assert.Equal(t, tc.want, got)
			manifestRoot := manifest.UploadKey(tc.prefix, "u", "")
			assert.True(t, strings.HasPrefix(got, manifestRoot+DirectFilesSegment+"/"),
				"%q is under the manifest's root %q", got, manifestRoot)
			p := &Pipeline{config: &PipelineConfig{S3Prefix: tc.prefix, UploadID: "u"}}
			assert.True(t, strings.HasPrefix(got, p.sweepRoots()[0]), "a resume's sweep lists it")
		})
	}

	// With no upload ID (unit tests only), the flat layout before #591, under
	// the prefix as typed too.
	flat := &DirectUploaderStage{config: &DirectUploaderConfig{Prefix: "x//y", SourcePath: root}}
	assert.Equal(t, "x//y/d/a.txt", flat.buildS3Key(filepath.Join(root, "d", "a.txt")))
}

// TestDirectFileStored_AKeyStoredBeforeTheFix pins #2052 for a resume that
// spans the upgrade. An interrupted direct run before #2052 stored, and
// recorded, x/y/uploads/<id>/files/… under x//y. The resume keys the file
// under x//y/uploads/<id>/files/…, so the recorded key no longer matched
// the one it would use: the file was sent again, and the object the first
// run stored was left, under no root anything lists and named by no
// manifest. A recorded key that is the pre-#2052 form of this run's is the
// file's: it is skipped, its entry kept as recorded, and it is checked at the
// recorded key, where it is (#2201: on every resume).
func TestDirectFileStored_AKeyStoredBeforeTheFix(t *testing.T) {
	mode := uint32(0o640)
	recorded := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "/src/a", Size: 1, ModTime: t0, S3Key: "x/y/uploads/u/files/a", Mode: &mode, ObjectETag: "e"},
		{Path: "/src/b", Size: 1, ModTime: t0, S3Key: "x/y/uploads/u/files/b", Mode: &mode, ObjectETag: "e"},
	}}
	a := chunking.File{Path: "/src/a", Size: 1, ModTime: t0}
	for _, tc := range []struct {
		name   string
		prefix string
		file   chunking.File
		key    string
		want   bool
	}{
		{"the pre-#2052 form of this run's key", "x//y", a, "x//y/uploads/u/files/a", true},
		{"and of a ./ segment", "x/./y", a, "x/./y/uploads/u/files/a", true},
		{"another file's key", "x//y", a, "x//y/uploads/u/files/b", false},
		{"another upload's key", "x//y", a, "x//y/uploads/v/files/a", false},
		{"under another prefix", "z//y", a, "z//y/uploads/u/files/a", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// #2270: listed only where the first run stored it.
			s3 := &writeOnlyS3{sizes: map[string]int64{"x/y/uploads/u/files/a": 1, "x/y/uploads/u/files/b": 1}}
			p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: tc.prefix, UploadID: "u"},
				resumeIdx: newResumeIndex(recorded)}
			got, err := p.directFileStored(context.Background(), tc.file, tc.key, s3, "bkt")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			if tc.want {
				_, listed := s3.state()
				assert.Equal(t, []string{"x/y/uploads/u/"}, listed, "checked where the first run stored it")
			}
		})
	}
}
