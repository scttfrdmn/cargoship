package pipeline

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestSweepWith_KeepsAndReportsTheCopiesADirectRunBefore1020Left pins
// #2312. A direct upload from v0.31.0 to v0.43.x stored each file at
// uploads/<id>/<path>, with no files/ segment (#1020), and saved no partial
// manifest, so its resume stores every file again. The stopped run's copies
// stayed, billed, named by no manifest, and said nowhere: the sweep looked
// only at shard-<n>/ and files/ keys. It deletes none of them, since nothing
// ties them to this resume's source (a wrong --upload-id on a host with no
// state), or tells them from a run of that release still storing the upload
// (review round 2). It says them on stderr, by count and bytes by class,
// writes their keys to a file, and counts them in Result.LegacyKept, which
// the budget doesn't book. It leaves out a root name that starts with
// "manifest.", a key with an empty or dot segment, and one in an upload root
// below that holds a manifest; one in such a root that holds none is kept
// and named apart. A ghostship cycle reports them the same way.
func TestSweepWith_KeepsAndReportsTheCopiesADirectRunBefore1020Left(t *testing.T) {
	started := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	m := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "/src/a.txt", S3Key: "p/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "/src/docs/b.txt", S3Key: "p/uploads/u/files/docs/b.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "/src/files", S3Key: "p/uploads/u/files/files", ObjectETag: "e", Mode: new(uint32(0o644))},
	}}
	objects := []types.Object{
		object("p/uploads/u/files/a.txt", 1, before),                              // the manifest's
		object("p/uploads/u/files/docs/b.txt", 1, before),                         // the manifest's
		object("p/uploads/u/files/files", 1, before),                              // the manifest's
		object("p/uploads/u/"+manifest.ManifestFileNameGZ, 1, before),             // the manifest
		object("p/uploads/u/a.txt", 10, before),                                   // the stopped run's copy of a.txt
		glacierIR("p/uploads/u/docs/b.txt", 20, before),                           // and of docs/b.txt, in GLACIER_IR
		object("p/uploads/u/files", 30, before),                                   // and of a root file named files
		object("p/uploads/u/manifesto.txt", 40, before),                           // a root file whose name starts manifest
		object("p/uploads/u/docs/manifest.json", 50, before),                      // a manifest.json below the root
		object("p/uploads/u/gone.txt", 60, started),                               // of any date
		object("p/uploads/u/line\nbreak.txt", 5, before),                          // a key with a line break
		object("p/uploads/u/wp/uploads/2024/x.jpg", 15, before),                   // in an upload root below that holds none
		object("p/uploads/u/manifest.json", 70, before),                           // a root manifest. name: left
		object("p/uploads/u/", 0, before),                                         // the root's own key
		object("p/uploads/u/a//b.txt", 80, before),                                // an empty segment
		object("p/uploads/u/./c.txt", 90, before),                                 // a dot segment
		object("p/uploads/u/s/uploads/B/d.txt", 100, before),                      // in an upload root below that holds
		object("p/uploads/u/s/uploads/B/"+manifest.ManifestFileNameGZ, 1, before), // its manifest
		object("p/uploads/other/e.txt", 110, before),                              // another upload's
		object("p/uploads/u/shard-0/chunk-9.tar.zst", 7, before),                  // a stopped run's chunk: swept
	}
	kept := []string{"p/uploads/u/a.txt", "p/uploads/u/docs/b.txt", "p/uploads/u/docs/manifest.json",
		"p/uploads/u/files", "p/uploads/u/gone.txt", "p/uploads/u/line\nbreak.txt", "p/uploads/u/manifesto.txt",
		"p/uploads/u/wp/uploads/2024/x.jpg"}
	want := LegacyKept{Objects: 8, Bytes: 230, ByClass: map[types.StorageClass]ClassTotal{
		types.StorageClassStandard:  {Objects: 7, Bytes: 210, Stored: 210},
		types.StorageClassGlacierIr: {Objects: 1, Bytes: 20, Stored: 20},
	}}
	check := func(t *testing.T, p *Pipeline, f *prefixSweep, stderr string) {
		t.Helper()
		for _, k := range kept {
			assert.NotContains(t, f.deleted, k, "the sweep deletes no copy")
		}
		got := p.legacyKept
		require.NotEmpty(t, got.KeysFile, "the keys are listed in a file")
		data, err := os.ReadFile(got.KeysFile)
		require.NoError(t, err)
		assert.Equal(t, "p/uploads/u/a.txt\np/uploads/u/docs/b.txt\np/uploads/u/docs/manifest.json\n"+
			"p/uploads/u/files\np/uploads/u/gone.txt\np/uploads/u/manifesto.txt\n"+checkFirst2312+
			"p/uploads/u/wp/uploads/2024/x.jpg\n",
			string(data), "one key per line, those to check last, but for the one that holds a line break")
		dir, err := legacyKeysDir()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "u.txt"), got.KeysFile)
		got.KeysFile = ""
		assert.Equal(t, want, got)
		assert.Contains(t, stderr, "⚠️  Kept 8 objects (230 B: GLACIER_IR 20 B, STANDARD 210 B) under "+
			"s3://b/p/uploads/u/ at keys a direct upload before v0.44.0 stored its files at, which no manifest names "+
			"(#2312). They are most likely copies a stopped run of that release stored")
		assert.Contains(t, stderr, "They stay billed until you remove them, and the budget doesn't count them. "+
			"Their keys are in "+filepath.Join(dir, "u.txt")+", one per line, but for 1 that holds a line break. "+
			"Copy out any you want, then remove the rest by hand once no run of that release is still storing this "+
			"upload, as the Resuming guide describes: ")
		for _, k := range kept {
			if k == "p/uploads/u/line\nbreak.txt" {
				// Review round 3: a key is said so that it can't move the
				// cursor, quoted when a rune of it doesn't print.
				assert.Contains(t, stderr, `"s3://b/p/uploads/u/line\nbreak.txt"`)
				assert.NotContains(t, stderr, k)
				continue
			}
			assert.Contains(t, stderr, "s3://b/"+k)
		}
		assert.Contains(t, stderr, "⚠️  1 of them is in an upload root below this upload's that holds no manifest. "+
			"Another upload may be stored there, at a prefix inside this upload's, so check that none is before you "+
			"remove it; the keys file lists it last, after its \"# check first\" line: "+
			"s3://b/p/uploads/u/wp/uploads/2024/x.jpg\n")
		for _, k := range []string{"manifest.json ", "a//b.txt", "./c.txt", "s/uploads/B/", "uploads/other/"} {
			assert.NotContains(t, stderr, k)
		}
		assert.Empty(t, p.undeleted, "the budget counts none of them")
	}

	t.Run("a resume keeps and reports them", func(t *testing.T) {
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: objects}}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		p.config.Quiet = false
		var stdout string
		stderr := captureStderr(t, func() {
			stdout = captureStdout2004(t, func() { p.sweepWith(context.Background(), f, m) })
		})
		check(t, p, f, stderr)
		assert.Equal(t, []string{"p/uploads/u/shard-0/chunk-9.tar.zst"}, f.deleted, "the stopped run's chunk alone")
		assert.Equal(t, int64(1), p.swept.Objects)
		assert.Equal(t, "🧹 Removed 1 object (7 B) that a stopped run left under upload u, which no manifest "+
			"names\n", stdout)
	})

	t.Run("a cycle reports them the same way", func(t *testing.T) {
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: objects}}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		p.config.SyncCycle, p.config.Quiet = resume.CycleGhostship, false
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Empty(t, f.deleted)
		// The cycle's own line names and counts the chunk, as before.
		assert.Contains(t, stderr, "1 object (7 B) a stopped cycle stored that no manifest names, which the budget counts")
		undeleted := p.undeleted
		p.undeleted = nil
		check(t, p, f, stderr)
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 7, Stored: 7}},
			undeleted, "the budget counts the chunk, not the copies")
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
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
		assert.Equal(t, []string{"x//y/uploads/u/shard-0/chunk-9.tar.zst"}, f.deleted)
		assert.Zero(t, p.legacyKept.Objects)
		assert.NotContains(t, stderr, "v0.44.0")
	})

	t.Run("a key file that can't be written", func(t *testing.T) {
		t.Setenv("HOME", filepath.Join(t.TempDir(), "file"))
		require.NoError(t, os.WriteFile(os.Getenv("HOME"), nil, 0o600)) // HOME is a file, so nothing is under it
		t.Setenv("USERPROFILE", os.Getenv("HOME"))
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{object("p/uploads/u/a.txt", 10, before)}}}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.Empty(t, f.deleted)
		assert.Equal(t, LegacyKept{Objects: 1, Bytes: 10, ByClass: map[types.StorageClass]ClassTotal{
			types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10}}}, p.legacyKept)
		assert.Contains(t, stderr, "⚠️  Kept 1 object (10 B in STANDARD) under s3://b/p/uploads/u/")
		assert.Contains(t, stderr, "It is most likely a copy a stopped run of that release stored")
		assert.Contains(t, stderr, "Its key is in no file: create ")
		assert.Contains(t, stderr, "s3://b/p/uploads/u/a.txt\n")
	})

	// Review round 3: a check of an upload root below that fails, as a
	// transient LIST error does, returns the keys in every such root as
	// unchecked, those of an upload stored there with its manifest too. The
	// keys file lists them after the check-first line, where the Resuming
	// guide's loop stops, not with the keys it removes.
	t.Run("the keys of a root that couldn't be checked are listed apart", func(t *testing.T) {
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object("p/uploads/u/a.txt", 10, before),
			object("p/uploads/u/s/uploads/B/d.txt", 100, before),
			object("p/uploads/u/s/uploads/B/"+manifest.ManifestFileNameGZ, 1, before),
		}}, listErr: map[string]error{"p/uploads/u/s/uploads/B/manifest.": errors.New("SlowDown")}}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		p.config.Quiet = false
		stderr := captureStderr(t, func() {
			captureStdout2004(t, func() { p.sweepWith(context.Background(), f, m) })
		})
		assert.Empty(t, f.deleted)
		require.NotEmpty(t, p.legacyKept.KeysFile)
		data, err := os.ReadFile(p.legacyKept.KeysFile)
		require.NoError(t, err)
		assert.Equal(t, "p/uploads/u/a.txt\n"+checkFirst2312+"p/uploads/u/s/uploads/B/d.txt\n"+
			"p/uploads/u/s/uploads/B/"+manifest.ManifestFileNameGZ+"\n", string(data))
		var removed []string
		for line := range strings.Lines(string(data)) {
			if strings.HasPrefix(line, legacyCheckFirst) {
				break // as the guide's loop does
			}
			removed = append(removed, strings.TrimSuffix(line, "\n"))
		}
		assert.Equal(t, []string{"p/uploads/u/a.txt"}, removed, "the loop removes no key of a root it couldn't check")
		assert.Contains(t, stderr, "⚠️  2 of them are in an upload root below this upload's that holds no manifest, "+
			"or couldn't be checked for one (")
		assert.Contains(t, stderr, "SlowDown")
		assert.Contains(t, stderr, "; the keys file lists them last, after its \"# check first\" line: "+
			"s3://b/p/uploads/u/s/uploads/B/d.txt, s3://b/p/uploads/u/s/uploads/B/"+manifest.ManifestFileNameGZ+"\n")
	})
}

// checkFirst2312 is the line of a keys file the keys to check first follow.
const checkFirst2312 = "# check first: each key below is in an upload root below this upload's that holds no " +
	"manifest, or couldn't be checked for one. Another upload may be stored there: check before you remove it.\n"

// TestWriteLegacyKeys pins #2312 review round 3's bounds on the keys file:
// an upload ID that can't name a file in the directory, `\` and ".." in it
// too, is refused, and a link at the file's name is replaced, not followed,
// so the keys are written to no file it names.
func TestWriteLegacyKeys(t *testing.T) {
	kept := []sweptObject{{key: "p/uploads/u/a.txt"}}
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "a..b"} {
		file, _, err := writeLegacyKeys(id, kept, nil)
		assert.ErrorIs(t, err, resume.ErrInvalidUploadID, "%q", id)
		assert.Empty(t, file, "%q", id)
	}

	dir, err := legacyKeysDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o700))
	target := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(target, []byte("theirs\n"), 0o600))
	link := filepath.Join(dir, "u.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	file, left, err := writeLegacyKeys("u", kept, nil)
	require.NoError(t, err)
	assert.Equal(t, link, file)
	assert.Zero(t, left)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "theirs\n", string(data), "the file the link named is left as it was")
	fi, err := os.Lstat(file)
	require.NoError(t, err)
	assert.True(t, fi.Mode().IsRegular(), "the link is replaced by the keys file")
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	data, err = os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "p/uploads/u/a.txt\n", string(data))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotContains(t, e.Name(), ".tmp", "no temporary file is left")
	}
}

// TestShownKey pins how #2312's warnings say a key (review round 3): as it
// is when every rune prints, or quoted with those that don't escaped, so a
// line break, a terminal escape or a right-to-left override can't change
// what the terminal shows.
func TestShownKey(t *testing.T) {
	for in, want := range map[string]string{
		"s3://b/p/uploads/u/a b.txt":       "s3://b/p/uploads/u/a b.txt",
		"s3://b/p/uploads/u/é.txt":         "s3://b/p/uploads/u/é.txt",
		"s3://b/p/uploads/u/a\r\nb.txt":    `"s3://b/p/uploads/u/a\r\nb.txt"`,
		"s3://b/p/uploads/u/\x1b[2Ja.txt":  `"s3://b/p/uploads/u/\x1b[2Ja.txt"`,
		"s3://b/p/uploads/u/\u202etxt.exe": `"s3://b/p/uploads/u/\u202etxt.exe"`,
		"s3://b/p/uploads/u/a\tb.txt":      `"s3://b/p/uploads/u/a\tb.txt"`,
		"s3://b/p/uploads/u/\xff.txt":      `"s3://b/p/uploads/u/\xff.txt"`,
	} {
		assert.Equal(t, want, shownKey(in), "%q", in)
	}
}

// TestPreFilesRoot pins the roots #2312's sweep reports the copies of a
// direct run from v0.31.0 to v0.43.x in: the upload's own, when path.Join keeps the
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
// reports as a stopped direct run's from v0.31.0 to v0.43.x: a plain path,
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

// legacySweep is prefixSweep whose HEAD answers as S3 does for an object a
// direct upload from v0.31.0 to v0.43.x stored, with the metadata that
// release's uploader gave it, for each key in legacy, and fails with
// headErr's error for each key there. It records the keys it is asked of.
type legacySweep struct {
	*prefixSweep
	legacy  map[string]bool
	headErr map[string]error

	mu    sync.Mutex
	heads []string
}

func (f *legacySweep) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (
	*s3.HeadObjectOutput, error) {
	k := aws.ToString(in.Key)
	f.mu.Lock()
	f.heads = append(f.heads, k)
	f.mu.Unlock()
	if err := f.headErr[k]; err != nil {
		return nil, err
	}
	out, err := f.prefixSweep.HeadObject(ctx, in, opts...)
	if err == nil && f.legacy[k] {
		// v0.43.1 pkg/pipeline/direct_uploader.go:297-300, as the SDK gives
		// it: the keys lowercased.
		out.Metadata = map[string]string{"cargoship-mode": "direct", "cargoship-file-path": "/src/" + k,
			"cargoship-file-size": "1"}
	}
	return out, err
}

// asked is the keys f was asked of, sorted.
func (f *legacySweep) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(slices.Values(f.heads))
}

// TestSweepWith_KeepsACopyADirectRunBefore1020StoredUnderFilesOrShard pins
// #2312 review round 4. A direct upload from v0.31.0 to v0.43.x stored a
// source file whose path starts with files/ or shard- at
// uploads/<id>/files/… or uploads/<id>/shard-…, where a run since v0.44.0
// stores its files and chunks, so the sweep took the copy for a stopped
// run's data object and deleted it, though it may be the only copy of the
// file; under a prefix path.Join changes, at <prefix cleaned>/uploads/<id>/
// files/…, where a run before #2052 stored its files. The sweep HEADs each
// such object it would delete: one that carries cargoship-file-path, which
// only those releases' uploader set, is kept and reported with the others,
// in the keys file and Result.LegacyKept. One whose HEAD fails, but with a
// 404, is kept, said and counted in Result.Undeleted; one a HEAD finds gone
// is neither deleted nor counted. The rest are deleted, as before.
func TestSweepWith_KeepsACopyADirectRunBefore1020StoredUnderFilesOrShard(t *testing.T) {
	started := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)

	// The reviewer's reproduction: the source holds a.txt, files/x.txt and
	// shard-notes.txt, which the resume stored under files/.
	t.Run("a copy under files/ or shard- is kept", func(t *testing.T) {
		m := &manifest.Manifest{Files: []manifest.FileEntry{
			{Path: "/src/a.txt", S3Key: "p/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/src/files/x.txt", S3Key: "p/uploads/u/files/files/x.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/src/shard-notes.txt", S3Key: "p/uploads/u/files/shard-notes.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
		}}
		f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object("p/uploads/u/files/a.txt", 1, before),                  // the manifest's
			object("p/uploads/u/files/files/x.txt", 1, before),            // the manifest's
			object("p/uploads/u/files/shard-notes.txt", 1, before),        // the manifest's
			object("p/uploads/u/a.txt", 10, before),                       // the stopped run's copy of a.txt
			object("p/uploads/u/files/x.txt", 20, before),                 // and of files/x.txt
			object("p/uploads/u/shard-notes.txt", 30, before),             // and of shard-notes.txt
			object("p/uploads/u/files/b.txt", 4, before),                  // a stopped run's file since v0.44.0
			object("p/uploads/u/shard-0/chunk-9.tar.zst", 5, before),      // a stopped run's chunk
			object("p/uploads/u/files/gone.txt", 6, before),               // one deleted meanwhile
			object("p/uploads/u/"+manifest.ManifestFileNameGZ, 1, before), // the manifest
		}}},
			legacy:  map[string]bool{"p/uploads/u/a.txt": true, "p/uploads/u/files/x.txt": true, "p/uploads/u/shard-notes.txt": true},
			headErr: map[string]error{"p/uploads/u/files/gone.txt": &smithy.GenericAPIError{Code: "NotFound"}},
		}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		p.config.Quiet = false
		var stdout string
		stderr := captureStderr(t, func() {
			stdout = captureStdout2004(t, func() { p.sweepWith(context.Background(), f, m) })
		})
		assert.Equal(t, []string{"p/uploads/u/files/b.txt", "p/uploads/u/shard-0/chunk-9.tar.zst"}, f.deleted,
			"the copies are kept")
		assert.Equal(t, []string{"p/uploads/u/files/b.txt", "p/uploads/u/files/gone.txt", "p/uploads/u/files/x.txt",
			"p/uploads/u/shard-0/chunk-9.tar.zst", "p/uploads/u/shard-notes.txt"}, f.asked(),
			"each object it would delete is HEADed first, and no other")
		assert.Equal(t, "🧹 Removed 2 objects (9 B) that a stopped run left under upload u, which no manifest "+
			"names\n", stdout)
		got := p.legacyKept
		require.NotEmpty(t, got.KeysFile)
		data, err := os.ReadFile(got.KeysFile)
		require.NoError(t, err)
		assert.Equal(t, "p/uploads/u/a.txt\np/uploads/u/files/x.txt\np/uploads/u/shard-notes.txt\n", string(data),
			"the keys file lists them with the others")
		got.KeysFile = ""
		assert.Equal(t, LegacyKept{Objects: 3, Bytes: 60, ByClass: map[types.StorageClass]ClassTotal{
			types.StorageClassStandard: {Objects: 3, Bytes: 60, Stored: 60}}}, got)
		assert.Contains(t, stderr, "⚠️  Kept 3 objects (60 B in STANDARD) under s3://b/p/uploads/u/ at keys a direct "+
			"upload before v0.44.0 stored its files at, which no manifest names (#2312).")
		for _, k := range []string{"a.txt", "files/x.txt", "shard-notes.txt"} {
			assert.Contains(t, stderr, "s3://b/p/uploads/u/"+k)
		}
		assert.Empty(t, p.undeleted, "the budget counts none of them")
	})

	// Under x//y such an upload stored files/x.txt at x/y/uploads/u/files/
	// x.txt, the key a run before #2052 gave x.txt, in the root cleanedLeft
	// sweeps.
	t.Run("a prefix path.Join changes", func(t *testing.T) {
		m := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: "x//y/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}}}
		f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object("x//y/uploads/u/files/a.txt", 1, before),             // the manifest's
			object("x/y/uploads/u/files/x.txt", 20, before),             // the stopped run's copy of files/x.txt
			object("x/y/uploads/u/files/b.txt", 4, before),              // a stopped run's before #2052
			object("x//y/uploads/u/shard-0/chunk-9.tar.zst", 5, before), // a stopped run's chunk
		}}},
			legacy: map[string]bool{"x/y/uploads/u/files/x.txt": true},
		}
		p := sweepPipeline(started)
		p.config.S3Prefix = "x//y"
		p.directUploader = &DirectUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
		assert.ElementsMatch(t, []string{"x/y/uploads/u/files/b.txt", "x//y/uploads/u/shard-0/chunk-9.tar.zst"},
			f.deleted)
		assert.Equal(t, []string{"x/y/uploads/u/files/b.txt", "x/y/uploads/u/files/x.txt"}, f.asked(),
			"only those in the root such an upload stored at are HEADed")
		got := p.legacyKept
		got.KeysFile = ""
		assert.Equal(t, LegacyKept{Objects: 1, Bytes: 20, ByClass: map[types.StorageClass]ClassTotal{
			types.StorageClassStandard: {Objects: 1, Bytes: 20, Stored: 20}}}, got)
		assert.Contains(t, stderr, "⚠️  Kept 1 object (20 B in STANDARD) under s3://b/x/y/uploads/u/ at keys a direct "+
			"upload before v0.44.0 stored its files at")
		assert.Contains(t, stderr, "s3://b/x/y/uploads/u/files/x.txt\n")
		assert.Empty(t, p.undeleted)
	})

	t.Run("a HEAD that fails keeps the object", func(t *testing.T) {
		f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object("p/uploads/u/files/x.txt", 20, before),
			object("p/uploads/u/shard-0/chunk-9.tar.zst", 5, before),
		}}},
			headErr: map[string]error{"p/uploads/u/files/x.txt": &smithy.GenericAPIError{Code: "InternalError",
				Message: "We encountered an internal error"}},
		}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
		assert.Equal(t, []string{"p/uploads/u/shard-0/chunk-9.tar.zst"}, f.deleted)
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 20, Stored: 20}},
			p.undeleted, "the budget counts it, as one the resume couldn't delete")
		assert.Zero(t, p.legacyKept.Objects)
		assert.Contains(t, stderr, "⚠️  Kept 1 object (20 B) a stopped run may have left under upload u, which no "+
			"manifest names: the HEAD that tells whether it is a copy a direct upload before v0.44.0 stored, which may "+
			"be the only copy of a file, failed (api error InternalError: We encountered an internal error) (#2312). "+
			"It stays billed; the budget counts it, as it counts an object the resume couldn't delete: "+
			"s3://b/p/uploads/u/files/x.txt\n")
	})

	// #2359 review round 5: one in an upload root below this upload's keeps
	// keptNested's caution, that it may be another upload's.
	t.Run("a HEAD that fails in a root below says it may be another upload's", func(t *testing.T) {
		const key = "p/uploads/u/files/wp/uploads/2024/x.jpg"
		f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object(key, 20, before)}}},
			headErr: map[string]error{key: &smithy.GenericAPIError{Code: "InternalError", Message: "internal"}},
		}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
		assert.Empty(t, f.deleted)
		assert.Contains(t, stderr, "couldn't delete: s3://b/"+key+". 1 of them is in an upload root below this "+
			"upload's that holds no manifest. An upload stored at a prefix inside this upload's files/ stores its "+
			"objects in such a root when its manifest is under another spelling of that prefix, so it may be that "+
			"upload's: check that none is before you remove it\n")
		assert.NotContains(t, stderr, "you can delete")
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 20,
			Stored: 20}}, p.undeleted, "counted once")
	})

	// #2312 review round 5: its keys are shown as the other #2312 lines show
	// them (shownKey), so one can't move the cursor or clear the line.
	t.Run("a HEAD that fails says the key as shownKey does", func(t *testing.T) {
		key := "p/uploads/u/files/\x1b[2Kx.txt"
		f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object(key, 20, before)}}},
			headErr: map[string]error{key: &smithy.GenericAPIError{Code: "InternalError", Message: "internal"}},
		}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
		assert.Contains(t, stderr, "couldn't delete: \"s3://b/p/uploads/u/files/\\x1b[2Kx.txt\"\n")
		assert.NotContains(t, stderr, "\x1b")
	})
}

// TestSweepWith_KeepsACopyItKeepsForAnotherReasonAsOne pins #2312 review
// round 5. keepLegacyData HEADed only the objects the sweep would delete. A
// copy a direct upload from v0.31.0 to v0.43.x stored under files/ that the
// sweep keeps for another reason first was never HEADed: under x//y, one
// whose key, its slashes collapsed, is a file's of this upload (cleanedLeft's
// shared), and one in an upload root below this upload's that holds no
// manifest (keptNested), under the upload's own root or the prefix cleaned.
// It was counted in Result.Undeleted, not Result.LegacyKept, left out of the
// keys file, and its line said it could be deleted, though it may be the
// only copy of a file. Now each is HEADed, and one that carries the metadata
// is kept and reported with the others, a nested one after the keys file's
// "# check first" line. One without it is said as before.
func TestSweepWith_KeepsACopyItKeepsForAnotherReasonAsOne(t *testing.T) {
	started := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	for _, tc := range []struct {
		name, prefix string
		m            *manifest.Manifest
		copyKey      string // a copy that release stored, which the sweep keeps
		plain        string // an object kept the same way, without the metadata
		file         string // the keys file
		said         string // what the line for plain says
		under        string
	}{
		{
			// The reviewer's reproduction: such a run stored files/a.txt at
			// x/y/uploads/u/files/a.txt, which a store that collapses slashes
			// holds as this upload's a.txt.
			name: "a second copy under the prefix cleaned", prefix: "x//y",
			m: &manifest.Manifest{Files: []manifest.FileEntry{
				{Path: "/src/a.txt", S3Key: "x//y/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
				{Path: "/src/files/a.txt", S3Key: "x//y/uploads/u/files/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
				{Path: "/src/b.txt", S3Key: "x//y/uploads/u/files/b.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
			}},
			copyKey: "x/y/uploads/u/files/a.txt", plain: "x/y/uploads/u/files/b.txt",
			file:  "x/y/uploads/u/files/a.txt\n",
			said:  "there it is a second copy, billed, which you can delete",
			under: "s3://b/x/y/uploads/u/",
		},
		{
			// The reviewer's reproduction: such a run stored
			// files/wp/uploads/2024/x.jpg in what reads as an upload root
			// below this upload's.
			name: "in a root below the upload's own", prefix: "p",
			m:       &manifest.Manifest{},
			copyKey: "p/uploads/u/files/wp/uploads/2024/x.jpg", plain: "p/uploads/u/files/wp/uploads/2025/y.jpg",
			file: legacyCheckFirst + ": each key below is in an upload root below this upload's that holds no " +
				"manifest, or couldn't be checked for one. Another upload may be stored there: check before you " +
				"remove it.\np/uploads/u/files/wp/uploads/2024/x.jpg\n",
			said:  "If no upload is stored at that prefix, you can delete it",
			under: "s3://b/p/uploads/u/",
		},
		{
			name: "in a root below, under the prefix cleaned", prefix: "x//y",
			m:       &manifest.Manifest{},
			copyKey: "x/y/uploads/u/files/wp/uploads/2024/x.jpg", plain: "x/y/uploads/u/files/wp/uploads/2025/y.jpg",
			file: legacyCheckFirst + ": each key below is in an upload root below this upload's that holds no " +
				"manifest, or couldn't be checked for one. Another upload may be stored there: check before you " +
				"remove it.\nx/y/uploads/u/files/wp/uploads/2024/x.jpg\n",
			said:  "If no upload is stored at that prefix, you can delete it",
			under: "s3://b/x/y/uploads/u/",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := []types.Object{object(tc.copyKey, 20, before), object(tc.plain, 3, before)}
			for _, e := range tc.m.Files {
				objects = append(objects, object(e.S3Key, 1, before))
			}
			f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: objects}},
				legacy: map[string]bool{tc.copyKey: true}}
			p := sweepPipeline(started)
			p.config.S3Prefix = tc.prefix
			p.directUploader = &DirectUploaderStage{}
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, tc.m) })
			assert.Empty(t, f.deleted)
			assert.Equal(t, []string{tc.copyKey, tc.plain}, f.asked(), "each is HEADed")
			got := p.legacyKept
			require.NotEmpty(t, got.KeysFile)
			data, err := os.ReadFile(got.KeysFile)
			require.NoError(t, err)
			assert.Equal(t, tc.file, string(data), "the keys file lists it")
			got.KeysFile = ""
			assert.Equal(t, LegacyKept{Objects: 1, Bytes: 20, ByClass: map[types.StorageClass]ClassTotal{
				types.StorageClassStandard: {Objects: 1, Bytes: 20, Stored: 20}}}, got)
			assert.Contains(t, stderr, "⚠️  Kept 1 object (20 B in STANDARD) under "+tc.under+" at keys a direct "+
				"upload before v0.44.0 stored its files at")
			assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 3,
				Stored: 3}}, p.undeleted, "the budget counts only the one kept for another reason")
			for _, line := range strings.Split(stderr, "\n") {
				if strings.Contains(line, tc.said) {
					assert.NotContains(t, line, tc.copyKey, "the copy isn't said as one that can be deleted")
					assert.Contains(t, line, tc.plain)
				}
			}
			assert.Contains(t, stderr, tc.said, "the other is said as before")
		})
	}

	// A cycle's writer can't HEAD (#2270): it HEADs none, and says them as
	// before.
	t.Run("a cycle HEADs none", func(t *testing.T) {
		f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object("p/uploads/u/files/wp/uploads/2024/x.jpg", 20, before)}}},
			legacy: map[string]bool{"p/uploads/u/files/wp/uploads/2024/x.jpg": true}}
		p := sweepPipeline(started)
		p.config.SyncCycle = resume.CycleGhostship
		p.directUploader = &DirectUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
		assert.Empty(t, f.asked())
		assert.Contains(t, stderr, "If no upload is stored at that prefix, you can delete it")
	})
}

// TestSweepNamed_KeepsTheCopiesAKeptVersionNames pins #2359 review round 5
// (#2381). keptLegacy said each copy a direct upload before v0.44.0 stored
// as one to remove by hand, and listed it in the keys file's free section,
// which the guide's loop deletes, though another upload's manifest may name
// it: a version `cargoship dataset prune` compacted names the objects of the
// versions it removed. keptNamed kept only those the sweep would delete. Now
// the copies at the upload's root, and those it finds by HEAD under files/
// in a root below, go through keptNamed first: one another manifest names
// is kept as that upload's, and, when the manifests can't all be read,
// every one is kept and counted, as the sweep's others are. The manifests
// are read once in the sweep.
func TestSweepNamed_KeepsTheCopiesAKeptVersionNames(t *testing.T) {
	started := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	const nested = "p/uploads/u/files/wp/uploads/2024/x.jpg"
	sweep := func(t *testing.T, names otherNames) (*Pipeline, *legacySweep, string, int) {
		t.Helper()
		f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object("p/uploads/u/a.txt", 10, before),       // a copy V names
			object("p/uploads/u/b.txt", 30, before),       // a copy none names
			object("p/uploads/u/files/x.txt", 20, before), // a copy of files/x.txt V names
			object(nested, 40, before),                    // one in a root below, V names
		}}},
			legacy: map[string]bool{"p/uploads/u/files/x.txt": true, nested: true}}
		p := sweepPipeline(started)
		p.directUploader = &DirectUploaderStage{}
		reads := 0
		stderr := captureStderr(t, func() {
			p.sweepNamed(context.Background(), f, &manifest.Manifest{}, func(ctx context.Context) (map[string][]string, error) {
				reads++
				return names(ctx)
			})
		})
		return p, f, stderr, reads
	}

	t.Run("a copy a kept version names is its data", func(t *testing.T) {
		p, f, stderr, reads := sweep(t, func(context.Context) (map[string][]string, error) {
			return map[string][]string{"p/uploads/u/a.txt": {"V"}, "p/uploads/u/files/x.txt": {"V"}, nested: {"V"}}, nil
		})
		assert.Equal(t, 1, reads, "read once in the sweep")
		assert.Empty(t, f.deleted)
		got := p.legacyKept
		require.NotEmpty(t, got.KeysFile)
		data, err := os.ReadFile(got.KeysFile)
		require.NoError(t, err)
		assert.Equal(t, "p/uploads/u/b.txt\n", string(data), "only the copy none names is listed")
		assert.Equal(t, int64(1), got.Objects)
		assert.Contains(t, stderr, "⚠️  Kept 1 object (10 B) under s3://b/p/uploads/u/ that this upload's manifest "+
			"doesn't name: upload V names it, so it is its data")
		assert.Contains(t, stderr, "Leave it: s3://b/p/uploads/u/a.txt\n")
		// #2422: the one in a root below is kept as V's before keptNested,
		// or a HEAD, sees it, on a line of its own.
		assert.Contains(t, stderr, "⚠️  Kept 1 object (40 B) under s3://b/p/uploads/u/ that this upload's manifest "+
			"doesn't name: upload V names it, so it is its data")
		assert.Contains(t, stderr, "Leave it: s3://b/"+nested+"\n")
		assert.NotContains(t, f.asked(), nested)
		assert.Empty(t, p.undeleted, "the budget counts none")
	})

	t.Run("a cycle's the same way", func(t *testing.T) {
		f := &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: []types.Object{
			object("p/uploads/u/a.txt", 10, before), object("p/uploads/u/b.txt", 30, before)}}}}
		p := sweepPipeline(started)
		p.config.SyncCycle = resume.CycleGhostship
		p.directUploader = &DirectUploaderStage{}
		stderr := captureStderr(t, func() {
			p.sweepNamed(context.Background(), f, &manifest.Manifest{}, func(context.Context) (map[string][]string, error) {
				return map[string][]string{"p/uploads/u/a.txt": {"V"}}, nil
			})
		})
		data, err := os.ReadFile(p.legacyKept.KeysFile)
		require.NoError(t, err)
		assert.Equal(t, "p/uploads/u/b.txt\n", string(data))
		assert.Contains(t, stderr, "upload V names it, so it is its data")
	})

	t.Run("manifests it can't read keep and count them all", func(t *testing.T) {
		p, f, stderr, reads := sweep(t, func(context.Context) (map[string][]string, error) {
			return nil, errors.New("read the manifest of upload V: AccessDenied")
		})
		assert.Equal(t, 1, reads, "a read that failed isn't made again in the sweep")
		assert.Empty(t, f.deleted)
		assert.Zero(t, p.legacyKept.Objects, "none is said as a copy to remove by hand")
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 4, Bytes: 100,
			Stored: 100}}, p.undeleted, "each is counted, as one the sweep couldn't check")
		assert.Contains(t, stderr, "couldn't all be read to check that none names them (read the manifest of upload "+
			"V: AccessDenied)")
	})
}

// TestRefuseOverLegacy pins the other half of #2312 review round 4: a resume
// refuses, before it stores anything, to store a file or chunk at a key
// that holds a copy a direct upload from v0.31.0 to v0.43.x stored, as S3
// would replace it. Such an upload stored files/a.txt at the key a run since
// v0.44.0 stores a.txt at. Only an object no partial manifest names, at a
// key this run may store at, is HEADed: files/<path> where the source holds
// <path>, in a direct run, and a chunk's key in a chunked one. One whose
// HEAD fails, but with a 404, refuses too; a listing that fails warns.
func TestRefuseOverLegacy(t *testing.T) {
	src := t.TempDir()
	for _, rel := range []string{"a.txt", "files/a.txt", "files/x.txt", "d/e.txt", "shard-notes.txt"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(src, rel)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(src, rel), []byte(rel), 0o600))
	}
	objects := []types.Object{
		object("p/uploads/u/a.txt", 1, time.Time{}),                   // a root copy: not at a key this run stores at
		object("p/uploads/u/files/a.txt", 2, time.Time{}),             // the copy of files/a.txt, where a.txt goes
		object("p/uploads/u/files/x.txt", 3, time.Time{}),             // the copy of files/x.txt: the source has no x.txt
		object("p/uploads/u/files/d", 4, time.Time{}),                 // where the source has a directory
		object("p/uploads/u/shard-notes.txt", 5, time.Time{}),         // no chunk's key
		object("p/uploads/u/shard-0/chunk-0.tar.zst", 6, time.Time{}), // a copy of shard-0/chunk-0.tar.zst
		object("p/uploads/u/files/d/e.txt", 7, time.Time{}),           // a stopped run's copy of d/e.txt, since v0.44.0
		object("p/uploads/u/shard-1/chunk-12.tar", 8, time.Time{}),    // a stopped run's chunk, since v0.44.0
		object("p/uploads/u/"+manifest.ManifestFileNameGZ, 9, time.Time{}),
	}
	legacy := map[string]bool{"p/uploads/u/a.txt": true, "p/uploads/u/files/a.txt": true,
		"p/uploads/u/files/x.txt": true, "p/uploads/u/files/d": true, "p/uploads/u/shard-notes.txt": true,
		"p/uploads/u/shard-0/chunk-0.tar.zst": true}
	newFake := func() *legacySweep {
		return &legacySweep{prefixSweep: &prefixSweep{fakeSweep: &fakeSweep{objects: objects}}, legacy: legacy}
	}

	t.Run("a direct run", func(t *testing.T) {
		f := newFake()
		p := sweepPipeline(time.Time{})
		err := p.refuseOverLegacyWith(context.Background(), f, src, true)
		require.Error(t, err)
		assert.Equal(t, "refusing to resume upload u (#2312): 1 object is a copy a direct upload before v0.44.0 "+
			"stored of a file, which may be the only copy of that file, at a key this resume would store a file at, "+
			"which would replace it. Copy out any you want to keep, delete it, then resume again, as the Resuming "+
			"guide describes: s3://b/p/uploads/u/files/a.txt (where it would store a.txt)", err.Error())
		assert.Equal(t, []string{"p/uploads/u/files/a.txt", "p/uploads/u/files/d/e.txt"}, f.asked())
	})

	t.Run("a chunked run", func(t *testing.T) {
		f := newFake()
		p := sweepPipeline(time.Time{})
		err := p.refuseOverLegacyWith(context.Background(), f, src, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to resume upload u (#2312): 1 object is a copy a direct upload "+
			"before v0.44.0 stored of a file, which may be the only copy of that file, at a key this resume would "+
			"store a chunk at")
		assert.True(t, strings.HasSuffix(err.Error(), "describes: s3://b/p/uploads/u/shard-0/chunk-0.tar.zst"), err)
		assert.Equal(t, []string{"p/uploads/u/shard-0/chunk-0.tar.zst", "p/uploads/u/shard-1/chunk-12.tar"}, f.asked())
	})

	t.Run("a key the partial manifest names asks nothing", func(t *testing.T) {
		f := newFake()
		p := sweepPipeline(time.Time{})
		p.resumeIdx = newResumeIndex(&manifest.Manifest{Prefix: "p", Files: []manifest.FileEntry{
			{Path: filepath.Join(src, "a.txt"), S3Key: "p/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: filepath.Join(src, "d/e.txt"), S3Key: "p/uploads/u/files/d/e.txt", ObjectETag: "e", Mode: new(uint32(0o644))},
		}})
		require.NoError(t, p.refuseOverLegacyWith(context.Background(), f, src, true))
		assert.Empty(t, f.asked())
	})

	t.Run("a HEAD that fails refuses", func(t *testing.T) {
		f := newFake()
		f.legacy = nil
		f.headErr = map[string]error{"p/uploads/u/files/d/e.txt": &smithy.GenericAPIError{Code: "AccessDenied",
			Message: "Access Denied"}, "p/uploads/u/files/a.txt": &smithy.GenericAPIError{Code: "NotFound"}}
		p := sweepPipeline(time.Time{})
		err := p.refuseOverLegacyWith(context.Background(), f, src, true)
		require.Error(t, err)
		assert.Equal(t, "refusing to resume upload u (#2312): the HEAD that tells whether 1 object is a copy a "+
			"direct upload before v0.44.0 stored of a file, which may be the only copy of that file, failed (api "+
			"error AccessDenied: Access Denied), at a key this resume would store a file at, which would replace it. "+
			"Grant this run s3:GetObject on it, which a HEAD needs, or check its credentials, then resume again: "+
			"s3://b/p/uploads/u/files/d/e.txt (where it would store d/e.txt)", err.Error())
	})

	// #2312 review round 5: an object whose HEAD failed may be the stopped
	// run's own, so the refusal says to delete only a copy. One S3 denied
	// needs s3:GetObject, without which it can't be copied out either; one
	// that failed otherwise, only another try.
	t.Run("a HEAD that fails otherwise says to resume again", func(t *testing.T) {
		f := newFake()
		f.legacy = nil
		f.headErr = map[string]error{"p/uploads/u/files/d/e.txt": &smithy.GenericAPIError{Code: "SlowDown",
			Message: "Please reduce your request rate."}}
		p := sweepPipeline(time.Time{})
		err := p.refuseOverLegacyWith(context.Background(), f, src, true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "which would replace it. Resume again once S3 answers the HEAD: an error "+
			"such as SlowDown or InternalError passes: s3://b/p/uploads/u/files/d/e.txt (where it would store "+
			"d/e.txt)")
		assert.NotContains(t, err.Error(), "delete")
	})

	t.Run("a copy and a HEAD that fails", func(t *testing.T) {
		f := newFake()
		f.headErr = map[string]error{"p/uploads/u/files/d/e.txt": &smithy.GenericAPIError{Code: "AccessDenied",
			Message: "Access Denied"}}
		p := sweepPipeline(time.Time{})
		err := p.refuseOverLegacyWith(context.Background(), f, src, true)
		require.Error(t, err)
		assert.Equal(t, "refusing to resume upload u (#2312): 1 object is a copy a direct upload before v0.44.0 "+
			"stored of a file, which may be the only copy of that file, and the HEAD that tells whether 1 object is "+
			"such a copy failed (api error AccessDenied: Access Denied), at a key this resume would store a file at, "+
			"which would replace it. Copy out any copy you want to keep, delete the copy, as the Resuming guide "+
			"describes; grant this run s3:GetObject on each object whose HEAD S3 denied, which a HEAD needs, or check "+
			"its credentials; then resume again: s3://b/p/uploads/u/files/a.txt (where it would store a.txt), s3://b/p/uploads/u/files/d/"+
			"e.txt (where it would store d/e.txt) (its HEAD failed)", err.Error())
	})

	t.Run("no copy refuses nothing", func(t *testing.T) {
		f := newFake()
		f.legacy = nil
		p := sweepPipeline(time.Time{})
		require.NoError(t, p.refuseOverLegacyWith(context.Background(), f, src, true))
		require.NoError(t, p.refuseOverLegacyWith(context.Background(), f, src, false))
	})

	t.Run("a prefix path.Join changes asks nothing", func(t *testing.T) {
		f := newFake()
		p := sweepPipeline(time.Time{})
		p.config.S3Prefix = "x//y"
		require.NoError(t, p.refuseOverLegacyWith(context.Background(), f, src, true))
		assert.Empty(t, f.calls)
	})

	t.Run("a listing that fails warns", func(t *testing.T) {
		f := newFake()
		f.listErr = map[string]error{"p/uploads/u/": errors.New("SlowDown")}
		p := sweepPipeline(time.Time{})
		var err error
		stderr := captureStderr(t, func() { err = p.refuseOverLegacyWith(context.Background(), f, src, true) })
		require.NoError(t, err)
		assert.Contains(t, stderr, "⚠️  Could not list s3://b/p/uploads/u/ to check that this resume stores nothing "+
			"over a copy a direct upload before v0.44.0 stored there of a file whose path starts with files/ or "+
			"shard- (")
		assert.Contains(t, stderr, "SlowDown")
		assert.Empty(t, f.asked())
	})

	// #2359 review round 5 (#2381): a copy another upload's manifest names is
	// that upload's data, as a version `cargoship dataset prune` compacted
	// names the objects of the versions it removed. The resume is refused by
	// #2381's rule, and the copy isn't offered for deletion; when the
	// manifests can't all be read, the advice to delete a copy says so.
	t.Run("a copy another upload's manifest names", func(t *testing.T) {
		f := newFake()
		p := sweepPipeline(time.Time{})
		p.names = func(context.Context) (map[string][]string, error) {
			return map[string][]string{"p/uploads/u/files/a.txt": {"V"}}, nil
		}
		err := p.refuseOverLegacyWith(context.Background(), f, src, true)
		require.Error(t, err)
		assert.Equal(t, "refusing to resume upload u (#2381): upload V names 1 object stored under its ID, at a key "+
			"this resume would store a file at, which would replace it, so that version would no longer restore. "+
			"Don't delete it: it is that upload's data. Nothing was stored; start a new upload instead, without "+
			"--resume and --upload-id, and remove any local resume state of this upload with `cargoship resume clean "+
			"u`: s3://b/p/uploads/u/files/a.txt", err.Error())
		assert.NotContains(t, err.Error(), "Copy out")
	})

	t.Run("a copy, with manifests it can't read", func(t *testing.T) {
		f := newFake()
		p := sweepPipeline(time.Time{})
		p.names = func(context.Context) (map[string][]string, error) {
			return nil, errors.New("read the manifest of upload V: AccessDenied")
		}
		err := p.refuseOverLegacyWith(context.Background(), f, src, true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Copy out any you want to keep, delete it, then resume again, as the Resuming "+
			"guide describes. Before you delete a copy, check that no other upload's manifest under s3://b/p/uploads/ "+
			"names it, which a version `cargoship dataset prune` compacted does of the objects of the versions it "+
			"removed: they couldn't all be read (read the manifest of upload V: AccessDenied): "+
			"s3://b/p/uploads/u/files/a.txt (where it would store a.txt)")
	})

	// #2312 review round 5: the pipeline's client is an *s3.Client, of an S3
	// that denies each request, so each guard is what stops the check: a
	// request that arrives says it didn't. A cycle's writer can't HEAD what it
	// stored (#2270), so a check would refuse each resumed cycle that left an
	// object.
	t.Run("a cycle, or a run that resumes nothing, isn't checked", func(t *testing.T) {
		var asked atomic.Int32
		client := xmlS3(t, func(w http.ResponseWriter, _ *http.Request) {
			asked.Add(1)
			w.WriteHeader(http.StatusForbidden)
		})
		checked := func(set func(*PipelineConfig)) int32 {
			t.Helper()
			asked.Store(0)
			p := sweepPipeline(time.Time{})
			p.config.S3Client = client
			set(p.config)
			var err error
			captureStderr(t, func() { err = p.refuseOverLegacy(context.Background(), src, true) })
			require.NoError(t, err, "a listing that fails warns")
			return asked.Load()
		}
		assert.NotZero(t, checked(func(*PipelineConfig) {}), "a resume is checked")
		assert.Zero(t, checked(func(c *PipelineConfig) { c.SyncCycle = resume.CycleGhostship }), "a cycle isn't")
		assert.NotZero(t, checked(func(c *PipelineConfig) { c.SyncCycle = resume.CycleSync }), "a sync's is")
		assert.Zero(t, checked(func(c *PipelineConfig) { c.ResumeUploadID = "" }), "a run that resumes nothing isn't")
		assert.Zero(t, checked(func(c *PipelineConfig) { c.UseRealS3 = false }), "a simulated run isn't")
	})
}

// TestChunkShaped pins the keys refuseOverLegacy takes for a chunk's.
func TestChunkShaped(t *testing.T) {
	for rel, want := range map[string]bool{
		"shard-0/chunk-0.tar.zst": true, "shard-12/chunk-345.tar": true,
		"shard-notes.txt": false, "shard-/chunk-0.tar": false, "shard-0/chunk-.tar": false,
		"shard-0/chunk-0.tar.gz": false, "shard-0/chunk-0.tar.zst.x": false, "shard-0/x/chunk-0.tar": false,
		"shard-a/chunk-0.tar": false, "files/shard-0/chunk-0.tar": false, "shard-0/chunk-rebalance-1.tar": false,
	} {
		assert.Equal(t, want, chunkShaped(rel), "%q", rel)
	}
}
