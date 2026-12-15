package pipeline

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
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
// its upload's manifest (#2381): the prefix as path.Join cleans it, that path
// with a "./" before it or a "/." after it, and that path with one "//" or
// "/./" between two segments, but for the one typed (review: only the
// cleaned one, for a prefix typed unclean; round 2: none before or after it,
// so a prefix of one segment, and the bucket root, had none).
func TestOtherSpellings(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		want   []string
	}{
		{"", []string{"."}},
		{".", []string{""}},
		{"y", []string{"./y", "y/."}},
		{"y/.", []string{"y", "./y"}},
		{"./y", []string{"y", "y/."}},
		{"x/y", []string{"./x/y", "x/y/.", "x//y", "x/./y"}},
		{"/x/y/", []string{"./x/y", "x/y/.", "x//y", "x/./y"}},
		{"a/b/c", []string{"./a/b/c", "a/b/c/.", "a//b/c", "a/./b/c", "a/b//c", "a/b/./c"}},
		{"x//y", []string{"x/y", "./x/y", "x/y/.", "x/./y"}},
		{"x/./y", []string{"x/y", "./x/y", "x/y/.", "x//y"}},
		{"x/y/.", []string{"x/y", "./x/y", "x//y", "x/./y"}},
		{"top//y/", []string{"top/y", "./top/y", "top/y/.", "top/./y"}},
		{"a//b//c", []string{"a/b/c", "./a/b/c", "a/b/c/.", "a//b/c", "a/./b/c", "a/b//c", "a/b/./c"}},
		{"x/..", []string{"", "."}}, // the bucket root, which a state saved before #2107 can resume to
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
		{name: "complete under x/./y, resumed as x//y", prefix: "x//y",
			objects: []string{"x/./y/uploads/u/" + manifest.ManifestFileNameGZ},
			want:    []string{"refusing to resume upload u under s3://b/x//y: it is complete under s3://b/x/./y,"}},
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
		// Review round 2: a prefix of one segment, and the bucket root, had
		// no other spelling, and none had a "./" before it or a "/." after it.
		{name: "complete under y/., resumed as y", prefix: "y", objects: []string{"y/./uploads/u/" + manifest.ManifestFileNameGZ},
			want: []string{"refusing to resume upload u under s3://b/y: it is complete under s3://b/y/., another spelling"}},
		{name: "complete under ./y, resumed as y", prefix: "y", objects: []string{"./y/uploads/u/" + manifest.ManifestFileNameGZ},
			want: []string{"refusing to resume upload u under s3://b/y: it is complete under s3://b/./y, another spelling"}},
		{name: "complete under top/y/., resumed as top/y", prefix: "top/y",
			objects: []string{"top/y/./uploads/u/" + manifest.ManifestFileNameGZ},
			want:    []string{"refusing to resume upload u under s3://b/top/y: it is complete under s3://b/top/y/., another"}},
		{name: "complete under ., resumed at the bucket root", prefix: "",
			objects: []string{"./uploads/u/" + manifest.ManifestFileNameGZ},
			want:    []string{"refusing to resume upload u under s3://b/: it is complete under s3://b/., another spelling"}},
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

	t.Run("a listing S3 denies is said, and doesn't refuse", func(t *testing.T) {
		f := &fakeSweep{listErr: &smithy.GenericAPIError{Code: "AccessDenied", Message: "list"}}
		var err error
		stderr := captureStderr(t, func() { err = refuseOtherSpelling(context.Background(), cfg("x/y", f)) })
		require.NoError(t, err)
		// Review round 3: in one line, not one a spelling.
		assert.Equal(t, "⚠️  Could not check whether upload u is stored under s3://b/./x/y/uploads/ or "+
			"s3://b/x/y/./uploads/ or s3://b/x//y/uploads/ or s3://b/x/./y/uploads/, other spellings of this prefix "+
			"(api error AccessDenied: list). If it is, resuming it here can store this run's files over its files\n",
			stderr)
	})

	t.Run("a listing S3 denies of one spelling is said as one", func(t *testing.T) {
		f := &fakeSweep{listErr: &smithy.GenericAPIError{Code: "AccessDenied", Message: "list"}}
		var err error
		stderr := captureStderr(t, func() { err = refuseOtherSpelling(context.Background(), cfg("", f)) })
		require.NoError(t, err)
		assert.Equal(t, "⚠️  Could not check whether upload u is stored under s3://b/./uploads/, another spelling of "+
			"this prefix (api error AccessDenied: list). If it is, resuming it here can store this run's files over "+
			"its files\n", stderr)
	})

	// Review: a throttle or a 5xx says nothing of the upload, so it refuses.
	t.Run("a listing that fails otherwise refuses", func(t *testing.T) {
		f := &fakeSweep{listErr: &smithy.GenericAPIError{Code: "SlowDown", Message: "reduce your request rate"}}
		var err error
		stderr := captureStderr(t, func() { err = refuseOtherSpelling(context.Background(), cfg("x/y", f)) })
		require.Error(t, err)
		assert.Empty(t, stderr)
		assert.Contains(t, err.Error(), "refusing to resume upload u under s3://b/x/y: couldn't check whether it is "+
			"stored under s3://b/./x/y/uploads/, another spelling of this prefix that path.Join cleans to the same path "+
			"(api error SlowDown: reduce your request rate).")
		assert.Contains(t, err.Error(), "Nothing was stored; retry")
	})

	t.Run("a ghostship cycle isn't checked", func(t *testing.T) {
		f := &fakeSweep{objects: []types.Object{object("x//y/uploads/u/"+manifest.ManifestFileNameGZ, 1, time.Now())}}
		c := cfg("x/y", f)
		c.SyncCycle = resume.CycleGhostship
		require.NoError(t, refuseOtherSpelling(context.Background(), c))
		assert.Empty(t, f.calls)
	})
}

// TestRefuseNamedResume pins #2381's refusal of a resume under an ID whose
// objects another upload's manifest names, as a version `cargoship dataset
// prune` compacted names a removed version's. Review: a resume that found a
// partial manifest of the upload, as a prune before v0.52.0 left one, wasn't
// checked, and a ghostship cycle's resume wasn't either. Either is only
// warned when the manifests can't all be read: a cycle's writer may not read
// them, and an unreadable manifest is a warning to an interrupted resume.
func TestRefuseNamedResume(t *testing.T) {
	cfg := func(cycle string) *PipelineConfig {
		return &PipelineConfig{S3Bucket: "b", S3Prefix: "p", ResumeUploadID: "u", SyncCycle: cycle}
	}
	names := func(named map[string][]string, err error) otherNames {
		return func(context.Context) (map[string][]string, error) { return named, err }
	}
	named := map[string][]string{"p/uploads/u/files/b.txt": {"B"}, "p/uploads/u/files/a.txt": {"B"},
		"p/uploads/other/x": {"B"}}
	unreadable := errors.New("read the manifest of upload B: AccessDenied")
	for _, tc := range []struct {
		name    string
		cycle   string
		names   otherNames
		partial bool
		want    []string // in the error; none for no refusal
		warned  string   // on stderr
	}{
		{name: "no partial manifest", names: names(named, nil), want: []string{"refusing to resume upload u: none of " +
			"its manifests is stored under s3://b/p/uploads/, but upload B names 2 objects stored under its ID, " +
			"s3://b/p/uploads/u/files/a.txt among them. Most likely it completed, and `cargoship dataset prune` " +
			"removed its manifest and kept what a later version reads. A run under its ID stores its files at those " +
			"keys and then removes what its own manifest doesn't name, so that version would no longer restore. " +
			"Nothing was stored; start a new upload instead, without --resume and --upload-id, and remove any local " +
			"resume state of this upload with `cargoship resume clean u`"}},
		{name: "a partial manifest", names: names(named, nil), partial: true, want: []string{"refusing to resume upload " +
			"u: its partial manifest is stored under s3://b/p/uploads/, but upload B names 2 objects stored under its " +
			"ID, s3://b/p/uploads/u/files/a.txt among them. Most likely it completed, and `cargoship dataset prune` " +
			"removed its final manifest, kept what a later version reads, and left its partial manifest, as a prune " +
			"before v0.52.0 did."}},
		// Review round 2: `cargoship resume <id>` of a cycle passed neither
		// --resume nor --upload-id.
		{name: "a cycle", cycle: resume.CycleGhostship, names: names(named, nil), partial: true,
			want: []string{"refusing to resume upload u: its partial manifest is stored under", "Nothing was stored; " +
				"remove its local resume state with `cargoship resume clean u`, and the agent's next cycle starts afresh"}},
		{name: "a sync", cycle: resume.CycleSync, names: names(named, nil), want: []string{"refusing to resume upload " +
			"u: none of its manifests is stored under", "Nothing was stored; remove its local resume state with " +
			"`cargoship resume clean u`, and the next `cargoship sync` stores a new version"}},
		{name: "none named", names: names(map[string][]string{"p/uploads/other/x": {"B"}}, nil), partial: true},
		{name: "no client", partial: true},
		{name: "unreadable, no partial manifest", names: names(nil, unreadable), want: []string{"refusing to resume " +
			"upload u: none of its manifests is stored under s3://b/p/uploads/, and the manifests stored there " +
			"couldn't all be read", "(read the manifest of upload B: AccessDenied)", "fix the access and retry"}},
		// As a manifest the other checks can't read is a warning (#1759).
		{name: "unreadable, a partial manifest", names: names(nil, unreadable), partial: true,
			warned: "⚠️  Could not read the manifests stored under s3://b/p/uploads/ to check that none names an object " +
				"stored under upload u (read the manifest of upload B: AccessDenied). A version `cargoship dataset " +
				"prune` compacted names the objects of the versions it removed; if one names this upload's, this resume " +
				"can store its files over them, but it removes none of them: once its manifest is stored it reads those " +
				"manifests again, and keeps each object it would remove that one names, or, if they still can't all be " +
				"read, each one, which the budget counts\n"},
		// Review round 2: a sync saves no partial manifest, however much it
		// stored.
		{name: "unreadable, a sync", cycle: resume.CycleSync, names: names(nil, unreadable),
			warned: "⚠️  Could not read the manifests stored under s3://b/p/uploads/ to check that none names an object " +
				"stored under upload u (read the manifest of upload B: AccessDenied). A version `cargoship dataset " +
				"prune` compacted names the objects of the versions it removed; if one names this upload's, this resume " +
				"can store its files over them, but it removes none of them: once its manifest is stored it reads those " +
				"manifests again, and keeps each object it would remove that one names, or, if they still can't all be " +
				"read, each one, which the budget counts\n"},
		{name: "unreadable, a cycle", cycle: resume.CycleGhostship, names: names(nil, unreadable), partial: true,
			warned: "⚠️  Could not read the manifests stored under s3://b/p/uploads/ to check that none names an object " +
				"stored under upload u (read the manifest of upload B: AccessDenied). A version `cargoship dataset " +
				"prune` compacted names the objects of the versions it removed; if one names this upload's, this cycle " +
				"can store its files over them\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			stderr := captureStderr(t, func() { err = refuseNamedResume(context.Background(), cfg(tc.cycle), tc.names, tc.partial) })
			assert.Equal(t, tc.warned, stderr)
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
}

// TestManifestIDs pins how a resume finds the other uploads' manifests: each
// upload once, with whether one of the kind listed is encrypted, so each is
// read in the form it is stored in (#2381 review: four GETs of the encrypted
// names came before the plaintext one).
func TestManifestIDs(t *testing.T) {
	f := &fakeSweep{}
	for _, k := range []string{
		"p/uploads/A/" + manifest.ManifestFileNameGZ,
		"p/uploads/A/files/a.txt",
		"p/uploads/B/" + manifest.EncryptedManifestFileNameGZ,
		"p/uploads/C/" + manifest.PartialManifestFileNameGZ,
		"p/uploads/D/" + manifest.PartialEncryptedManifestFileNameGZ,
		"p/uploads/E/" + manifest.ManifestFileName,
		"p/uploads/E/" + manifest.EncryptedManifestFileName,
	} {
		f.objects = append(f.objects, object(k, 1, time.Now()))
	}
	finals, partials, err := manifestIDs(context.Background(), f, "b", "p")
	require.NoError(t, err)
	assert.Equal(t, []listedManifest{{id: "A"}, {id: "B", encrypted: true}, {id: "E", encrypted: true}}, finals)
	assert.Equal(t, []listedManifest{{id: "C"}, {id: "D", encrypted: true}}, partials)
}

// TestUnderUpload pins the keys a resume keeps of what the other uploads'
// manifests name (#2381 review: it kept every one): those under a root of
// the upload it resumes, under any spelling of the prefix.
func TestUnderUpload(t *testing.T) {
	for key, want := range map[string]bool{
		"uploads/u/files/a.txt":         true,
		"p/uploads/u/files/a.txt":       true,
		"p//uploads/u/shard-0/c.tar":    true,
		"/x/uploads/u/files/a.txt":      true,
		"x/y/uploads/u/files/a.txt":     true,
		"p/uploads/uu/files/a.txt":      false,
		"p/uploads/v/files/a.txt":       false,
		"p/xuploads/u/files/a.txt":      false,
		"p/uploads/v/files/uploads/u/x": true, // a nested root, which the upload's roots don't hold, kept to be safe
	} {
		assert.Equal(t, want, underUpload(key, "u"), key)
	}
}

// TestResumeRoots pins the roots a resume's refusal of a pruned version's ID
// looks in for an object another manifest names (#2381).
func TestResumeRoots(t *testing.T) {
	assert.Equal(t, []string{"p/uploads/u/"}, resumeRoots("p", "u"))
	assert.Equal(t, []string{"p/uploads/u/", "p//uploads/u/"}, resumeRoots("p/", "u"))
	assert.Equal(t, []string{"x//y/uploads/u/", "x/y/uploads/u/files/"}, resumeRoots("x//y", "u"))
}

// TestDeleteReplaced_KeepsWhatAnotherManifestMayName pins #2381 review round
// 2. A resume with a partial manifest that couldn't read the manifests under
// its prefix, as it started, only warns (refuseNamedResume), and its
// deleteReplaced deleted what it left out of its manifest, which a version
// `cargoship dataset prune` compacted may name. It keeps those now, as the
// sweep does (keptNamed): every one, said and counted in Result.Undeleted,
// when the manifests still can't all be read once its manifest is stored,
// and those one names, said and not counted, when they can. The rest are
// deleted, as before.
func TestDeleteReplaced_KeepsWhatAnotherManifestMayName(t *testing.T) {
	chunks := map[string]int64{replacedChunk3: 4096, replacedChunk4: 512}
	held := func() map[string]types.ObjectStorageClass {
		return map[string]types.ObjectStorageClass{"p/" + replacedChunk3: types.ObjectStorageClassStandard,
			"p/" + replacedChunk4: types.ObjectStorageClassStandard}
	}
	run := func(t *testing.T, names otherNames) (*replacedStore, *Result, string) {
		t.Helper()
		store := &replacedStore{held: held()}
		p := replacedPipeline(t, store, "p", "STANDARD", chunks)
		p.names = names
		var stderr string
		_ = captureStdout2004(t, func() { stderr = captureStderr(t, func() { p.deleteReplaced(context.Background()) }) })
		r := &Result{}
		p.addUndeleted(r)
		r.ReplacedDeleted = p.replacedDeleted
		return store, r, stderr
	}

	t.Run("manifests it can't read keep them all", func(t *testing.T) {
		reads := 0
		store, r, stderr := run(t, func(context.Context) (map[string][]string, error) {
			reads++
			return nil, errors.New("read the manifest of upload B: AccessDenied")
		})
		assert.Equal(t, 1, reads)
		assert.Zero(t, store.deletes, "nothing is deleted")
		assert.Len(t, store.held, 2)
		assert.Empty(t, r.ReplacedDeleted)
		assert.Equal(t, ClassTotal{Bytes: 4608, Stored: 4608, Objects: 2, Estimated: true}, r.Undeleted,
			"the budget counts them, as objects the resume couldn't delete")
		assert.Equal(t, "⚠️  Kept 2 stored objects (4.5 KiB) this resume left out of the manifest: the manifests of the "+
			"uploads under s3://b/p/uploads/ couldn't all be read to check that none names them (read the manifest of "+
			"upload B: AccessDenied), and a version `cargoship dataset prune` compacted names the objects of the "+
			"versions it removed. They stay billed; the budget counts them, as it counts an object the resume couldn't "+
			"delete: s3://b/p/"+replacedChunk3+", s3://b/p/"+replacedChunk4+"\n", stderr)
	})

	t.Run("one another manifest names is kept", func(t *testing.T) {
		store, r, stderr := run(t, func(context.Context) (map[string][]string, error) {
			return map[string][]string{"p/" + replacedChunk4: {"B"}}, nil
		})
		assert.Equal(t, 1, store.deletes)
		assert.Equal(t, map[string]types.ObjectStorageClass{"p/" + replacedChunk4: types.ObjectStorageClassStandard},
			store.held, "the one B names is kept")
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Bytes: 4096, Stored: 4096,
			Objects: 1, Estimated: true}}, r.ReplacedDeleted)
		assert.Zero(t, r.Undeleted, "the budget doesn't count B's object")
		assert.Equal(t, "⚠️  Kept 1 stored object (512 B) this resume left out of the manifest: upload B names it, so "+
			"it is its data (#2381). An upload whose manifest `cargoship dataset prune` removed keeps the objects a "+
			"later version reads, and a resume under its ID finds them in its root. Leave it: s3://b/p/"+replacedChunk4+
			"\n", stderr)
	})

	t.Run("none named deletes them all", func(t *testing.T) {
		store, r, stderr := run(t, func(context.Context) (map[string][]string, error) { return map[string][]string{}, nil })
		assert.Empty(t, store.held)
		assert.Equal(t, ClassTotal{Bytes: 4608, Stored: 4608, Objects: 2, Estimated: true},
			r.ReplacedDeleted[types.StorageClassStandard])
		assert.Empty(t, stderr)
	})

	// Review round 3: the read again on a bound of its own, the sweep's. On
	// the save's 30 s, a read of a large dataset outran it: it failed, so
	// every object was kept and counted. TestFinishManifestWrite_
	// BoundsEachDelete pins the deletes' bound after it.
	t.Run("the read has the sweep's bound", func(t *testing.T) {
		store := &replacedStore{held: held()}
		p := replacedPipeline(t, store, "p", "STANDARD", chunks)
		var bound time.Duration
		p.names = func(ctx context.Context) (map[string][]string, error) {
			dl, _ := ctx.Deadline()
			bound = time.Until(dl)
			return map[string][]string{}, nil
		}
		_ = captureStdout2004(t, func() { _ = captureStderr(t, func() { p.deleteReplaced(context.Background()) }) })
		assert.Greater(t, bound, interruptSaveTimeout, "the read has the sweep's bound")
		assert.Empty(t, store.held, "both are deleted")
	})
}

// TestFinishManifestWrite_ASignalEndsTheReadAgain pins the #2417 review. The
// read again of the other manifests (keptReplaced) ignored a signal for up
// to its 2 min bound, and the deletes after it ran 30 s more, so a SIGTERM
// with a grace period, docker stop's 10 s or Kubernetes' 30 s, killed the
// process mid-read or mid-delete, and what it kept never reached the
// budget. A signal ends the read now: every object is kept and counted, as
// for a read that fails, which is safe.
func TestFinishManifestWrite_ASignalEndsTheReadAgain(t *testing.T) {
	store := &replacedStore{held: map[string]types.ObjectStorageClass{"p/" + replacedChunk3: types.ObjectStorageClassStandard,
		"p/" + replacedChunk4: types.ObjectStorageClassStandard}}
	p := replacedPipeline(t, store, "p", "STANDARD", map[string]int64{replacedChunk3: 4096, replacedChunk4: 512})
	p.config.ResumeUploadID = ""
	p.names = func(ctx context.Context) (map[string][]string, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
			return nil, errors.New("the signal didn't end the read")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(100*time.Millisecond, cancel) // the signal
	start := time.Now()
	var stderr string
	_ = captureStdout2004(t, func() { stderr = captureStderr(t, func() { p.finishManifestWrite(ctx) }) })
	assert.Less(t, time.Since(start), 2*time.Second, "the signal ends the read")
	assert.Zero(t, store.deletes, "nothing is deleted")
	r := &Result{}
	p.addUndeleted(r)
	assert.Equal(t, ClassTotal{Bytes: 4608, Stored: 4608, Objects: 2, Estimated: true}, r.Undeleted,
		"each is kept and counted")
	assert.Contains(t, stderr, "⚠️  Kept 2 stored objects (4.5 KiB) this resume left out of the manifest: the "+
		"manifests of the uploads under s3://b/p/uploads/ couldn't all be read to check that none names them "+
		"(context canceled)")
}

// withDeadlines is c, which calls record with the input of each request it
// sends and the time left until its context's deadline.
func withDeadlines(c *s3.Client, record func(in any, left time.Duration)) *s3.Client {
	opts := c.Options()
	opts.APIOptions = append(slices.Clone(opts.APIOptions), func(stack *middleware.Stack) error {
		return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("deadline", func(ctx context.Context,
			in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput,
			middleware.Metadata, error) {
			if dl, ok := ctx.Deadline(); ok {
				record(in.Parameters, time.Until(dl))
			}
			return next.HandleInitialize(ctx, in)
		}), middleware.Before)
	})
	return s3.New(opts)
}

// TestFinishManifestWrite_BoundsEachDelete pins #2381 review round 3. The
// deletes after the final manifest's write shared the save's 30 s bound,
// and deleteReplaced can read the other manifests under the prefix again
// first (keptReplaced), a LIST and a GET of each, which in a dataset of a
// thousand outran it: deleteSkippedObjects then ran on a dead context, and
// left, said and counted each object it would have deleted. Each delete has
// a bound of its own now, deleteReplaced's after its read.
func TestFinishManifestWrite_BoundsEachDelete(t *testing.T) {
	const skippedKey = "p/uploads/u/files/a.txt"
	store := &replacedStore{held: map[string]types.ObjectStorageClass{"p/" + replacedChunk3: types.ObjectStorageClassStandard,
		skippedKey: types.ObjectStorageClassStandard}}
	p := replacedPipeline(t, store, "p", "STANDARD", map[string]int64{replacedChunk3: 4096})
	var mu sync.Mutex
	left := map[string]time.Duration{}
	p.config.S3Client = withDeadlines(p.config.S3Client.(*s3.Client), func(in any, d time.Duration) {
		if del, ok := in.(*s3.DeleteObjectsInput); ok {
			mu.Lock()
			defer mu.Unlock()
			for _, o := range del.Delete.Objects {
				left[aws.ToString(o.Key)] = d
			}
		}
	})
	p.config.ResumeUploadID, p.config.CleanupOnFailure = "", true
	p.skipped = []SkippedFile{{Path: "a.txt", Reason: SkipChanged, object: &skippedObject{key: skippedKey,
		class: types.StorageClassStandard, size: 3}}}
	p.names = func(context.Context) (map[string][]string, error) {
		time.Sleep(time.Second) // a read of a large dataset
		return map[string][]string{}, nil
	}
	_ = captureStdout2004(t, func() { _ = captureStderr(t, func() { p.finishManifestWrite(context.Background()) }) })
	assert.Empty(t, store.held, "both are deleted")
	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, left, skippedKey)
	assert.Greater(t, left[skippedKey], interruptSaveTimeout-500*time.Millisecond,
		"deleteSkippedObjects has a bound of its own")
	require.Contains(t, left, "p/"+replacedChunk3)
	assert.Greater(t, left["p/"+replacedChunk3], interruptSaveTimeout-500*time.Millisecond,
		"so have deleteReplaced's deletes, after its read")
}
