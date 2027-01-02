package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestReplacedDirectFiles pins #1959's choice of the direct objects a resume
// deletes: those of the entries it dropped, unless an entry it keeps names
// the object too. A chunked upload's dropped entries are in chunks, which
// WithoutUnboundChunks chooses.
func TestReplacedDirectFiles(t *testing.T) {
	kept := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "keep", S3Key: "p/uploads/u/files/keep", ObjectETag: "e", Mode: new(uint32(0o644))},
		// #1959 review round 1: a duplicate names the object it shares by
		// OriginalS3Key alone, so that key is in the bound too.
		{Path: "dup", IsDuplicate: true, OriginalS3Key: "p/uploads/u/files/orig", Mode: new(uint32(0o644))},
	}}
	dropped := []manifest.FileEntry{
		{Path: "gone", S3Key: "p/uploads/u/files/gone", ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "orig", S3Key: "p/uploads/u/files/orig", ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: "unstored"},
		{Path: "gone", S3Key: "p/uploads/u/files/gone", ObjectETag: "e", Mode: new(uint32(0o644))},
	}
	direct := &Pipeline{directUploader: &DirectUploaderStage{}}
	assert.Equal(t, []manifest.FileEntry{{Path: "gone", S3Key: "p/uploads/u/files/gone", ObjectETag: "e", Mode: new(uint32(0o644))}},
		direct.replacedDirectFiles(kept, dropped))
	assert.Nil(t, direct.replacedDirectFiles(kept, nil))
	assert.Nil(t, (&Pipeline{}).replacedDirectFiles(kept, dropped), "a chunked run deletes no file object")
}

// TestResult_CountsTheUndeleted pins #1959's count of what a resume left out
// of its manifest and couldn't delete: StoredObjects and StoredByClass include
// it, so the budget ledger records it, with what S3 stores of it (#1702) and
// whether that is an estimate (#2094 review).
func TestResult_CountsTheUndeleted(t *testing.T) {
	tests := []struct {
		name        string
		r           Result
		undeleted   map[types.StorageClass]ClassTotal
		wantObjects int64
		wantByClass map[types.StorageClass]ClassTotal
		wantLeft    ClassTotal
	}{
		{name: "none", r: Result{TotalChunks: 3, StoredByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 30, Objects: 3}}},
			wantObjects: 3, wantByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 30, Objects: 3}}},
		{name: "a chunk", r: Result{TotalChunks: 3, StoredByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 30, Objects: 3}}},
			undeleted:   map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 7, Stored: 5, Objects: 1}},
			wantObjects: 4, wantByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 37, Stored: 5, Objects: 4}},
			wantLeft: ClassTotal{Bytes: 7, Stored: 5, Objects: 1}},
		{name: "a chunk, its size an estimate", r: Result{TotalChunks: 3,
			StoredByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 30, Stored: 9, Objects: 3}}},
			undeleted:   map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 7, Stored: 7, Objects: 1, Estimated: true}},
			wantObjects: 4, wantByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 37, Stored: 16, Objects: 4,
				Estimated: true}},
			wantLeft: ClassTotal{Bytes: 7, Stored: 7, Objects: 1, Estimated: true}},
		{name: "direct files in two classes", r: Result{DirectUpload: true, TotalFiles: 5},
			undeleted: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 2, Stored: 2, Objects: 1},
				"GLACIER_IR": {Bytes: 3, Stored: 3, Objects: 2}},
			wantObjects: 8, wantByClass: map[types.StorageClass]ClassTotal{"STANDARD": {Bytes: 2, Stored: 2, Objects: 1},
				"GLACIER_IR": {Bytes: 3, Stored: 3, Objects: 2}},
			wantLeft: ClassTotal{Bytes: 5, Stored: 5, Objects: 3}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{undeleted: tc.undeleted}
			r := tc.r
			p.addUndeleted(&r)
			assert.Equal(t, tc.wantLeft, r.Undeleted)
			assert.Equal(t, tc.wantObjects, r.StoredObjects())
			assert.Equal(t, tc.wantByClass, r.StoredByClass)
		})
	}
}

// TestNoteUndeleted_CountsAnObjectInTheClassS3Has pins #1959 review round 1,
// M6: an object a resume couldn't delete is counted in the class S3 lists it
// in under --auto-tier, where the interrupted run chose each object's class,
// and in the upload's class otherwise (STANDARD when that is unset).
func TestNoteUndeleted_CountsAnObjectInTheClassS3Has(t *testing.T) {
	const key = "p/uploads/u/shard-0/chunk-0.tar.zst"
	listed := func() *fakeClassLister {
		return &fakeClassLister{pages: [][]types.Object{{{Key: aws.String(key), StorageClass: types.ObjectStorageClassGlacierIr}}}}
	}
	tests := []struct {
		name   string
		tier   *StorageTierSelector
		config string
		want   types.StorageClass
	}{
		{name: "auto-tier", tier: &StorageTierSelector{Enabled: true}, config: "STANDARD_IA", want: types.StorageClassGlacierIr},
		{name: "one class", config: "STANDARD_IA", want: types.StorageClassStandardIa},
		{name: "no class set", want: types.StorageClassStandard},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := resumedPipeline(listed(), tc.tier)
			p.config.S3StorageClass = tc.config
			p.noteUndeleted(context.Background(), replacedObject{key: key, bytes: 3})
			p.noteUndeleted(context.Background(), replacedObject{key: key, bytes: 4})
			assert.Equal(t, map[types.StorageClass]ClassTotal{tc.want: {Bytes: 7, Objects: 2}}, p.undeleted)
		})
	}
}

// TestNoteDropped pins #1959 review round 1, F3: the files a resume leaves
// out because the source no longer has them are named on stderr, by how many
// there are and then the first ten, relative to the source root, each once.
func TestNoteDropped(t *testing.T) {
	track := true
	entries := func(names ...string) []manifest.FileEntry {
		var out []manifest.FileEntry
		for _, n := range names {
			out = append(out, manifest.FileEntry{Path: "/src/" + n})
		}
		return out
	}
	var twelve []string
	for i := range 12 {
		twelve = append(twelve, fmt.Sprintf("d/f%02d", i))
	}
	tests := []struct {
		name    string
		m       manifest.Manifest
		dropped []manifest.FileEntry
		want    string
	}{
		{name: "none", m: manifest.Manifest{UploadID: "u", SourcePath: "/src"}},
		{name: "one", m: manifest.Manifest{UploadID: "u", SourcePath: "/src"}, dropped: entries("a"),
			want: "⚠️  1 file upload u stored is not in /src now, so the resume leaves it out of the upload:\n     a\n"},
		{name: "a split file's parts", m: manifest.Manifest{UploadID: "u", SourcePath: "/src/"},
			dropped: append(entries("big", "big"), entries("a")...),
			want:    "⚠️  2 files upload u stored are not in /src/ now, so the resume leaves them out of the upload:\n     a\n     big\n"},
		{name: "tracked deletes", m: manifest.Manifest{UploadID: "u", SourcePath: "/src", PreviousManifestID: "v1",
			TrackDeletes: track}, dropped: entries("a"),
			want: "⚠️  1 file upload u stored is not in /src now, so the resume leaves it out of the upload, and records " +
				"it deleted:\n     a\n"},
		{name: "twelve", m: manifest.Manifest{UploadID: "u", SourcePath: "/src"}, dropped: entries(twelve...),
			want: "⚠️  12 files upload u stored are not in /src now, so the resume leaves them out of the upload:\n" +
				"     d/f00\n     d/f01\n     d/f02\n     d/f03\n     d/f04\n     d/f05\n     d/f06\n     d/f07\n     d/f08\n" +
				"     d/f09\n     and 2 more\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			noteDropped(&b, &tc.m, tc.dropped)
			assert.Equal(t, tc.want, b.String())
		})
	}
}

// TestRefuseNoStoredFiles pins #1959 review round 1: a resume whose source
// holds none of the files its upload stored is refused before it stores or
// deletes anything, naming the root the upload records and the way on; one
// that holds any of them, as a regular file, goes ahead.
func TestRefuseNoStoredFiles(t *testing.T) {
	src := t.TempDir()
	slash := filepath.ToSlash(src)
	m := &manifest.Manifest{SourcePath: slash, Files: []manifest.FileEntry{
		{Path: slash + "/a", S3Key: "uploads/u/shard-0/chunk-0.tar.zst"},
		{Path: slash + "/b", S3Key: "uploads/u/shard-0/chunk-0.tar.zst"},
		{Path: slash + "/never", S3Key: ""},
	}}
	p := &Pipeline{config: &PipelineConfig{S3Bucket: "bkt", S3Prefix: "p/", UploadID: "u"}, resumeSource: slash,
		resumeIdx: newResumeIndex(m)}
	assert.NoError(t, (&Pipeline{config: p.config}).refuseNoStoredFiles(), "a run that resumes nothing")
	require.NoError(t, os.WriteFile(filepath.Join(src, "never"), nil, 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(src, "a"), 0o700))

	err := p.refuseNoStoredFiles()
	var refused *NoStoredFilesError
	require.ErrorAs(t, err, &refused, "a file it never stored, and a directory by a stored file's name, aren't the files")
	assert.Equal(t, NoStoredFilesError{UploadID: "u", Root: slash, Upload: "s3://bkt/p/uploads/u", Stored: 2}, *refused)
	assert.Contains(t, err.Error(), "it stored 2 files from "+slash+", and none of them is there now")
	assert.Contains(t, err.Error(), "nothing was stored or deleted, and the resume state is kept")
	assert.Contains(t, err.Error(), "`cargoship resume clean u`, delete what it stored with `cargoship delete s3://bkt/p/uploads/u`")

	require.NoError(t, os.WriteFile(filepath.Join(src, "b"), nil, 0o600))
	assert.NoError(t, p.refuseNoStoredFiles(), "one stored file is there")
}

// TestResumeRoot pins #1959 review round 1, F2: a resume scans the source by
// the spelling its upload records.
func TestResumeRoot(t *testing.T) {
	for _, tc := range []struct{ recorded, root, want string }{
		{recorded: "", root: "/given", want: "/given"},
		{recorded: "/src", root: "/src/", want: "/src/"},
		{recorded: "/Volumes/Data/src", root: "/volumes/data/src", want: filepath.FromSlash("/Volumes/Data/src")},
		{recorded: "/src", root: "/link", want: filepath.FromSlash("/src")},
	} {
		assert.Equal(t, tc.want, resumeRoot(tc.recorded, tc.root), "%s scanned as %s", tc.recorded, tc.root)
	}
}
