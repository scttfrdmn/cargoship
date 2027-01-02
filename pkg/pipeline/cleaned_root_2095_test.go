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
	"github.com/scttfrdmn/cargoship/pkg/manifest"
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

// skippedIn returns the class a resume under --auto-tier books the direct
// file /src/a it skips in, and the lister of objects it read the classes
// from. The direct stage skips the file as the pipeline wires it (Stored,
// StoredClass), resuming upload u under prefix, whose partial manifest
// records the file stored at recorded.
func skippedIn(t *testing.T, prefix, recorded string, objects []types.Object) (types.StorageClass, *classRootLister) {
	t.Helper()
	ctx := context.Background()
	mode := uint32(0o640)
	lister := &classRootLister{objects: objects}
	p := &Pipeline{
		config: &PipelineConfig{S3Client: lister, S3Bucket: "b", S3Prefix: prefix, UploadID: "u", ResumeMode: true,
			TierSelector: &StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard, HotDays: 30,
				ColdDays: 90, ArchiveDays: 180}, Quiet: true},
		resumeIdx: newResumeIndex(&manifest.Manifest{Files: []manifest.FileEntry{
			{Path: "/src/a", Size: 3, ModTime: t0, S3Key: recorded, Mode: &mode, ObjectETag: "e"}}}),
	}
	stage := &DirectUploaderStage{config: &DirectUploaderConfig{
		Prefix: prefix, UploadID: "u", SourcePath: "/src",
		Stored: func(ctx context.Context, f chunking.File, key string) (bool, error) {
			// #2201, #2270: a listing shows the object there.
			return p.directFileStored(ctx, f, key, &writeOnlyS3{sizes: map[string]int64{recorded: 3}}, "b")
		},
		StoredClass: p.storedFileClass,
	}}
	class, _, err := stage.storeFile(ctx, chunking.File{Path: "/src/a", Size: 3, ModTime: t0}, types.StorageClassStandard)
	require.NoError(t, err)
	require.Equal(t, int64(1), stage.filesSkipped.Load(), "the resume skips the file the entry records stored")
	return class, lister
}

// TestStoredFileClass_TheKeyTheEntryRecords pins #2103 review Lows 1 and 2.
// The resume skips a direct file the partial manifest records stored at this
// run's key or at its pre-#2052 form (storedAtKey). resumedClass looked up
// this run's key, then its form cleaned, whichever the entry records, so the
// file took the class of an object the entry doesn't name: an upload stored
// at the cleaned prefix under the same ID (create upload --upload-id) can put
// one there, and a file the entry records under the prefix cleaned can have
// another object at this run's key. And a prefix with a leading slash, which
// a state before #1012 carries, has no cleaned root, so its file, stored at
// /x/uploads/<id>/files/…, took the rule. The class is the object's at the
// key the entry records now, as noteUndeleted looks one up.
func TestStoredFileClass_TheKeyTheEntryRecords(t *testing.T) {
	obj := func(key string, class types.ObjectStorageClass) types.Object {
		return types.Object{Key: aws.String(key), StorageClass: class}
	}
	for _, tc := range []struct {
		name, prefix, recorded string
		objects                []types.Object
		want                   types.StorageClass
	}{
		{name: "the entry records this run's key, not listed; an object of the same ID at the key cleaned",
			prefix: "x//y", recorded: "x//y/uploads/u/files/a",
			objects: []types.Object{obj("x/y/uploads/u/files/a", types.ObjectStorageClassGlacier)},
			want:    types.StorageClassStandard},
		{name: "the entry records the key cleaned; an object at this run's key too",
			prefix: "x//y", recorded: "x/y/uploads/u/files/a",
			objects: []types.Object{obj("x/y/uploads/u/files/a", types.ObjectStorageClassDeepArchive),
				obj("x//y/uploads/u/files/a", types.ObjectStorageClassStandardIa)},
			want: types.StorageClassDeepArchive},
		{name: "a leading-slash prefix: the entry records the key path.Join gave it",
			prefix: "/x", recorded: "/x/uploads/u/files/a",
			objects: []types.Object{obj("/x/uploads/u/files/a", types.ObjectStorageClassDeepArchive)},
			want:    types.StorageClassDeepArchive},
		{name: "the entry records this run's key; an object at the key cleaned too",
			prefix: "x//y", recorded: "x//y/uploads/u/files/a",
			objects: []types.Object{obj("x//y/uploads/u/files/a", types.ObjectStorageClassStandardIa),
				obj("x/y/uploads/u/files/a", types.ObjectStorageClassGlacier)},
			want: types.StorageClassStandardIa},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class, _ := skippedIn(t, tc.prefix, tc.recorded, tc.objects)
			assert.Equal(t, tc.want, class)
		})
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

	t.Run("a file the resume skips", func(t *testing.T) {
		for _, prefix := range []string{"x//y", "x/./y", "x//y/"} {
			t.Run(prefix, func(t *testing.T) {
				class, lister := skippedIn(t, prefix, "x/y/uploads/u/files/a", cleanedRootObjects())
				assert.Equal(t, types.StorageClassDeepArchive, class,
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
	// #2127: a prefix that cleans to the bucket root lists the bucket root's
	// files/ root of the upload, the one the resume deletes a replaced file in
	// (scopeOf). It listed none.
	t.Run("a prefix path.Join keeps has no other root; one that cleans to the bucket root lists the bucket root's", func(t *testing.T) {
		for prefix, want := range map[string][]string{
			"x/y":  {"x/y/uploads/u/"},
			"x/..": {"x/../uploads/u/", "uploads/u/files/"},
			".":    {"./uploads/u/", "uploads/u/files/"},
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
