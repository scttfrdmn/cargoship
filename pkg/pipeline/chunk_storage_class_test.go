package pipeline

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestChunkStorageClass pins the class every chunk upload path writes with
// (#1000): the multi-prefix uploader (the CLI default) used the configured class
// only on its SDK path and nothing at all on its transporter path, and ignored
// --auto-tier's pre-assigned and selected tiers on both.
func TestChunkStorageClass(t *testing.T) {
	old := time.Now().Add(-400 * 24 * time.Hour).UTC().Format(time.RFC3339)
	recent := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	selector := &StorageTierSelector{
		Enabled: true, DefaultClass: types.StorageClassStandard,
		HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true,
	}
	file := func(atime string) chunking.File {
		return chunking.File{Metadata: map[string]string{"atime": atime}}
	}
	stored := func(atime string, class types.StorageClass) chunking.File {
		return chunking.File{Metadata: map[string]string{"atime": atime, chunking.StoredTierKey: string(class)}}
	}
	tests := []struct {
		name  string
		cfg   *S3UploaderConfig
		chunk chunking.Chunk
		want  types.StorageClass
	}{
		{"configured class", &S3UploaderConfig{StorageClass: types.StorageClassStandardIa},
			chunking.Chunk{Files: []chunking.File{file(old)}}, types.StorageClassStandardIa},
		{"pre-assigned tier wins", &S3UploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector},
			chunking.Chunk{PreAssignedTier: types.StorageClassGlacier, Files: []chunking.File{file(recent)}}, types.StorageClassGlacier},
		{"selector on old files", &S3UploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector},
			chunking.Chunk{Files: []chunking.File{file(old)}}, types.StorageClassDeepArchive},
		{"one hot file keeps the chunk hot", &S3UploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector},
			chunking.Chunk{Files: []chunking.File{file(old), file(recent)}}, types.StorageClassStandard},
		{"disabled selector uses the configured class", &S3UploaderConfig{StorageClass: types.StorageClassGlacierIr, TierSelector: &StorageTierSelector{}},
			chunking.Chunk{Files: []chunking.File{file(old)}}, types.StorageClassGlacierIr},
		{"empty chunk uses the configured class", &S3UploaderConfig{StorageClass: types.StorageClassStandardIa, TierSelector: selector},
			chunking.Chunk{}, types.StorageClassStandardIa},
		// #1955 review round 2 (F1): a file a resume uploads again counts in
		// the class it was stored in, not by its access time now.
		{"a stored file keeps its stored class", &S3UploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector},
			chunking.Chunk{Files: []chunking.File{stored(recent, types.StorageClassDeepArchive), file(old)}}, types.StorageClassDeepArchive},
		{"every file stored: the warmest stored class", &S3UploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector},
			chunking.Chunk{Files: []chunking.File{stored(recent, types.StorageClassDeepArchive), stored(recent, types.StorageClassGlacier)}},
			types.StorageClassGlacier},
		{"a warmer stored class warms the chunk", &S3UploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector},
			chunking.Chunk{Files: []chunking.File{stored(old, types.StorageClassStandardIa), file(old)}}, types.StorageClassStandardIa},
		{"a hot unstored file keeps the chunk hot", &S3UploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector},
			chunking.Chunk{Files: []chunking.File{stored(old, types.StorageClassDeepArchive), file(recent)}}, types.StorageClassStandard},
		{"a class --auto-tier doesn't pick is its access time", &S3UploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector},
			chunking.Chunk{Files: []chunking.File{stored(recent, types.StorageClassGlacierIr), file(old)}}, types.StorageClassStandard},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, chunkStorageClass(tt.cfg, &tt.chunk))
		})
	}
}

// TestDirectFileStorageClass pins #1014's direct-mode rule: a direct object is
// one file, so --auto-tier picks its class from that file alone, and a tier the
// tier-aware chunker pre-assigned still wins.
func TestDirectFileStorageClass(t *testing.T) {
	old := time.Now().Add(-400 * 24 * time.Hour).UTC().Format(time.RFC3339)
	recent := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	selector := &StorageTierSelector{
		Enabled: true, DefaultClass: types.StorageClassStandard,
		HotDays: 30, ColdDays: 90, ArchiveDays: 180, FallbackToMtime: true,
	}
	file := func(atime string) chunking.File {
		return chunking.File{Metadata: map[string]string{"atime": atime}}
	}
	tests := []struct {
		name        string
		cfg         DirectUploaderConfig
		preAssigned types.StorageClass
		file        chunking.File
		want        types.StorageClass
	}{
		{"configured class without a selector", DirectUploaderConfig{StorageClass: types.StorageClassStandardIa}, "", file(old), types.StorageClassStandardIa},
		{"selector on an old file", DirectUploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector}, "", file(old), types.StorageClassDeepArchive},
		{"selector on a recent file", DirectUploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector}, "", file(recent), types.StorageClassStandard},
		{"pre-assigned tier wins", DirectUploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector}, types.StorageClassGlacier, file(recent), types.StorageClassGlacier},
		{"disabled selector", DirectUploaderConfig{StorageClass: types.StorageClassGlacierIr, TierSelector: &StorageTierSelector{}}, "", file(old), types.StorageClassGlacierIr},
		// #1955 review round 2 (F1).
		{"a stored file in its stored class", DirectUploaderConfig{StorageClass: types.StorageClassStandard, TierSelector: selector}, "",
			chunking.File{Metadata: map[string]string{"atime": recent, chunking.StoredTierKey: string(types.StorageClassGlacier)}},
			types.StorageClassGlacier},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &DirectUploaderStage{config: &tt.cfg}
			assert.Equal(t, tt.want, s.fileStorageClass(tt.preAssigned, tt.file))
		})
	}
}
