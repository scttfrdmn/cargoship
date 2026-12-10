package pipeline

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestResumedClass_ListsTheRootsTheResumeDeletesFrom pins #2127. Under
// --auto-tier a resume reads the class and size of each object its upload
// stored from one listing of the upload's roots (resumedObject), and of the
// files/ root a direct run before #2052 stored them in, under the prefix as
// path.Join cleaned it (manifest.CleanedFilesRoot). For a prefix that cleans
// to the bucket root, as x/.. and . do, that names no root. The resume takes
// a file there for the upload's own all the same, as a replaced file it
// deletes (cleanedFilesRoot, scopeOf), the bucket root's uploads/<id>/files/
// (#2107 review round 1). So one it couldn't delete was counted in the class
// configured, at the bytes its entry records, not in the class S3 lists it
// in, at the size S3 lists. The listing covers that root too now, as the
// deletion does, and only the upload's own files there.
func TestResumedClass_ListsTheRootsTheResumeDeletesFrom(t *testing.T) {
	ctx := context.Background()
	for prefix, typed := range map[string]string{"x/..": "x/../uploads/u/", ".": "./uploads/u/"} {
		t.Run(prefix, func(t *testing.T) {
			lister := &classRootLister{objects: []types.Object{
				{Key: aws.String("uploads/u/files/gone"), StorageClass: types.ObjectStorageClassGlacierIr, Size: aws.Int64(2)},
				{Key: aws.String("uploads/v/files/a"), StorageClass: types.ObjectStorageClassDeepArchive},
			}}
			p := &Pipeline{config: &PipelineConfig{S3Client: lister, S3Bucket: "b", S3Prefix: prefix, UploadID: "u",
				S3StorageClass: string(types.StorageClassStandardIa), TierSelector: &StorageTierSelector{Enabled: true},
				Quiet: true}}
			p.noteUndeleted(ctx, replacedObject{key: "uploads/u/files/gone", bytes: 3})
			assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassGlacierIr: {Bytes: 3, Stored: 2, Objects: 1}},
				p.undeleted, "the class and size S3 lists it at, at the bucket root")
			assert.Equal(t, types.StorageClassStandardIa,
				p.resumedClass(ctx, "uploads/v/files/a", types.StorageClassStandardIa), "another upload's file")
			assert.Equal(t, []string{typed, "uploads/u/files/"}, lister.listed,
				"the roots the resume deletes from (scopeOf), each once")
		})
	}
}

// TestDeleteReplaced_BooksABucketRootFileAtTheClassItsHeadReturns guards
// #2127's other half. Under a prefix that cleans to the bucket root a file
// the resume deletes there is booked deleted at the class and size its HEAD
// returns (replacedClasses, #2056 round 2, #2115), not at the class
// configured from a listing that missed its root, under --auto-tier too.
func TestDeleteReplaced_BooksABucketRootFileAtTheClassItsHeadReturns(t *testing.T) {
	for _, prefix := range []string{"x/..", "."} {
		t.Run(prefix, func(t *testing.T) {
			const file = "uploads/u/files/gone.txt"
			store := &replacedStore{held: map[string]types.ObjectStorageClass{file: types.ObjectStorageClassDeepArchive},
				sizes: map[string]int64{file: 25}}
			p := replacedPipeline(t, store, prefix, "GLACIER_IR", nil)
			p.config.TierSelector = &StorageTierSelector{Enabled: true}
			p.resumeIdx.version = manifest.ManifestVersion
			p.replacedFiles = []manifest.FileEntry{{Path: "gone.txt", S3Key: file, Size: 30}}
			_ = captureStderr(t, func() { _ = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
			_, stays := store.class(file)
			assert.False(t, stays, "deleted where the run before #2052 stored it")
			assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassDeepArchive: {Bytes: 30, Stored: 25, Objects: 1}},
				p.replacedDeleted)
		})
	}
}
