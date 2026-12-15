package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSweepNamed_KeepsWhatAnotherUploadsManifestNames pins #2381's sweep.
// A stopped run's objects are those under the upload's root that its own
// manifest doesn't name, and the sweep deleted each, though another
// upload's manifest named it: a version `cargoship dataset prune` compacted
// names the objects of the versions it removed, which a resume under such a
// version's ID finds in its root. Such an object is kept and said now, and
// not counted, as it isn't a stopped run's; when the manifests can't all be
// read, every object is kept, said and counted, as one the sweep couldn't
// check is. Nothing is read when nothing is left to take.
func TestSweepNamed_KeepsWhatAnotherUploadsManifestNames(t *testing.T) {
	started := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	objects := func() []types.Object {
		return []types.Object{
			object("p/uploads/u/files/b.txt", 11, before),             // B names it
			object("p/uploads/u/shard-0/chunk-1.tar.zst", 13, before), // B and C name it
			object("p/uploads/u/files/left", 200, before),             // a stopped run's
		}
	}
	reads := 0
	names := func(named map[string][]string, err error) otherNames {
		return func(context.Context) (map[string][]string, error) {
			reads++
			return named, err
		}
	}
	named := map[string][]string{"p/uploads/u/files/b.txt": {"B"}, "p/uploads/u/shard-0/chunk-1.tar.zst": {"C", "B"},
		"p/uploads/other/x": {"B"}}

	t.Run("a resume keeps and says them", func(t *testing.T) {
		f := &fakeSweep{objects: objects()}
		p := sweepPipeline(started)
		stderr := captureStderr(t, func() { p.sweepNamed(context.Background(), f, &manifest.Manifest{}, names(named, nil)) })
		assert.Equal(t, []string{"p/uploads/u/files/left"}, f.deleted)
		assert.Equal(t, int64(1), p.swept.Objects)
		assert.Empty(t, p.undeleted, "not counted: they are the other uploads' data")
		assert.Equal(t, "⚠️  Kept 2 objects (24 B) under s3://b/p/uploads/u/ that this upload's manifest doesn't name: "+
			"uploads B, C name them, so they are their data, not what a stopped run left (#2381). An upload whose "+
			"manifest `cargoship dataset prune` removed keeps the objects a later version reads, and a resume under its "+
			"ID finds them in its root. Leave them: s3://b/p/uploads/u/files/b.txt, "+
			"s3://b/p/uploads/u/shard-0/chunk-1.tar.zst\n", stderr)
	})

	t.Run("one, which one upload names", func(t *testing.T) {
		f := &fakeSweep{objects: objects()[:1]}
		p := sweepPipeline(started)
		stderr := captureStderr(t, func() { p.sweepNamed(context.Background(), f, &manifest.Manifest{}, names(named, nil)) })
		assert.Empty(t, f.deleted)
		assert.Contains(t, stderr, "⚠️  Kept 1 object (11 B) under s3://b/p/uploads/u/ that this upload's manifest "+
			"doesn't name: upload B names it, so it is its data, not what a stopped run left (#2381).")
		assert.Contains(t, stderr, "Leave it: s3://b/p/uploads/u/files/b.txt\n")
	})

	t.Run("a cycle keeps them out of what it says it left", func(t *testing.T) {
		f := &fakeSweep{objects: objects()}
		p := sweepPipeline(started)
		p.config.SyncCycle = resume.CycleGhostship
		p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepNamed(context.Background(), f, &manifest.Manifest{}, names(named, nil)) })
		assert.Equal(t, []string{"ListObjectsV2"}, f.calls)
		assert.Contains(t, stderr, "that this upload's manifest doesn't name: uploads B, C name them, so they are their "+
			"data, not what a stopped cycle left (#2381).")
		assert.Contains(t, stderr, "⚠️  This writer's role can't delete, by design, what upload u leaves under "+
			"s3://b/p/uploads/u/: 1 object (200 B) a stopped cycle stored that no manifest names, which the budget "+
			"counts. It stays billed; a role with s3:DeleteObject can delete it: s3://b/p/uploads/u/files/left\n")
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 200, Stored: 200}},
			p.undeleted, "only the stopped cycle's object is counted")
	})

	t.Run("manifests it couldn't read", func(t *testing.T) {
		f := &fakeSweep{objects: objects()}
		p := sweepPipeline(started)
		stderr := captureStderr(t, func() {
			p.sweepNamed(context.Background(), f, &manifest.Manifest{}, names(nil, errors.New("read the manifest of upload B: AccessDenied")))
		})
		assert.Empty(t, f.deleted, "nothing is deleted that another upload's manifest may name")
		assert.Zero(t, p.swept)
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 3, Bytes: 224, Stored: 224}},
			p.undeleted, "each is counted, as an object the sweep couldn't check is")
		assert.Contains(t, stderr, "⚠️  Kept 3 objects (224 B) a stopped run may have left under s3://b/p/uploads/u/: the "+
			"manifests of the uploads under s3://b/p/uploads/ couldn't all be read to check that none names them (read "+
			"the manifest of upload B: AccessDenied), and a version `cargoship dataset prune` compacted names the "+
			"objects of the versions it removed. They stay billed; the budget counts them, as it counts an object the "+
			"resume couldn't delete: s3://b/p/uploads/u/files/b.txt, ")
	})

	t.Run("nothing to take reads no manifest", func(t *testing.T) {
		reads = 0
		f := &fakeSweep{objects: []types.Object{object("p/uploads/u/files/b.txt", 11, started)}} // kept for its date
		p := sweepPipeline(started)
		_ = captureStderr(t, func() { p.sweepNamed(context.Background(), f, &manifest.Manifest{}, names(named, nil)) })
		assert.Zero(t, reads)
		assert.Empty(t, f.deleted)
	})
}

// TestOtherSpellings pins the spellings of a prefix a resume looks under for
// its upload's manifest (#2381): the prefix as path.Join cleans it, or, for
// one it leaves as it is, each with one "//" or "/./" between two segments.
func TestOtherSpellings(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		want   []string
	}{
		{"", nil},
		{"y", nil},
		{"x/y", []string{"x//y", "x/./y"}},
		{"/x/y/", []string{"x//y", "x/./y"}},
		{"a/b/c", []string{"a//b/c", "a/./b/c", "a/b//c", "a/b/./c"}},
		{"x//y", []string{"x/y"}},
		{"x/./y", []string{"x/y"}},
		{"x/..", []string{""}}, // the bucket root, which a state saved before #2107 can resume to
		{"x/../..", nil},
	} {
		assert.Equal(t, tc.want, otherSpellings(tc.prefix), tc.prefix)
	}
}

// TestRefuseOtherSpelling pins #2381's second route: a resume under one
// spelling of a prefix, of an upload whose manifest is stored under another
// that path.Join cleans to the same path, is refused before it stores
// anything. The check that refuses resuming a completed upload looked only
// under the prefix as the run spells it.
func TestRefuseOtherSpelling(t *testing.T) {
	cfg := func(prefix string, f *fakeSweep) *PipelineConfig {
		return &PipelineConfig{S3Client: f, S3Bucket: "b", S3Prefix: prefix, ResumeUploadID: "u"}
	}
	for _, tc := range []struct {
		name, prefix string
		objects      []string
		want         []string // in the error; none for no refusal
	}{
		{name: "complete under x//y", prefix: "x/y", objects: []string{"x//y/uploads/u/" + manifest.ManifestFileNameGZ},
			want: []string{"refusing to resume upload u under s3://b/x/y: it is complete under s3://b/x//y, another " +
				"spelling of this prefix that path.Join cleans to the same path (its manifest is " +
				"s3://b/x//y/uploads/u/manifest.json.gz)", "start a new upload instead, without --resume and --upload-id"}},
		{name: "complete under x/y, resumed as x//y", prefix: "x//y",
			objects: []string{"x/y/uploads/u/" + manifest.EncryptedManifestFileNameGZ},
			want:    []string{"refusing to resume upload u under s3://b/x//y: it is complete under s3://b/x/y,"}},
		{name: "at the legacy location", prefix: "x/y", objects: []string{"x/./y//uploads/u/" + manifest.ManifestFileName},
			want: []string{"it is complete under s3://b/x/./y,", "(its manifest is s3://b/x/./y//uploads/u/manifest.json)"}},
		{name: "started under x//y", prefix: "x/y", objects: []string{"x//y/uploads/u/" + manifest.PartialManifestFileNameGZ},
			want: []string{"refusing to resume upload u under s3://b/x/y: it was started under s3://b/x//y, another " +
				"spelling", "(its partial manifest is s3://b/x//y/uploads/u/manifest.partial.json.gz)",
				"resume it under s3://b/x//y, the prefix it was started with"}},
		{name: "a final manifest before a partial one", prefix: "x/y", objects: []string{
			"x//y/uploads/u/" + manifest.PartialManifestFileNameGZ, "x//y//uploads/u/" + manifest.ManifestFileNameGZ},
			want: []string{"it is complete under s3://b/x//y,"}},
		{name: "none", prefix: "x/y", objects: []string{
			"x/y/uploads/u/" + manifest.ManifestFileNameGZ, // the prefix as typed: refuseCompletedResume's
			"x//y/uploads/other/" + manifest.ManifestFileNameGZ, "x//y/uploads/u/files/manifest.json.gz",
			"x//y/uploads/u/manifest.txt"}},
		{name: "a one-segment prefix", prefix: "y", objects: []string{"y//uploads/u/" + manifest.ManifestFileNameGZ}},
		{name: "complete at the bucket root, resumed as x/..", prefix: "x/..",
			objects: []string{"uploads/u/" + manifest.ManifestFileNameGZ},
			want:    []string{"refusing to resume upload u under s3://b/x/..: it is complete under s3://b/, another spelling"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSweep{}
			for _, k := range tc.objects {
				f.objects = append(f.objects, object(k, 1, time.Now()))
			}
			err := refuseOtherSpelling(context.Background(), cfg(tc.prefix, f))
			if len(tc.want) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
		})
	}

	t.Run("a listing that fails is said, and doesn't refuse", func(t *testing.T) {
		f := &fakeSweep{listErr: errors.New("AccessDenied: list")}
		var err error
		stderr := captureStderr(t, func() { err = refuseOtherSpelling(context.Background(), cfg("x/y", f)) })
		require.NoError(t, err)
		assert.Equal(t, 2, strings.Count(stderr, "\n"), stderr)
		assert.Contains(t, stderr, "⚠️  Could not check whether upload u is stored under s3://b/x//y/uploads/, another "+
			"spelling of this prefix (AccessDenied: list). If it is, resuming it here can store this run's files over "+
			"its files\n")
		assert.Contains(t, stderr, "s3://b/x/./y/uploads/")
	})

	t.Run("a ghostship cycle isn't checked", func(t *testing.T) {
		f := &fakeSweep{objects: []types.Object{object("x//y/uploads/u/"+manifest.ManifestFileNameGZ, 1, time.Now())}}
		c := cfg("x/y", f)
		c.SyncCycle = resume.CycleGhostship
		require.NoError(t, refuseOtherSpelling(context.Background(), c))
		assert.Empty(t, f.calls)
	})
}

// TestResumeRoots pins the roots a resume's refusal of a pruned version's ID
// looks in for an object another manifest names (#2381).
func TestResumeRoots(t *testing.T) {
	assert.Equal(t, []string{"p/uploads/u/"}, resumeRoots("p", "u"))
	assert.Equal(t, []string{"p/uploads/u/", "p//uploads/u/"}, resumeRoots("p/", "u"))
	assert.Equal(t, []string{"x//y/uploads/u/", "x/y/uploads/u/files/"}, resumeRoots("x//y", "u"))
}
