package pipeline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// prefixSweep is fakeSweep whose listings keep to their Prefix, and to
// MaxKeys, as S3's do, and fail with listErr[prefix] for a listing of
// prefix.
type prefixSweep struct {
	*fakeSweep
	listErr map[string]error
}

func (f *prefixSweep) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (
	*s3.ListObjectsV2Output, error) {
	f.calls = append(f.calls, "ListObjectsV2 "+aws.ToString(in.Prefix))
	if err := f.listErr[aws.ToString(in.Prefix)]; err != nil {
		return nil, err
	}
	out := &s3.ListObjectsV2Output{}
	for _, o := range f.objects {
		k := aws.ToString(o.Key)
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) && !slices.Contains(f.deleted, k) {
			out.Contents = append(out.Contents, o)
		}
		if in.MaxKeys != nil && len(out.Contents) == int(*in.MaxKeys) {
			break
		}
	}
	return out, nil
}

// manifestsOf2111 is the prefix StoredUploads.Holding lists root's
// manifest objects by.
func manifestsOf2111(root string) string { return root + "manifest." }

// cleanedSweep2111 is what a stopped direct run before #2052 under x//y left
// in x/y/uploads/u/files/, the files/ root under the prefix cleaned, beside
// what the resume's manifest names, by when started, the resume's start.
func cleanedSweep2111(started time.Time, more ...types.Object) (*prefixSweep, *manifest.Manifest, *Pipeline) {
	before, after := started.Add(-time.Hour), started.Add(time.Second)
	f := &prefixSweep{fakeSweep: &fakeSweep{objects: append([]types.Object{
		object("x//y/uploads/u/files/a.txt", 11, before),                  // the manifest's, as typed
		object("x/y/uploads/u/files/b.txt", 12, before),                   // the manifest's, where the run before #2052 stored it
		object("x/y/uploads/u/files/sub/c.txt", 13, before),               // a stopped run's: no manifest names it
		object("x/y/uploads/u/files/d.txt", 14, before),                   // left out of the manifest: deleteReplaced's
		object("x/y/uploads/u/files/new.txt", 15, after),                  // dated after the resume started
		object("x/y/uploads/u/files//e.txt", 16, before),                  // an empty segment
		object("x/y/uploads/u/files/./f.txt", 17, before),                 // a dot segment
		object("x/y/uploads/u/g.txt", 18, before),                         // not under files/
		object("x/y/uploads/v/files/h.txt", 19, before),                   // another upload's
		object("x/y/uploads/u/files-old/i.txt", 20, before),               // beside files/, not in it
		object("x//y/uploads/u/"+manifest.ManifestFileNameGZ, 21, before), // the resume's own manifest
	}, more...)}}
	m := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "a.txt", S3Key: "x//y/uploads/u/files/a.txt"},
		{Path: "b.txt", S3Key: "x/y/uploads/u/files/b.txt"},
	}}
	p := sweepPipeline(started)
	p.config.S3Prefix = "x//y"
	p.directUploader = &DirectUploaderStage{}
	p.replacedFiles = []manifest.FileEntry{{Path: "d.txt", S3Key: "x/y/uploads/u/files/d.txt", Size: 14}}
	return f, m, p
}

// TestSweepWith_ThePrefixCleaned pins #2111 item 1. A direct upload before
// #2052 to a prefix with an interior "//", or a "." or ".." segment, stored
// its files under the prefix as path.Join cleaned it, x/y/uploads/<id>/files/
// under x//y, apart from its manifest at x//y/uploads/<id>/. A run of it
// stopped before its first partial-manifest save, or after its last, left
// files there that no manifest names, and the sweep listed only the
// upload's own roots: they stayed, billed. The sweep lists that files/ root
// too now, and takes a file there for a stopped run's by #2088 review H1's
// binding: a key with no ".", ".." or empty segment below the root, that no
// manifest names, that this run didn't send nor deleteReplaced handle, dated
// before the resume, in a root that holds no upload's manifest. A cycle
// names and counts it.
func TestSweepWith_ThePrefixCleaned(t *testing.T) {
	started := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	const leftover = "x/y/uploads/u/files/sub/c.txt"
	t.Run("an upload's resume deletes the stopped run's file", func(t *testing.T) {
		f, m, p := cleanedSweep2111(started)
		p.config.Quiet = false
		stdout := captureStdout2004(t, func() {
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			assert.Empty(t, stderr)
		})
		assert.Equal(t, []string{leftover}, f.deleted)
		assert.Equal(t, int64(1), p.swept.Objects)
		assert.Equal(t, int64(13), p.swept.Bytes)
		assert.Contains(t, stdout, "🧹 Removed 1 object (13 B) that a stopped run left under upload u")
		assert.Empty(t, p.undeleted)
	})
	t.Run("a cycle's resume names and counts it", func(t *testing.T) {
		f, m, p := cleanedSweep2111(started)
		p.config.SyncCycle = resume.CycleGhostship
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		t.Log(stderr)
		assert.Empty(t, f.deleted)
		assert.Contains(t, stderr, "1 object (13 B) a stopped cycle stored that no manifest names, which the budget counts")
		assert.Contains(t, stderr, "s3://b/"+leftover)
		for _, k := range []string{"a.txt", "b.txt", "e.txt", "f.txt", "g.txt", "h.txt", "i.txt", "new.txt"} {
			assert.NotContains(t, stderr, k)
		}
		assert.Contains(t, stderr, "1 stored object (14 B) this resume left out of its manifest",
			"deleteReplaced's file is named as before, not as a stopped cycle's")
		assert.Equal(t, int64(2), p.undeleted[types.StorageClassStandard].Objects,
			"the stopped cycle's file is counted, beside deleteReplaced's")
	})
	for _, stored := range []string{manifest.ManifestFileNameGZ, manifest.PartialManifestFileNameGZ,
		manifest.EncryptedManifestFileNameGZ} {
		t.Run("a root that holds "+stored, func(t *testing.T) {
			f, m, p := cleanedSweep2111(started, object("x/y/uploads/u/"+stored, 22, started.Add(-time.Hour)),
				object("x/y/uploads/u/files/a.txt", 11, started.Add(-time.Hour)))
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			assert.Empty(t, f.deleted, "it may be that upload's")
			assert.Empty(t, stderr)
			assert.Empty(t, p.undeleted)
		})
	}
	// The stopped run's copy of a.txt, which the resume stored again under
	// the prefix as typed. S3 holds two objects, and lists both. A store can
	// list both and hold one body, at the key collapsed, as the Substrate
	// emulator does, so deleting the copy would delete the resume's file:
	// nothing tells the two apart, and it is kept. A store that maps keys onto
	// a filesystem holds one object, and lists it at the key collapsed alone.
	resent := object("x/y/uploads/u/files/a.txt", 11, started.Add(-time.Hour))
	const sharedWarning = "⚠️  Kept 1 file (11 B) a stopped %s left in s3://b/x/y/uploads/u/files/, where a direct upload " +
		"before v0.52.0 stored this upload's files, which no manifest names: it has the key, its slashes collapsed, of a " +
		"file this upload stores in s3://b/x//y/uploads/u/files/, and a store can hold the two keys as one object, so " +
		"deleting it could delete this upload's file. S3 holds two objects: there it is a second copy, billed, which you " +
		"can delete. The budget counts it, as it counts an object the resume couldn't delete: s3://b/x/y/uploads/u/files/a.txt\n"
	t.Run("the stopped run's copy of a file the resume stored again, listed apart from it", func(t *testing.T) {
		f, m, p := cleanedSweep2111(started, resent)
		p.config.Quiet = false
		var stderr string
		stdout := captureStdout2004(t, func() {
			stderr = captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		})
		assert.Equal(t, []string{leftover}, f.deleted, "the copy is kept")
		assert.Equal(t, fmt.Sprintf(sharedWarning, "run"), stderr)
		assert.Contains(t, stdout, "🧹 Removed 1 object (13 B)")
		assert.Equal(t, ClassTotal{Bytes: 11, Stored: 11, Objects: 1}, p.undeleted[types.StorageClassStandard],
			"the budget counts it, as one the resume couldn't delete")
	})
	t.Run("the one object a store that maps keys onto a filesystem holds for the two", func(t *testing.T) {
		f, m, p := cleanedSweep2111(started, resent)
		f.objects = slices.DeleteFunc(f.objects, func(o types.Object) bool {
			return aws.ToString(o.Key) == "x//y/uploads/u/files/a.txt"
		})
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Empty(t, stderr)
		assert.Equal(t, []string{leftover}, f.deleted)
		assert.Empty(t, p.undeleted)
	})
	t.Run("a cycle's resume names the copy of a file the resume stored again apart", func(t *testing.T) {
		f, m, p := cleanedSweep2111(started, resent)
		p.config.SyncCycle = resume.CycleGhostship
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Empty(t, f.deleted)
		assert.Contains(t, stderr, fmt.Sprintf(sharedWarning, "cycle"))
		assert.Contains(t, stderr, "1 object (13 B) a stopped cycle stored that no manifest names")
		assert.Equal(t, int64(3), p.undeleted[types.StorageClassStandard].Objects,
			"the copy is counted, beside the stopped cycle's file and deleteReplaced's")
	})
	t.Run("a copy the manifest names as stored, beside the resume's", func(t *testing.T) {
		f, m, p := cleanedSweep2111(started, object("x//y/uploads/u/files/b.txt", 12, started.Add(-time.Hour)))
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Empty(t, stderr)
		assert.Equal(t, []string{leftover}, f.deleted, "b.txt is kept under both roots")
	})
	t.Run("a root whose manifests can't be listed keeps the copy as unchecked", func(t *testing.T) {
		f, m, p := cleanedSweep2111(started, resent)
		f.listErr = map[string]error{manifestsOf2111("x/y/uploads/u/"): errors.New("cargoship-test 2111 denied")}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Empty(t, f.deleted)
		assert.Contains(t, stderr, "⚠️  Kept 2 files (24 B) a stopped run left in s3://b/x/y/uploads/u/files/")
		assert.NotContains(t, stderr, "slashes collapsed")
		assert.Equal(t, int64(2), p.undeleted[types.StorageClassStandard].Objects)
	})
	t.Run("a root whose manifests can't be listed", func(t *testing.T) {
		f, m, p := cleanedSweep2111(started)
		f.listErr = map[string]error{manifestsOf2111("x/y/uploads/u/"): errors.New("cargoship-test 2111 denied")}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		t.Log(stderr)
		assert.Empty(t, f.deleted)
		assert.Contains(t, stderr, "⚠️  Kept 1 file (13 B) a stopped run left in s3://b/x/y/uploads/u/files/, where a "+
			"direct upload before v0.52.0 stored this upload's files, which no manifest names: the resume couldn't check "+
			"whether an upload's manifest is stored in s3://b/x/y/uploads/u/, the root it is in (")
		assert.Contains(t, stderr, "cargoship-test 2111 denied")
		assert.Contains(t, stderr, "s3://b/"+leftover)
		assert.Equal(t, ClassTotal{Bytes: 13, Stored: 13, Objects: 1}, p.undeleted[types.StorageClassStandard],
			"the budget counts it, as one the resume couldn't delete")
	})
	t.Run("a files root that can't be listed", func(t *testing.T) {
		f, m, p := cleanedSweep2111(started)
		f.listErr = map[string]error{"x/y/uploads/u/files/": errors.New("cargoship-test 2111 denied")}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		t.Log(stderr)
		assert.Empty(t, f.deleted)
		assert.Contains(t, stderr, "⚠️  Could not list s3://b/x/y/uploads/u/files/, where a direct upload before "+
			"v0.52.0 stored this upload's files, to remove what a stopped run left there: cargoship-test 2111 denied")
		assert.Empty(t, p.undeleted)
	})
}

// TestSweepWith_APrefixThatCleansToTheBucketRoot pins what #2111 leaves:
// the copies a direct upload before #2052 under a prefix that cleans to the
// bucket root, such as x/.., stored at the bucket root's uploads/<id>/files/
// stay, as #2095 documents. The resume stored each again under the prefix as
// typed, and nothing tells such a copy from a bucket-root upload's; the
// sweep doesn't list that root.
func TestSweepWith_APrefixThatCleansToTheBucketRoot(t *testing.T) {
	started := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	f := &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
		object("x/../uploads/u/files/a.txt", 11, started.Add(-time.Hour)),
		object("uploads/u/files/a.txt", 11, started.Add(-time.Hour)),
		object("uploads/u/files/b.txt", 12, started.Add(-time.Hour)),
	}}}
	m := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a.txt", S3Key: "x/../uploads/u/files/a.txt"}}}
	p := sweepPipeline(started)
	p.config.S3Prefix = "x/.."
	p.directUploader = &DirectUploaderStage{}
	p.sweepWith(context.Background(), f, m)
	assert.Empty(t, f.deleted)
	for _, c := range f.calls {
		require.False(t, strings.HasPrefix(c, "ListObjectsV2 uploads/"), "the bucket root isn't listed: %v", f.calls)
	}
}
