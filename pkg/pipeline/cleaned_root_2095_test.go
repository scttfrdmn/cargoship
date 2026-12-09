package pipeline

import (
	"context"
	"net/http"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// cleanedRootObjects is what a direct upload u under x//y, stopped under a
// release before #2052, left: its files under the prefix path.Join cleaned,
// x/y/uploads/u/files/, apart from its partial manifest at x//y/uploads/u/.
// Beside them are objects the upload doesn't own: another upload's file, and
// a chunk, under the cleaned prefix.
func cleanedRootObjects() []types.Object {
	return []types.Object{
		{Key: aws.String("x//y/uploads/u/manifest.partial.json.gz"), StorageClass: types.ObjectStorageClassStandard},
		{Key: aws.String("x/y/uploads/u/files/a"), StorageClass: types.ObjectStorageClassDeepArchive},
		{Key: aws.String("x/y/uploads/u/files/gone"), StorageClass: types.ObjectStorageClassGlacier},
		{Key: aws.String("x/y/uploads/u/shard-0/chunk-0.tar.zst"), StorageClass: types.ObjectStorageClassGlacierIr},
		{Key: aws.String("x/y/uploads/v/files/a"), StorageClass: types.ObjectStorageClassGlacierIr},
	}
}

// TestResumedClass_AFileStoredUnderThePrefixCleaned pins #2095 item 2. Under
// --auto-tier a resume books a direct file it skips in the class S3 holds it
// in (#1497), read from a listing of the upload's roots (sweepRoots). A run
// before #2052 stored the file at x/y/uploads/<id>/files/… under x//y, which
// no root is, and the resume skips it there (storedAtKey), so the file took
// the class this run picks, and so did a stored file the resume couldn't
// delete. The upload's files/ root under the prefix cleaned is listed too, and
// a file is looked up at the key that uploader gave it.
func TestResumedClass_AFileStoredUnderThePrefixCleaned(t *testing.T) {
	ctx := context.Background()
	sel := &StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard, HotDays: 30, ColdDays: 90,
		ArchiveDays: 180}
	resumed := func(prefix string) (*Pipeline, *classRootLister) {
		lister := &classRootLister{objects: cleanedRootObjects()}
		return &Pipeline{config: &PipelineConfig{S3Client: lister, S3Bucket: "b", S3Prefix: prefix, UploadID: "u",
			TierSelector: sel, Quiet: true}}, lister
	}
	skipped := func(t *testing.T, p *Pipeline, prefix string) types.StorageClass {
		t.Helper()
		stage := &DirectUploaderStage{config: &DirectUploaderConfig{
			Prefix: prefix, UploadID: "u", SourcePath: "/src",
			Stored:      func(context.Context, chunking.File, string) (bool, error) { return true, nil },
			StoredClass: p.resumedClass,
		}}
		class, _, err := stage.storeFile(ctx, chunking.File{Path: "/src/a", Size: 3}, types.StorageClassStandard)
		require.NoError(t, err)
		return class
	}

	t.Run("a file the resume skips", func(t *testing.T) {
		for _, prefix := range []string{"x//y", "x/./y", "x//y/"} {
			t.Run(prefix, func(t *testing.T) {
				p, lister := resumed(prefix)
				assert.Equal(t, types.StorageClassDeepArchive, skipped(t, p, prefix),
					"the class S3 holds the file in at the key the interrupted run stored it at")
				assert.Contains(t, lister.listed, "x/y/uploads/u/files/", "the upload's files under the prefix cleaned")
			})
		}
	})
	t.Run("a stored file the resume couldn't delete", func(t *testing.T) {
		p, _ := resumed("x//y")
		p.noteUndeleted(ctx, replacedObject{key: "x/y/uploads/u/files/gone", bytes: 3})
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassGlacier: {Bytes: 3, Objects: 1}},
			p.undeleted)
	})
	t.Run("only the upload's own files are listed there", func(t *testing.T) {
		p, lister := resumed("x//y")
		assert.Equal(t, types.StorageClassStandardIa,
			p.resumedClass(ctx, "x//y/uploads/u/shard-0/chunk-0.tar.zst", types.StorageClassStandardIa),
			"a chunk is under the prefix as typed; the cleaned prefix's is another upload's")
		assert.Equal(t, types.StorageClassStandardIa,
			p.resumedClass(ctx, "x//y/uploads/v/files/a", types.StorageClassStandardIa), "another upload's file")
		assert.Equal(t, []string{"x//y/uploads/u/", "x/y/uploads/u/files/"}, lister.listed, "each root, once")
	})
	t.Run("a prefix path.Join keeps, or cleans to the bucket root, has no other root", func(t *testing.T) {
		for prefix, want := range map[string][]string{
			"x/y":  {"x/y/uploads/u/"},
			"x/..": {"x/../uploads/u/"},
			".":    {"./uploads/u/"},
		} {
			t.Run(prefix, func(t *testing.T) {
				p, lister := resumed(prefix)
				p.resumedClass(ctx, "x/y/uploads/u/files/a", types.StorageClassStandard)
				assert.Equal(t, want, lister.listed)
			})
		}
	})
}

// TestListedTransferMode_FilesStoredUnderThePrefixCleaned pins #2095 item 3.
// With nothing recorded, a resume keeps the mode of the objects listed under
// the upload (#1359). A direct run before #2052 under x//y stored its files at
// x/y/uploads/<id>/files/…, and stopped before its first partial-manifest
// save it left nothing at x//y/uploads/<id>/, the one root listed: it was
// found neither direct nor chunked, so the resume chose afresh, packed the
// files into chunks, and `create upload --resume` took chunk flags for it. A
// listing of the upload's root that finds neither lists its files/ root under
// the prefix cleaned too.
func TestListedTransferMode_FilesStoredUnderThePrefixCleaned(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		prefix  string
		objects []string
		want    string
		listed  []string
	}{
		{name: "a direct run stopped before its first save", prefix: "x//y",
			objects: []string{"x/y/uploads/u/files/a"},
			want:    resume.TransferModeDirect, listed: []string{"x//y/uploads/u/", "x/y/uploads/u/files/"}},
		{name: "the same, with its partial manifest saved", prefix: "x//y",
			objects: []string{"x//y/uploads/u/manifest.partial.json.gz", "x/y/uploads/u/files/a"},
			want:    resume.TransferModeDirect, listed: []string{"x//y/uploads/u/", "x/y/uploads/u/files/"}},
		{name: "under a ./ segment", prefix: "x/./y",
			objects: []string{"x/y/uploads/u/files/a"},
			want:    resume.TransferModeDirect, listed: []string{"x/./y/uploads/u/", "x/y/uploads/u/files/"}},
		{name: "another upload's file under the prefix cleaned", prefix: "x//y",
			objects: []string{"x/y/uploads/v/files/a", "x/y/uploads/u/shard-0/chunk-0.tar.zst"},
			want:    "", listed: []string{"x//y/uploads/u/", "x/y/uploads/u/files/"}},
		{name: "a chunked upload's chunks are listed under the prefix as typed", prefix: "x//y",
			objects: []string{"x//y/uploads/u/shard-0/chunk-0.tar.zst", "x/y/uploads/u/files/a"},
			want:    resume.TransferModeChunked, listed: []string{"x//y/uploads/u/"}},
		{name: "a file under the prefix as typed", prefix: "x//y",
			objects: []string{"x//y/uploads/u/files/a"},
			want:    resume.TransferModeDirect, listed: []string{"x//y/uploads/u/"}},
		{name: "a prefix path.Join keeps", prefix: "x/y",
			objects: []string{"x/y/uploads/u/files/a"},
			want:    resume.TransferModeDirect, listed: []string{"x/y/uploads/u/"}},
		{name: "a prefix that cleans to the bucket root", prefix: "x/..",
			objects: []string{"uploads/u/files/a"},
			want:    "", listed: []string{"x/../uploads/u/"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &classRootLister{}
			for _, k := range tc.objects {
				l.objects = append(l.objects, types.Object{Key: aws.String(k)})
			}
			mode, err := ListedTransferMode(ctx, l, "b", tc.prefix, "u")
			require.NoError(t, err)
			assert.Equal(t, tc.want, mode)
			assert.Equal(t, tc.listed, l.listed)
		})
	}
	t.Run("a listing of the prefix cleaned that fails is returned, as the root's is", func(t *testing.T) {
		l := &pagedRootLister{failAt: map[string]int{"x/y/uploads/u/files/": 0},
			err: headFailure(http.StatusForbidden, "cargoship-test 2095 denied")}
		mode, err := ListedTransferMode(ctx, l, "b", "x//y", "u")
		require.ErrorContains(t, err, "list s3://b/x/y/uploads/u/files/: ")
		assert.ErrorContains(t, err, "cargoship-test 2095 denied")
		assert.Empty(t, mode)
	})
}
