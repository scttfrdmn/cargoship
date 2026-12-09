package pipeline

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDeleteReplaced_BooksWhatS3StoresOfEach pins #2110 item 3, with #2094
// review's Low. deleteReplaced booked a chunk it deleted at its files'
// bytes, which recordResumeCost then closed, and charged early deletion on,
// as what S3 stores of a measured class: 4096 B of a chunk S3 stores 200 B
// of. Each object is booked as Undeleted books one it couldn't delete
// (replacedObject.total): a chunk at the size its entry records where that
// proves it (manifest.StoredChunkSize), else at its files' bytes, an
// estimate; a direct file at its size.
func TestDeleteReplaced_BooksWhatS3StoresOfEach(t *testing.T) {
	const file = "p/uploads/u/files/gone.txt"
	store := &replacedStore{held: map[string]types.ObjectStorageClass{
		"p/" + replacedChunk3: types.ObjectStorageClassGlacierIr, "p/" + replacedChunk4: types.ObjectStorageClassStandardIa,
		file: types.ObjectStorageClassDeepArchive}}
	p := replacedPipeline(t, store, "p", "GLACIER_IR", map[string]int64{replacedChunk3: 4096, replacedChunk4: 512})
	p.resumeIdx.version = manifest.ManifestVersion
	p.replacedChunks[0].CompressedSize, p.replacedChunks[0].Checksum = 200, "sha256:0" // chunk-3's entry proves its size
	p.replacedFiles = []manifest.FileEntry{{Path: "gone.txt", S3Key: file, Size: 30}}
	_ = captureStderr(t, func() { _ = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
	assert.Equal(t, map[types.StorageClass]ClassTotal{
		types.StorageClassGlacierIr:   {Bytes: 4096, Stored: 200, Objects: 1},
		types.StorageClassStandardIa:  {Bytes: 512, Stored: 512, Objects: 1, Estimated: true},
		types.StorageClassDeepArchive: {Bytes: 30, Stored: 30, Objects: 1},
	}, p.replacedDeleted)
}

// TestDeleteReplaced_BooksTheSizeItsHEADReads pins #2115 review's Low. The
// HEAD replacedClasses sends of each key, for its class, answers the size S3
// stores of it too (ContentLength), and it was dropped: a replaced chunk was
// booked at the size its entry records, or at its files' bytes, an estimate,
// both where it was deleted and where it couldn't be (Undeleted). It is
// booked at the size its HEAD reads now, exactly; the entry's size, or the
// estimate, only where the HEAD answers none (TestDeleteReplaced_BooksWhatS3StoresOfEach).
func TestDeleteReplaced_BooksTheSizeItsHEADReads(t *testing.T) {
	const file = "p/uploads/u/files/gone.txt"
	store := &replacedStore{
		held: map[string]types.ObjectStorageClass{"p/" + replacedChunk3: types.ObjectStorageClassGlacierIr,
			"p/" + replacedChunk4: types.ObjectStorageClassStandardIa, file: types.ObjectStorageClassDeepArchive},
		sizes:   map[string]int64{"p/" + replacedChunk3: 250, "p/" + replacedChunk4: 300, file: 30},
		refused: []string{"p/" + replacedChunk4},
	}
	p := replacedPipeline(t, store, "p", "GLACIER_IR", map[string]int64{replacedChunk3: 4096, replacedChunk4: 512})
	p.resumeIdx.version = manifest.ManifestVersion
	p.replacedChunks[0].CompressedSize, p.replacedChunks[0].Checksum = 200, "sha256:0" // its entry records 200 B
	p.replacedFiles = []manifest.FileEntry{{Path: "gone.txt", S3Key: file, Size: 30}}
	_ = captureStderr(t, func() { _ = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
	assert.Equal(t, map[types.StorageClass]ClassTotal{
		types.StorageClassGlacierIr:   {Bytes: 4096, Stored: 250, Objects: 1},
		types.StorageClassDeepArchive: {Bytes: 30, Stored: 30, Objects: 1},
	}, p.replacedDeleted, "deleted: what its HEAD read")
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandardIa: {Bytes: 512, Stored: 300, Objects: 1}}, p.undeleted,
		"left: what its HEAD read, no estimate")
}

// TestSweep_BooksWhatS3StoresOfWhatItDeletes pins #2110 item 3 for the
// sweep: what it deletes is booked at the size S3 lists each object at,
// which is what S3 stores of it, so recordResumeCost closes that of a
// measured class (ClassTotal.Stored), not nothing.
func TestSweep_BooksWhatS3StoresOfWhatItDeletes(t *testing.T) {
	var s SweepTotal
	s.noteDeleted(types.StorageClassGlacierIr, 40)
	s.noteDeleted("", 7)
	assert.Equal(t, map[types.StorageClass]ClassTotal{
		types.StorageClassGlacierIr: {Bytes: 40, Stored: 40, Objects: 1},
		types.StorageClassStandard:  {Bytes: 7, Stored: 7, Objects: 1},
	}, s.ByClass)
}
