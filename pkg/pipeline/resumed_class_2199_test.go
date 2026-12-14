package pipeline

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// TestResult_ResumedByClass pins #2199's count of what a resume found its
// upload's interrupted runs had stored, which S3 has billed since: the
// chunks it skipped, in the class each is in, counted as StoredByClass
// counts them, and what it left out of its manifest and couldn't delete
// (Undeleted). The chunks it uploaded itself aren't counted, and a run that
// resumes nothing has none.
func TestResult_ResumedByClass(t *testing.T) {
	m := storedState() // chunk 3 holds a and b, 3 B, in an object of 100 B
	m.Version = "2.1"
	m.Chunks[0].Checksum = "sha256:00" // which it proves
	p := &Pipeline{resumeIdx: newResumeIndex(m), undeleted: map[types.StorageClass]ClassTotal{
		types.StorageClassGlacierIr: {Bytes: 7, Stored: 5, Objects: 1},
	}}
	a := chunking.File{Path: "a", Size: 1, ModTime: t0}
	b := chunking.File{Path: "b", Size: 2, ModTime: t0}

	found := &Job{Chunk: chunking.Chunk{Files: files(a, b), TotalSize: 3}}
	p.addResumed(context.Background(), found, &S3UploaderConfig{Prefix: "p"})
	sent := &Job{ArchiveSize: 40}
	sent.addSent(types.StorageClassStandard)

	var r Result
	r.addStoredByClass(found)
	r.addStoredByClass(sent)
	p.addUndeleted(&r)
	assert.Equal(t, map[types.StorageClass]ClassTotal{
		types.StorageClassStandard:  {Bytes: 3, Stored: 100, Objects: 1},
		types.StorageClassGlacierIr: {Bytes: 7, Stored: 5, Objects: 1},
	}, r.ResumedByClass, "the chunk it skipped, at its object's size, and what it couldn't delete")
	assert.Equal(t, map[types.StorageClass]ClassTotal{
		types.StorageClassStandard:  {Bytes: 43, Stored: 140, Objects: 2, Estimated: true},
		types.StorageClassGlacierIr: {Bytes: 7, Stored: 5, Objects: 1},
	}, r.StoredByClass, "StoredByClass counts the chunk the resume uploaded too")

	var fresh Result
	fresh.addStoredByClass(sent)
	(&Pipeline{}).addUndeleted(&fresh)
	assert.Nil(t, fresh.ResumedByClass, "a run that resumes nothing found nothing stored")
}
