package pipeline

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDirectFileStored_PreFilesKey pins #2312 at the unit level. A direct
// upload from v0.31.0 through v0.43.x, before #1020, stored each file at
// uploads/<id>/<path>, without the files/ segment. A resume of such an
// upload sent every file again, to uploads/<id>/files/<path>, and left the
// stopped run's copies, which no manifest named, the sweep didn't take, and
// the budget didn't count. The resume now skips a file the stopped run stored
// there, as its entry records it, so the manifest keeps naming that object.
//
// It accepts that key only: the one such a release gave this file, in this
// upload, under this prefix (#2088 review H1). An entry that records any
// other key, as a planted partial manifest can, is sent again, as before:
// another file's, another upload's, another prefix's, the upload's own
// files/ or shard-<n>/ keys (another file's, or a chunk's, today), and the
// keys of its manifests (#1020's reason). So is a file under a prefix that
// path.Join, which such a release keyed its files with, changes.
func TestDirectFileStored_PreFilesKey(t *testing.T) {
	type stored int
	const (
		atSize  stored = iota // S3 holds the recorded key at the recorded size
		gone                  // S3 holds nothing there
		resized               // S3 holds another size there
	)
	for _, tc := range []struct {
		name     string
		prefix   string // the run's
		path     string // the file's, under /src
		recorded string // the key its entry records
		s3       stored
		want     bool
	}{
		// What a release before #1020 stored.
		{"a file at uploads/<id>/<path>", "pfx", "a", "pfx/uploads/u/a", atSize, true},
		{"in a directory", "pfx", "d/b", "pfx/uploads/u/d/b", atSize, true},
		{"at a bucket root", "", "a", "uploads/u/a", atSize, true},
		{"a prefix typed with a trailing slash", "pfx/", "a", "pfx/uploads/u/a", atSize, true},
		{"a file named like a manifest below the root", "pfx", "d/manifest.json.gz", "pfx/uploads/u/d/manifest.json.gz", atSize, true},
		{"its object gone", "pfx", "a", "pfx/uploads/u/a", gone, false},
		{"its object another size", "pfx", "a", "pfx/uploads/u/a", resized, false},

		// Planted, or another object's: sent again.
		{"another file's", "pfx", "a", "pfx/uploads/u/b", atSize, false},
		{"another directory's", "pfx", "d/b", "pfx/uploads/u/b", atSize, false},
		{"another upload's", "pfx", "a", "pfx/uploads/other/a", atSize, false},
		{"the prefix's, as before #591", "pfx", "a", "pfx/a", atSize, false},
		{"another prefix's", "pfx", "a", "other/uploads/u/a", atSize, false},
		{"a prefix inside the upload's", "pfx", "a", "pfx/uploads/u/x/uploads/u/a", atSize, false},
		{"another file's key in files/ today", "pfx", "files/c", "pfx/uploads/u/files/c", atSize, false},
		{"a chunk's key today", "pfx", "shard-0/chunk-0.tar.zst", "pfx/uploads/u/shard-0/chunk-0.tar.zst", atSize, false},
		{"the upload's manifest", "pfx", "manifest.json.gz", "pfx/uploads/u/manifest.json.gz", atSize, false},
		{"the upload's partial manifest", "pfx", "manifest.partial.json.gz", "pfx/uploads/u/manifest.partial.json.gz", atSize, false},
		{"the upload's encrypted manifest", "pfx", "manifest.encrypted.json", "pfx/uploads/u/manifest.encrypted.json", atSize, false},

		// A prefix path.Join changes: such a release stored the file under
		// another prefix, which the readers don't read it at.
		{"an interior //, as path.Join gave it", "x//y", "a", "x/y/uploads/u/a", atSize, false},
		{"an interior //, as typed", "x//y", "a", "x//y/uploads/u/a", atSize, false},
		{"a prefix that cleans to the root", "x/..", "a", "uploads/u/a", atSize, false},
		{"a rooted prefix", "/p", "a", "/p/uploads/u/a", atSize, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := uint32(0o640)
			file := chunking.File{Path: "/src/" + tc.path, Size: 1, ModTime: t0}
			partial := &manifest.Manifest{Files: []manifest.FileEntry{
				{Path: file.Path, Size: 1, ModTime: t0, S3Key: tc.recorded, Mode: &mode},
			}}
			s3 := &writeOnlyS3{sizes: map[string]int64{}}
			switch tc.s3 {
			case atSize:
				s3.sizes[tc.recorded] = 1
			case resized:
				s3.sizes[tc.recorded] = 2
			}
			p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: tc.prefix, UploadID: "u"}}
			p.resumeIdx = quickRelists(newResumeIndex(partial))
			key := manifest.UploadKey(tc.prefix, "u", DirectFilesSegment+"/"+tc.path)

			got, err := p.directFileStored(context.Background(), file, key, s3, "bkt")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got, "whether the resume skips %s, recorded at %s", key, tc.recorded)
			if tc.want {
				_, listed := s3.state()
				assert.Equal(t, []string{manifest.UploadKey(tc.prefix, "u", "")}, listed,
					"the object is checked in the upload's own root")
			}
		})
	}
}
