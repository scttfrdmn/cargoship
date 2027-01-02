package pipeline

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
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
// prefix. With page set, a listing gives at most page keys, and the rest
// from its continuation token on, as S3 pages one; pageErr[prefix] fails a
// listing of prefix past its first page.
type prefixSweep struct {
	*fakeSweep
	listErr map[string]error
	page    int
	pageErr map[string]error
}

func (f *prefixSweep) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (
	*s3.ListObjectsV2Output, error) {
	prefix, token := aws.ToString(in.Prefix), aws.ToString(in.ContinuationToken)
	f.calls = append(f.calls, "ListObjectsV2 "+prefix)
	if err := f.listErr[prefix]; err != nil {
		return nil, err
	}
	if err := f.pageErr[prefix]; err != nil && token != "" {
		return nil, err
	}
	var listed []types.Object
	for _, o := range f.objects {
		k := aws.ToString(o.Key)
		if strings.HasPrefix(k, prefix) && !slices.Contains(f.deleted, k) {
			listed = append(listed, o)
		}
	}
	from, _ := strconv.Atoi(token)
	n := len(listed) - from
	if in.MaxKeys != nil {
		n = min(n, int(*in.MaxKeys))
	}
	if f.page > 0 {
		n = min(n, f.page)
	}
	out := &s3.ListObjectsV2Output{Contents: listed[from : from+n]}
	if from+n < len(listed) {
		out.IsTruncated = aws.Bool(true)
		out.NextContinuationToken = aws.String(strconv.Itoa(from + n))
	}
	return out, nil
}

// manifestsOf2111 is the prefix StoredUploads.Holding lists root's
// manifest objects by.
func manifestsOf2111(root string) string { return root + "manifest." }

// cleanedSweep2111 is what a stopped direct run before #2052 under x//y left
// in x/y/uploads/u/files/, the files/ root under the prefix cleaned, beside
// what the resume's manifest names, by when started, the resume's start.
// #2203: a file there S3 dates from the resume's start on is said and
// counted, so one is only in the test of that.
func cleanedSweep2111(started time.Time, more ...types.Object) (*prefixSweep, *manifest.Manifest, *Pipeline) {
	before := started.Add(-time.Hour)
	f := &prefixSweep{fakeSweep: &fakeSweep{objects: append([]types.Object{
		object("x//y/uploads/u/files/a.txt", 11, before),                  // the manifest's, as typed
		object("x/y/uploads/u/files/b.txt", 12, before),                   // the manifest's, where the run before #2052 stored it
		object("x/y/uploads/u/files/sub/c.txt", 13, before),               // a stopped run's: no manifest names it
		object("x/y/uploads/u/files/d.txt", 14, before),                   // left out of the manifest: deleteReplaced's
		object("x/y/uploads/u/files//e.txt", 16, before),                  // an empty segment
		object("x/y/uploads/u/files/./f.txt", 17, before),                 // a dot segment
		object("x/y/uploads/u/g.txt", 18, before),                         // not under files/
		object("x/y/uploads/v/files/h.txt", 19, before),                   // another upload's
		object("x/y/uploads/u/files-old/i.txt", 20, before),               // beside files/, not in it
		object("x//y/uploads/u/"+manifest.ManifestFileNameGZ, 21, before), // the resume's own manifest
	}, more...)}}
	m := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "a.txt", S3Key: "x//y/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "b.txt", S3Key: "x/y/uploads/u/files/b.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
	}}
	p := sweepPipeline(started)
	p.config.S3Prefix = "x//y"
	p.directUploader = &DirectUploaderStage{}
	p.replacedFiles = []manifest.FileEntry{{Path: "d.txt", S3Key: "x/y/uploads/u/files/d.txt", Size: 14, ObjectETag: "e", Mode: new(uint32(0o644))}}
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
		for _, k := range []string{"a.txt", "b.txt", "e.txt", "f.txt", "g.txt", "h.txt", "i.txt"} {
			assert.NotContains(t, stderr, k)
		}
		assert.Contains(t, stderr, "1 stored object (14 B) this resume left out of its manifest",
			"deleteReplaced's file is named as before, not as a stopped cycle's")
		assert.Equal(t, int64(2), p.undeleted[types.StorageClassStandard].Objects,
			"the stopped cycle's file is counted, beside deleteReplaced's")
	})
	// #2203: one S3 dates from the second the resume started on, or not at
	// all, may be a run's that started meanwhile. It is kept, as before, and
	// now said and counted, for an upload's resume and a cycle's.
	for _, cycle := range []string{"", resume.CycleGhostship} {
		t.Run("a file dated from the resume's start on, cycle "+cycle, func(t *testing.T) {
			f, m, p := cleanedSweep2111(started, object("x/y/uploads/u/files/new.txt", 15, started.Add(time.Second)),
				types.Object{Key: aws.String("x/y/uploads/u/files/undated.txt"), Size: aws.Int64(16)})
			p.config.SyncCycle = cycle
			who := "run"
			if cycle != "" {
				who = "cycle"
			}
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			assert.NotContains(t, f.deleted, "x/y/uploads/u/files/new.txt")
			assert.NotContains(t, f.deleted, "x/y/uploads/u/files/undated.txt")
			assert.Contains(t, stderr, "⚠️  Kept 2 objects (31 B) a stopped "+who+" left in s3://b/x/y/uploads/u/files/, "+
				"where a direct upload before v0.52.0 stored this upload's files, which no manifest names: S3 dates them "+
				"from 2026-12-09T12:00:00Z on, the second this resume started by S3's clock, or gives them no date, so "+
				"they may be a run's that started meanwhile.")
			assert.Contains(t, stderr, "s3://b/x/y/uploads/u/files/new.txt, s3://b/x/y/uploads/u/files/undated.txt")
			want := int64(31)
			if cycle != "" {
				want += 13 + 14 // the stopped cycle's file, and deleteReplaced's, which a cycle can't delete
			}
			assert.Equal(t, want, p.undeleted[types.StorageClassStandard].Bytes, "the budget counts them")
		})
	}
	for _, stored := range []string{manifest.ManifestFileNameGZ, manifest.PartialManifestFileNameGZ,
		manifest.EncryptedManifestFileNameGZ} {
		t.Run("a root that holds "+stored, func(t *testing.T) {
			f, m, p := cleanedSweep2111(started, object("x/y/uploads/u/"+stored, 22, started.Add(-time.Hour)),
				object("x/y/uploads/u/files/a.txt", 11, started.Add(-time.Hour)))
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			assert.Empty(t, f.deleted, "it may be that upload's")
			// #2821: or a planted one's, or the stopped run's, as no name
			// tells, so what is kept there is said and booked.
			assert.Equal(t, heldWarning2821("2 files (24 B)", "a stopped run left in s3://b/x/y/uploads/u/files/, "+
				"where a direct upload before v0.52.0 stored this upload's files, which no manifest names",
				"x/y/uploads/u/", leftover+", s3://b/x/y/uploads/u/files/a.txt", true), stderr)
			assert.Equal(t, ClassTotal{Bytes: 24, Stored: 24, Objects: 2}, p.undeleted[types.StorageClassStandard],
				"the budget counts them")
		})
	}
	// The stopped run's copy of a.txt, which the resume stored again under
	// the prefix as typed. S3 holds two objects, and lists both. A store can
	// list both and hold one body, at the key collapsed, as the Substrate
	// emulator did before v0.136.0 (#2142), so deleting the copy would delete
	// the resume's file:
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
	// #2125 delta review L1: the stopped run's copy of a file the resume
	// stored again, in a root below x/y/uploads/u/ that holds no manifest, is
	// shared and nested both. It is said once, as shared, and counted once.
	t.Run("a copy of a file the resume stored again, in a root below that holds no manifest", func(t *testing.T) {
		const copied = "x/y/uploads/u/files/sub/uploads/C/c.txt"
		f, m, p := cleanedSweep2111(started, object("x//y/uploads/u/files/sub/uploads/C/c.txt", 40, started.Add(-time.Hour)),
			object(copied, 40, started.Add(-time.Hour)))
		m.Files = append(m.Files, manifest.FileEntry{Path: "sub/uploads/C/c.txt", S3Key: "x//y/uploads/u/files/sub/uploads/C/c.txt", ObjectETag: "e", Mode: new(uint32(0o644))})
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Equal(t, []string{leftover}, f.deleted)
		assert.Equal(t, strings.NewReplacer("(11 B)", "(40 B)", "files/a.txt\n", "files/sub/uploads/C/c.txt\n").
			Replace(fmt.Sprintf(sharedWarning, "run")), stderr, "one warning, the shared copy's")
		assert.Equal(t, ClassTotal{Bytes: 40, Stored: 40, Objects: 1}, p.undeleted[types.StorageClassStandard],
			"the budget counts it once")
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
			"whether an upload's manifest is stored in a root it is in (list s3://b/x/y/uploads/u/manifest.: ")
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
	m := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a.txt", S3Key: "x/../uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}}}
	p := sweepPipeline(started)
	p.config.S3Prefix = "x/.."
	p.directUploader = &DirectUploaderStage{}
	p.sweepWith(context.Background(), f, m)
	assert.Empty(t, f.deleted)
	for _, c := range f.calls {
		require.False(t, strings.HasPrefix(c, "ListObjectsV2 uploads/"), "the bucket root isn't listed: %v", f.calls)
	}
}

// nested2111 is what a sweep lists in root's files/ beside a stopped run's
// sub/c.txt: upload B, stored at a prefix inside it, with its manifest and a
// chunk, and C's chunk, in an upload root that holds no manifest, which a
// stopped run of a source holding sub/uploads/C/ stored.
func nested2111(root string, at time.Time) []types.Object {
	return []types.Object{
		object(root+"files/sub/uploads/B/"+manifest.ManifestFileNameGZ, 31, at),
		object(root+"files/sub/uploads/B/shard-0/chunk-0000.tar.zst", 32, at),
		object(root+"files/sub/uploads/C/shard-0/chunk-0000.tar.zst", 33, at),
	}
}

// nestedWarning2125 is the line the sweep says on stderr of what it keeps,
// what, as a stopped run's that where says, in an upload root below the
// upload's that holds no manifest (#2125 review B1′); keys names them. It
// may be this upload's own file instead, under a source directory named
// uploads/, which can be deleted (delta review L2).
func nestedWarning2125(what, where, each, they, stays, them, keys string) string {
	file := "file"
	if they != "it" {
		file = "files"
	}
	return "⚠️  Kept " + what + " " + where + ": " + each + " in an upload root below this upload's that holds no " +
		"manifest. An upload stored at a prefix inside this upload's files/ stores its objects in such a root when its " +
		"manifest is under another spelling of that prefix, which S3 keys apart, as x//y is of x/y, so " + they +
		" may be that upload's. Or " + they + " may be this upload's own: a stopped run's " + file + " from under a " +
		"source directory named uploads/, as in wp-content/uploads/2024/05/. If no upload is stored at that prefix, " +
		"you can delete " + them + ". " + stays + " billed; the budget counts " + them + ", as it counts an object the " +
		"resume couldn't delete: s3://b/" + keys + "\n"
}

// heldWarning2821 is the line the sweep says on stderr of what it keeps,
// what, as a stopped run's that where says, in an upload root that holds an
// object named like a manifest, root the first (#2821); keys names them,
// many whether they are more than one.
func heldWarning2821(what, where, root, keys string, many bool) string {
	each, they, stays, them := "it is", "it is", "It stays", "it"
	if many {
		each, they, stays, them = "each is", "they are", "They stay", "them"
	}
	return "⚠️  Kept " + what + " " + where + ": " + each + " in an upload root that holds an object named like a " +
		"manifest, s3://b/" + root + ", which may be another upload's, and no name tells whether " + they + " this " +
		"upload's files or that upload's. Find out whose they are before you remove anything there. " + stays +
		" billed; the budget counts " + them + ", as it counts an object the resume couldn't delete, which errs high " +
		"if they are that upload's: s3://b/" + keys + "\n"
}

// TestSweepWith_AnUploadWhoseManifestIsUnderAnotherSpelling pins #2125
// review B1′. Upload B, stored by a direct run before #2052 at a prefix
// inside this upload's files/, stored its file under the prefix as path.Join
// cleaned it, and its manifest under the prefix as typed, which S3 keys
// apart. Its file is in a root of its own, below this upload's, that holds no
// manifest, and StoredUploads.Holding, asked from the file's key, never looks
// where the manifest is: the sweep deleted the file. It is kept, named and
// counted now, as one whose roots couldn't be checked is. Under the prefix
// cleaned, B under x//y/uploads/u/files/s inherits u's "//": its file is at
// x/y/uploads/u/files/s/uploads/B/files/f.txt, in u's files/ root there, and
// its manifest at x//y/uploads/u/files/s/uploads/B/. Under the upload's own
// root, B's part of the prefix has a "." segment: p/uploads/u/files/s/./t.
func TestSweepWith_AnUploadWhoseManifestIsUnderAnotherSpelling(t *testing.T) {
	started := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	for _, tc := range []struct {
		name     string
		sweep    func() (*prefixSweep, *manifest.Manifest, *Pipeline)
		leftover string // the stopped run's file the sweep deletes
		file     string // B's
		what     string // it, as the sweep keeps it
		where    string
	}{
		{name: "under the prefix cleaned", sweep: func() (*prefixSweep, *manifest.Manifest, *Pipeline) {
			return cleanedSweep2111(started,
				object("x//y/uploads/u/files/s/uploads/B/"+manifest.ManifestFileNameGZ, 31, before),
				object("x/y/uploads/u/files/s/uploads/B/files/f.txt", 34, before))
		}, leftover: "x/y/uploads/u/files/sub/c.txt", file: "x/y/uploads/u/files/s/uploads/B/files/f.txt",
			what: "1 file (34 B)", where: "a stopped run left in s3://b/x/y/uploads/u/files/, where a direct upload " +
				"before v0.52.0 stored this upload's files, which no manifest names"},
		{name: "under the upload's own root", sweep: func() (*prefixSweep, *manifest.Manifest, *Pipeline) {
			f := &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
				object("p/uploads/u/"+manifest.ManifestFileNameGZ, 21, before),
				object("p/uploads/u/files/a.txt", 11, before),
				object("p/uploads/u/files/sub/c.txt", 13, before),
				object("p/uploads/u/files/s/./t/uploads/B/"+manifest.ManifestFileNameGZ, 31, before),
				object("p/uploads/u/files/s/t/uploads/B/files/f.txt", 34, before),
			}}}
			m := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a.txt", S3Key: "p/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}}}
			p := sweepPipeline(started)
			p.config.S3Prefix = "p"
			p.directUploader = &DirectUploaderStage{}
			return f, m, p
		}, leftover: "p/uploads/u/files/sub/c.txt", file: "p/uploads/u/files/s/t/uploads/B/files/f.txt",
			what: "1 object (34 B)", where: "a stopped run left under s3://b/p/uploads/u/, which no manifest names"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, m, p := tc.sweep()
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			assert.Equal(t, []string{tc.leftover}, f.deleted, "B's file and manifest are kept")
			assert.Equal(t, nestedWarning2125(tc.what, tc.where, "it is", "it", "It stays", "it", tc.file), stderr)
			assert.Equal(t, ClassTotal{Bytes: 34, Stored: 34, Objects: 1}, p.undeleted[types.StorageClassStandard],
				"the budget counts it, as one the resume couldn't delete")
		})
	}
	// Delta review L2: a stopped run's own file from under a source directory
	// named uploads/ is in such a root too. It is kept, and the line says it
	// may be this upload's own, which can be deleted.
	t.Run("a file of this upload's from under a source directory named uploads/", func(t *testing.T) {
		const gone = "p/uploads/u/files/wp-content/uploads/2024/05/gone.jpg"
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object("p/uploads/u/"+manifest.ManifestFileNameGZ, 21, before),
			object("p/uploads/u/files/a.txt", 11, before),
			object(gone, 9, before),
		}}}
		m := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a.txt", S3Key: "p/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}}}
		p := sweepPipeline(started)
		p.config.S3Prefix = "p"
		p.directUploader = &DirectUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Empty(t, f.deleted)
		assert.Equal(t, nestedWarning2125("1 object (9 B)", "a stopped run left under s3://b/p/uploads/u/, which no "+
			"manifest names", "it is", "it", "It stays", "it", gone), stderr)
		assert.Equal(t, ClassTotal{Bytes: 9, Stored: 9, Objects: 1}, p.undeleted[types.StorageClassStandard])
	})
}

// TestSweepWith_AnUploadStoredInsideFiles pins #2125 review B1, and the same
// shape under the upload's own root (#2004). An upload stored at a prefix
// inside files/, B at …/files/sub/uploads/B/, is in a root of its own, which
// holds its manifest. The sweep asked StoredUploads.Holding of the first
// key's roots alone under the prefix cleaned, and of none under the upload's
// own root, so it deleted B's manifest and chunk. Each key's roots are asked
// now; under the upload's own root, only those below it, which holds the
// upload's own manifest. C's root holds none, so its chunk was swept as a
// stopped run's file. Review B1′: it may be the object of an upload whose
// manifest is under another spelling of its prefix, so it is kept, named
// and counted (nestedWarning2125).
func TestSweepWith_AnUploadStoredInsideFiles(t *testing.T) {
	started := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	ownRoot := func(prefix string) (*prefixSweep, *manifest.Manifest, *Pipeline) {
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: append([]types.Object{
			object(prefix+"/uploads/u/"+manifest.ManifestFileNameGZ, 21, before), // the resume's own manifest
			object(prefix+"/uploads/u/files/a.txt", 11, before),                  // the manifest's
			object(prefix+"/uploads/u/files/sub/c.txt", 13, before),              // a stopped run's
		}, nested2111(prefix+"/uploads/u/", before)...)}}
		m := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a.txt", S3Key: prefix + "/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}}}
		p := sweepPipeline(started)
		p.config.S3Prefix = prefix
		p.directUploader = &DirectUploaderStage{}
		return f, m, p
	}
	cleaned := func() (*prefixSweep, *manifest.Manifest, *Pipeline) {
		return cleanedSweep2111(started, nested2111("x/y/uploads/u/", before)...)
	}
	const chunkC = "files/sub/uploads/C/shard-0/chunk-0000.tar.zst"
	ownWhere := func(who, root string) string {
		return "a stopped " + who + " left under s3://b/" + root + ", which no manifest names"
	}
	cleanedWhere := "a stopped run left in s3://b/x/y/uploads/u/files/, where a direct upload before v0.52.0 " +
		"stored this upload's files, which no manifest names"
	// #2821: under the prefix cleaned, B's are kept, as before, and said and
	// booked: no name tells whose they are.
	heldB := heldWarning2821("2 files (63 B)", cleanedWhere, "x/y/uploads/u/files/sub/uploads/B/",
		"x/y/uploads/u/files/sub/uploads/B/"+manifest.ManifestFileNameGZ+
			", s3://b/x/y/uploads/u/files/sub/uploads/B/shard-0/chunk-0000.tar.zst", true)
	for _, tc := range []struct {
		name  string
		sweep func() (*prefixSweep, *manifest.Manifest, *Pipeline)
		root  string // where B is stored
		page  int
		kept  string // C's chunk is kept, said so, and under the prefix cleaned, B's
		// booked is what the budget counts: C's chunk, and under the prefix
		// cleaned, B's objects.
		booked ClassTotal
	}{
		{name: "under the prefix cleaned", root: "x/y/uploads/u/", sweep: cleaned,
			kept: nestedWarning2125("1 file (33 B)", cleanedWhere, "it is", "it", "It stays", "it",
				"x/y/uploads/u/"+chunkC) + heldB, booked: ClassTotal{Bytes: 96, Stored: 96, Objects: 3}},
		{name: "under the prefix cleaned, paged", root: "x/y/uploads/u/", page: 2, sweep: cleaned,
			kept: nestedWarning2125("1 file (33 B)", cleanedWhere, "it is", "it", "It stays", "it",
				"x/y/uploads/u/"+chunkC) + heldB, booked: ClassTotal{Bytes: 96, Stored: 96, Objects: 3}},
		{name: "under the upload's own root", root: "p/uploads/u/",
			sweep: func() (*prefixSweep, *manifest.Manifest, *Pipeline) { return ownRoot("p") },
			kept: nestedWarning2125("1 object (33 B)", ownWhere("run", "p/uploads/u/"), "it is", "it", "It stays", "it",
				"p/uploads/u/"+chunkC)},
		{name: "under the upload's own root, paged", root: "p/uploads/u/", page: 2,
			sweep: func() (*prefixSweep, *manifest.Manifest, *Pipeline) { return ownRoot("p") },
			kept: nestedWarning2125("1 object (33 B)", ownWhere("run", "p/uploads/u/"), "it is", "it", "It stays", "it",
				"p/uploads/u/"+chunkC)},
		{name: "under the upload's own root, a prefix with an interior //", root: "x//y/uploads/u/",
			sweep: func() (*prefixSweep, *manifest.Manifest, *Pipeline) { return ownRoot("x//y") },
			kept: nestedWarning2125("1 object (33 B)", ownWhere("run", "x//y/uploads/u/"), "it is", "it", "It stays", "it",
				"x//y/uploads/u/"+chunkC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, m, p := tc.sweep()
			f.page = tc.page
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			assert.Equal(t, tc.kept, stderr, "C's chunk is kept and said, and B's under the prefix cleaned alone")
			assert.Equal(t, []string{tc.root + "files/sub/c.txt"}, f.deleted,
				"B's manifest and chunk are kept: B's root holds its manifest; C's chunk is kept: its root holds none")
			assert.Contains(t, f.calls, "ListObjectsV2 "+tc.root+"files/sub/uploads/B/manifest.")
			booked := tc.booked
			if booked == (ClassTotal{}) {
				booked = ClassTotal{Bytes: 33, Stored: 33, Objects: 1}
			}
			assert.Equal(t, booked, p.undeleted[types.StorageClassStandard],
				"the budget counts what is kept, as one the resume couldn't delete")
		})
	}
	t.Run("a cycle's resume names none of B's", func(t *testing.T) {
		f, m, p := ownRoot("p")
		p.config.SyncCycle = resume.CycleGhostship
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Contains(t, stderr, nestedWarning2125("1 object (33 B)", ownWhere("cycle", "p/uploads/u/"), "it is", "it",
			"It stays", "it", "p/uploads/u/"+chunkC))
		assert.Contains(t, stderr, "1 object (13 B) a stopped cycle stored that no manifest names")
		assert.NotContains(t, stderr, "uploads/B/")
		assert.Equal(t, int64(2), p.undeleted[types.StorageClassStandard].Objects, "c.txt and C's chunk")
	})
	t.Run("an ordinary key asks nothing under the upload's own root", func(t *testing.T) {
		f, m, p := ownRoot("p")
		f.objects = f.objects[:3]
		p.sweepWith(context.Background(), f, m)
		assert.Equal(t, []string{"p/uploads/u/files/sub/c.txt"}, f.deleted)
		assert.NotContains(t, f.calls, "ListObjectsV2 p/uploads/u/manifest.",
			"the upload's own root holds its manifest, which leaves its own objects to the sweep")
	})
	// A root that can't be checked keeps every key a check was asked of, and
	// nothing more is asked: under the upload's own root, those in a root
	// below it; under the prefix cleaned, every one.
	for _, tc := range []struct {
		name    string
		sweep   func() (*prefixSweep, *manifest.Manifest, *Pipeline)
		root    string
		deleted []string
		kept    string
		objects int64
	}{
		{name: "the upload's own root", sweep: func() (*prefixSweep, *manifest.Manifest, *Pipeline) {
			return ownRoot("p")
		}, root: "p/uploads/u/", deleted: []string{"p/uploads/u/files/sub/c.txt"},
			kept: "⚠️  Kept 3 objects (96 B) a stopped run left under s3://b/p/uploads/u/, which no manifest names: ", objects: 3},
		{name: "the prefix cleaned", sweep: cleaned, root: "x/y/uploads/u/",
			kept: "⚠️  Kept 4 files (109 B) a stopped run left in s3://b/x/y/uploads/u/files/, where a direct upload " +
				"before v0.52.0 stored this upload's files, which no manifest names: ", objects: 4},
	} {
		t.Run("a root below "+tc.name+" that can't be listed", func(t *testing.T) {
			f, m, p := tc.sweep()
			f.listErr = map[string]error{tc.root + "files/sub/uploads/B/manifest.": errors.New("cargoship-test 2125 denied")}
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			t.Log(stderr)
			assert.Equal(t, tc.deleted, f.deleted)
			assert.Contains(t, stderr, tc.kept+"the resume couldn't check whether an upload's manifest is stored in "+
				"a root they are in (list s3://b/"+tc.root+"files/sub/uploads/B/manifest.: cargoship-test 2125 denied)")
			assert.Contains(t, stderr, "s3://b/"+tc.root+"files/sub/uploads/C/shard-0/chunk-0000.tar.zst")
			assert.Equal(t, 1, strings.Count(strings.Join(f.calls, "\n"), "uploads/B/manifest."), "it is asked once")
			assert.Equal(t, tc.objects, p.undeleted[types.StorageClassStandard].Objects, "the budget counts them")
		})
	}
	t.Run("a page of the root that can't be listed", func(t *testing.T) {
		f, m, p := cleaned()
		f.page, f.pageErr = 2, map[string]error{"x/y/uploads/u/files/": errors.New("cargoship-test 2125 page denied")}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Empty(t, f.deleted)
		assert.Contains(t, stderr, "⚠️  Could not list s3://b/x/y/uploads/u/files/, where a direct upload before "+
			"v0.52.0 stored this upload's files, to remove what a stopped run left there: ")
		assert.Contains(t, stderr, "cargoship-test 2125 page denied")
	})
}

// TestSweepUploads_ThePrefixCleaned pins #2125 review L1. The direct
// uploader stores a large file by multipart, so a run before #2052 under
// x//y that stopped while it stored one left the upload open in
// x/y/uploads/<id>/files/, which the sweep didn't list: its parts stayed,
// billed, named nowhere. It aborts one there under the binding it deletes a
// file there by: initiated before the run, quiet for the quiet period, a key
// with no ".", ".." or empty segment below the root, in no root that holds an
// upload's manifest. Under the upload's own root, one in a root below it that
// holds one is left too.
func TestSweepUploads_ThePrefixCleaned(t *testing.T) {
	now := time.Now()
	started := now.Add(-time.Minute)
	old := now.Add(-time.Hour)
	sweep := func(more ...types.Object) (*prefixSweep, *Pipeline) {
		f := &prefixSweep{fakeSweep: &fakeSweep{
			objects: append([]types.Object{
				object("x//y/uploads/u/"+manifest.ManifestFileNameGZ, 21, old),
				object("x/y/uploads/u/files/sub/uploads/B/"+manifest.ManifestFileNameGZ, 31, old),
				object("x//y/uploads/u/files/sub/uploads/B/"+manifest.ManifestFileNameGZ, 31, old),
			}, more...),
			uploads: []types.MultipartUpload{
				mpu("x//y/uploads/u/files/own.bin", "own", old),
				mpu("x//y/uploads/u/files/sub/uploads/B/shard-0/chunk-0000.tar.zst", "own-nested", old),
				mpu("x/y/uploads/u/files/big.bin", "cleaned", old),
				mpu("x/y/uploads/u/files/late.bin", "late", now),
				mpu("x/y/uploads/u/files/./dot.bin", "dot", old),
				mpu("x/y/uploads/u/files/sub/uploads/B/shard-0/chunk-0000.tar.zst", "nested", old),
				mpu("x/y/uploads/v/files/h.bin", "other", old),
				// In a root below that holds no manifest: aborted, as before #2125 review B1′.
				mpu("x//y/uploads/u/files/sub/uploads/C/shard-0/chunk-0000.tar.zst", "own-unheld", old),
				mpu("x/y/uploads/u/files/sub/uploads/C/shard-0/chunk-0000.tar.zst", "cleaned-unheld", old),
			},
			parts: map[string][]types.Part{"cleaned": {part(5, old)}, "own": {part(7, old)},
				"own-unheld": {part(3, old)}, "cleaned-unheld": {part(2, old)}, "nested": {part(4, old)}},
		}}
		p := sweepPipeline(started)
		p.config.S3Prefix = "x//y"
		return f, p
	}
	t.Run("one a stopped run left there is aborted", func(t *testing.T) {
		f, p := sweep()
		stderr := captureStderr(t, func() { p.sweepUploads(context.Background(), f, p.sweepRoots(), started) })
		assert.Equal(t, []string{"own", "own-unheld", "cleaned", "cleaned-unheld"}, f.aborted)
		assert.Equal(t, SweepTotal{Uploads: 4, UploadBytes: 17}, p.swept)
		// #2203: the one started after the resume is left, as before, and now
		// said and counted. #2821: so is the one in B's root under the prefix
		// cleaned, which holds an object named like a manifest.
		assert.Equal(t, 2, strings.Count(stderr, "⚠️"), stderr)
		assert.Contains(t, stderr, "⚠️  Left the multipart upload of s3://b/x/y/uploads/u/files/late.bin: S3 dates its "+
			"start from "+started.UTC().Format(time.RFC3339)+" on, the second this resume started by S3's clock")
		assert.Contains(t, stderr, "⚠️  Left the multipart upload of s3://b/x/y/uploads/u/files/sub/uploads/B/shard-0/"+
			"chunk-0000.tar.zst, which a stopped run may have left open: it is in an upload root that holds an object "+
			"named like a manifest, s3://b/x/y/uploads/u/files/sub/uploads/B/, which may be another upload's, and no "+
			"name tells whose it is. S3 bills its parts until it is aborted; the budget counts them\n")
		assert.Equal(t, ClassTotal{Bytes: 4, Stored: 4, Estimated: true}, p.undeleted[types.StorageClassStandard],
			"the late one has no part, and B's has 4 B")
	})
	t.Run("a root there that holds a manifest keeps it", func(t *testing.T) {
		f, p := sweep(object("x/y/uploads/u/"+manifest.ManifestFileNameGZ, 22, old))
		p.sweepUploads(context.Background(), f, p.sweepRoots(), started)
		assert.Equal(t, []string{"own", "own-unheld"}, f.aborted)
		// #2821: and counts each upload it leaves there.
		assert.Equal(t, ClassTotal{Bytes: 11, Stored: 11, Estimated: true}, p.undeleted[types.StorageClassStandard],
			"big.bin's 5 B, B's 4 B, C's 2 B, and late.bin's none")
	})
	t.Run("a root there whose manifests can't be listed", func(t *testing.T) {
		f, p := sweep()
		f.listErr = map[string]error{"x/y/uploads/u/manifest.": errors.New("cargoship-test 2125 denied")}
		stderr := captureStderr(t, func() { p.sweepUploads(context.Background(), f, p.sweepRoots(), started) })
		assert.Equal(t, []string{"own", "own-unheld"}, f.aborted)
		assert.Contains(t, stderr, "⚠️  Left the multipart upload of s3://b/x/y/uploads/u/files/big.bin, which a stopped "+
			"run may have left open: the resume couldn't check whether an upload's manifest is stored in a root it is in (")
		assert.Contains(t, stderr, "cargoship-test 2125 denied")
		assert.Equal(t, ClassTotal{Bytes: 11, Stored: 11, Estimated: true}, p.undeleted[types.StorageClassStandard],
			"the budget counts their parts")
	})
}
