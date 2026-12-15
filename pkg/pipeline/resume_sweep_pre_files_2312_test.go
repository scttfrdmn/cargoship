package pipeline

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSweepWith_TheCopiesADirectRunBefore1020Left pins #2312. A direct
// upload from v0.31.0 to v0.43.x stored each file at uploads/<id>/<path>,
// with no files/ segment (#1020), and saved no partial manifest, so its
// resume stores every file again under files/. The stopped run's copies
// stayed, billed and named by no manifest: the sweep took only shard-<n>/
// and files/ keys. It takes each now, under the rules it takes those by, in
// the root such a run stored them in. It leaves a root name that starts
// with "manifest.", a key with an empty or dot segment, and one in an upload
// root below the upload's that holds a manifest. A ghostship cycle names
// and counts them instead.
func TestSweepWith_TheCopiesADirectRunBefore1020Left(t *testing.T) {
	started := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	m := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "/src/a.txt", S3Key: "p/uploads/u/files/a.txt"},
		{Path: "/src/docs/b.txt", S3Key: "p/uploads/u/files/docs/b.txt"},
		{Path: "/src/files", S3Key: "p/uploads/u/files/files"},
	}}
	objects := []types.Object{
		object("p/uploads/u/files/a.txt", 1, before),                              // the manifest's
		object("p/uploads/u/files/docs/b.txt", 1, before),                         // the manifest's
		object("p/uploads/u/files/files", 1, before),                              // the manifest's
		object("p/uploads/u/"+manifest.ManifestFileNameGZ, 1, before),             // the manifest
		object("p/uploads/u/a.txt", 10, before),                                   // the stopped run's copy of a.txt
		object("p/uploads/u/docs/b.txt", 20, before),                              // and of docs/b.txt
		object("p/uploads/u/files", 30, before),                                   // and of a root file named files
		object("p/uploads/u/manifesto.txt", 40, before),                           // a root file whose name starts manifest
		object("p/uploads/u/docs/manifest.json", 50, before),                      // a manifest.json below the root
		object("p/uploads/u/gone.txt", 60, before),                                // of a file the source no longer has
		object("p/uploads/u/manifest.json", 70, before),                           // a root manifest. name: left
		object("p/uploads/u/", 0, before),                                         // the root's own key
		object("p/uploads/u/a//b.txt", 80, before),                                // an empty segment
		object("p/uploads/u/./c.txt", 90, before),                                 // a dot segment
		object("p/uploads/u/s/uploads/B/d.txt", 100, before),                      // in an upload root below that holds
		object("p/uploads/u/s/uploads/B/"+manifest.ManifestFileNameGZ, 1, before), // its manifest
		object("p/uploads/other/e.txt", 110, before),                              // another upload's
	}
	taken := []string{"p/uploads/u/a.txt", "p/uploads/u/docs/b.txt", "p/uploads/u/docs/manifest.json",
		"p/uploads/u/files", "p/uploads/u/gone.txt", "p/uploads/u/manifesto.txt"}

	t.Run("a resume deletes and counts them", func(t *testing.T) {
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: objects}}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		p.config.Quiet = false
		var stdout string
		stderr := captureStderr(t, func() {
			stdout = captureStdout2004(t, func() { p.sweepWith(context.Background(), f, m) })
		})
		sort.Strings(f.deleted)
		assert.Equal(t, taken, f.deleted)
		assert.Equal(t, SweepTotal{Objects: 6, Bytes: 210, ByClass: map[types.StorageClass]ClassTotal{
			types.StorageClassStandard: {Objects: 6, Bytes: 210, Stored: 210}}}, p.swept)
		assert.Empty(t, p.undeleted)
		assert.Empty(t, stderr)
		assert.Equal(t, "🧹 Removed 6 objects (210 B) that a stopped run left under upload u, which no manifest "+
			"names\n", stdout)
	})

	t.Run("a cycle names and counts them", func(t *testing.T) {
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: objects}}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		p.config.SyncCycle, p.config.Quiet = resume.CycleGhostship, false
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Empty(t, f.deleted)
		assert.Zero(t, p.swept)
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 6, Bytes: 210,
			Stored: 210}}, p.undeleted)
		assert.Contains(t, stderr, "6 objects (210 B) a stopped cycle stored that no manifest names, which the budget "+
			"counts")
		for _, k := range taken {
			assert.Contains(t, stderr, "s3://b/"+k)
		}
	})

	// Under a prefix path.Join changes, such a run stored the files under the
	// prefix cleaned, so nothing in the upload's own root has that shape.
	t.Run("a prefix path.Join changes", func(t *testing.T) {
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object("x//y/uploads/u/a.txt", 10, before),
			object("x//y/uploads/u/shard-0/chunk-9.tar.zst", 20, before), // a stopped run's
		}}}
		p := sweepPipeline(started)
		p.config.S3Prefix = "x//y"
		p.directUploader = &DirectUploaderStage{}
		p.sweepWith(context.Background(), f, &manifest.Manifest{})
		assert.Equal(t, []string{"x//y/uploads/u/shard-0/chunk-9.tar.zst"}, f.deleted)
	})
}

// TestPreFilesRoot pins the roots #2312's sweep takes the copies of a direct
// run from v0.31.0 to v0.43.x in: the upload's own, when path.Join keeps the
// prefix as manifest.UploadKey does.
func TestPreFilesRoot(t *testing.T) {
	for _, tc := range []struct {
		prefix, id string
		want       bool
	}{
		{"p", "u", true},
		{"", "u", true},
		{"a/b", "u", true},
		{"p/", "u", true}, // a state saved before #1012: path.Join dropped the slash
		{"x//y", "u", false},
		{"x/./y", "u", false},
		{"x/..", "u", false},
		{"p", "", false},
		{"p", "..", false},
	} {
		p := &Pipeline{config: &PipelineConfig{S3Prefix: tc.prefix, UploadID: tc.id}}
		base := manifest.UploadKey(tc.prefix, tc.id, "")
		assert.Equal(t, tc.want, p.preFilesRoot(base), "prefix %q, upload %q (%s)", tc.prefix, tc.id, base)
	}
}

// TestPreFilesShaped pins the keys below the upload's own root #2312's sweep
// takes for a stopped direct run's from v0.31.0 to v0.43.x: a plain path,
// but for a root name that starts with "manifest.", as the manifests' do.
// The caller takes shard-<n>/ and files/ keys apart.
func TestPreFilesShaped(t *testing.T) {
	for rel, want := range map[string]bool{
		"a.txt":                            true,
		"docs/b.txt":                       true,
		"files":                            true,
		"manifest":                         true,
		"manifesto.txt":                    true,
		"docs/manifest.json":               true,
		"docs/manifest.partial.json":       true,
		"manifest.json":                    false,
		"manifest.json.gz":                 false,
		"manifest.partial.json.gz":         false,
		"manifest.encrypted.json.gz":       false,
		"manifest.json.gz.pre-compact.bak": false,
		"":                                 false,
		"a//b":                             false,
		"/a":                               false,
		"a/":                               false,
		"./a":                              false,
		"a/../b":                           false,
	} {
		assert.Equal(t, want, preFilesShaped(rel), "%q", rel)
	}
}
