package pipeline

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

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
		"manifest. An upload stored at a prefix inside this upload's files/ stores its objects in such a root before it " +
		"stores its manifest there, so " + they + " may be that upload's, still storing. Or " + they + " may be this upload's own: a stopped run's " + file + " from under a " +
		"source directory named uploads/, as in wp-content/uploads/2024/05/. If no upload is stored at that prefix, " +
		"you can delete " + them + ". " + stays + " billed; the budget counts " + them + ", as it counts an object the " +
		"resume couldn't delete: s3://b/" + keys + "\n"
}

// TestSweepWith_AnUploadStoredInsideFiles pins #2125 review B1 under the
// upload's own root (#2004). An upload stored at a prefix inside files/, B
// at …/files/sub/uploads/B/, is in a root of its own, which holds its
// manifest. The sweep asked StoredUploads.Holding of no key's roots under
// the upload's own root, so it deleted B's manifest and chunk. Each key's
// roots below the upload's own, which holds the upload's own manifest, are
// asked now. C's root holds none, so its chunk was swept as a stopped run's
// file. Review B1′: it may be the object of an upload still storing there,
// before its manifest, so it is kept, named and counted (nestedWarning2125).
func TestSweepWith_AnUploadStoredInsideFiles(t *testing.T) {
	started := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	ownRoot := func(prefix string) (*prefixSweep, *manifest.Manifest, *Pipeline) {
		f := &prefixSweep{fakeSweep: &fakeSweep{objects: append([]types.Object{
			object(prefix+"/uploads/u/"+manifest.ManifestFileNameGZ, 21, before), // the resume's own manifest
			object(prefix+"/uploads/u/files/a.txt", 11, before),                  // the manifest's
			object(prefix+"/uploads/u/files/sub/c.txt", 13, before),              // a stopped run's
		}, nested2111(prefix+"/uploads/u/", before)...)}}
		m := &manifest.Manifest{Files: []manifest.FileEntry{{Path: "a.txt", S3Key: prefix + "/uploads/u/files/a.txt"}}}
		p := sweepPipeline(started)
		p.config.S3Prefix = prefix
		p.directUploader = &DirectUploaderStage{}
		return f, m, p
	}
	const chunkC = "files/sub/uploads/C/shard-0/chunk-0000.tar.zst"
	ownWhere := func(who, root string) string {
		return "a stopped " + who + " left under s3://b/" + root + ", which no manifest names"
	}
	for _, tc := range []struct {
		name  string
		sweep func() (*prefixSweep, *manifest.Manifest, *Pipeline)
		root  string // where B is stored
		page  int
		kept  string // C's chunk is kept, and said so
	}{
		{name: "under the upload's own root", root: "p/uploads/u/",
			sweep: func() (*prefixSweep, *manifest.Manifest, *Pipeline) { return ownRoot("p") },
			kept: nestedWarning2125("1 object (33 B)", ownWhere("run", "p/uploads/u/"), "it is", "it", "It stays", "it",
				"p/uploads/u/"+chunkC)},
		{name: "under the upload's own root, paged", root: "p/uploads/u/", page: 2,
			sweep: func() (*prefixSweep, *manifest.Manifest, *Pipeline) { return ownRoot("p") },
			kept: nestedWarning2125("1 object (33 B)", ownWhere("run", "p/uploads/u/"), "it is", "it", "It stays", "it",
				"p/uploads/u/"+chunkC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, m, p := tc.sweep()
			f.page = tc.page
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			assert.Equal(t, tc.kept, stderr, "C's chunk is kept and said")
			assert.Equal(t, []string{tc.root + "files/sub/c.txt"}, f.deleted,
				"B's manifest and chunk are kept: B's root holds its manifest; C's chunk is kept: its root holds none")
			assert.Contains(t, f.calls, "ListObjectsV2 "+tc.root+"files/sub/uploads/B/manifest.")
			assert.Equal(t, ClassTotal{Bytes: 33, Stored: 33, Objects: 1}, p.undeleted[types.StorageClassStandard],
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
	// nothing more is asked: those in a root below the upload's own.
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
}
