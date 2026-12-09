package pipeline

import (
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// ClassTotal is what an upload stored in one storage class (#1497).
type ClassTotal struct {
	// Bytes counts as Result.TotalBytes does: a chunk's archived bytes, a
	// direct file's size. A chunk a resume found already stored counts its
	// files' bytes.
	Bytes int64
	// Stored is what S3 stores of them, which their storage is billed on
	// (#1702): an uploaded chunk's object, the archive bytes it was sent
	// (storedChunkBytes); a direct file's object, its size; a chunk a resume
	// found stored, its object's size as its manifest entry records it
	// (manifest.StoredChunkSize), or its files' bytes where that isn't known;
	// and an object a resume left billed (Result.Undeleted), its Bytes. Set
	// in Result.StoredByClass only.
	Stored int64
	// Objects is the data objects stored: chunks, or direct files.
	Objects int64
}

// chunkClass returns the storage class of job's chunk object
// (chunkStorageClass), chosen on the first call, so every upload attempt and
// the budget ledger see the same class (#1497).
func (j *Job) chunkClass(cfg *S3UploaderConfig) types.StorageClass {
	j.classOnce.Do(func() { j.class = chunkStorageClass(cfg, &j.Chunk) })
	return j.class
}

// addStored counts objects of bytes stored in class against j, which S3
// stores as stored bytes (ClassTotal.Stored). Thread-safe: a direct job's
// files finish on several workers. An unset class is STANDARD, the class S3
// stores an object in when the request names none.
func (j *Job) addStored(class types.StorageClass, bytes, stored, objects int64) {
	if class == "" {
		class = types.StorageClassStandard
	}
	j.storedByClassMu.Lock()
	defer j.storedByClassMu.Unlock()
	if j.storedByClass == nil {
		j.storedByClass = make(map[types.StorageClass]ClassTotal, 1)
	}
	t := j.storedByClass[class]
	t.Bytes += bytes
	t.Stored += stored
	t.Objects += objects
	j.storedByClass[class] = t
}

// storedChunkBytes is what S3 stores of j's uploaded chunk (#1702): the bytes
// of its archive stream the upload sent, which are the object, since a
// failed attempt is retried only before it read any (retryableAfter). Where
// none were counted, the bytes archived, which errs high for compressible
// data.
func (j *Job) storedChunkBytes() int64 {
	if n := j.ArchiveBytesConsumed(); n > 0 {
		return n
	}
	return atomic.LoadInt64(&j.ArchiveSize)
}

// resumedChunkBytes is what S3 stores of the chunk a resume skips for job
// (#1702): its object's size, as the interrupted run's manifest records it,
// where that is the bytes it wrote (manifest.StoredChunkSize), else the bytes
// of its files, job.Chunk.TotalSize, which errs high.
func (p *Pipeline) resumedChunkBytes(job *Job) int64 {
	if p != nil && p.resumeIdx != nil {
		if chunk, ok := p.resumeIdx.storedChunkFor(job.Chunk.Files); ok {
			if n := manifest.StoredChunkSize(&chunk, p.resumeIdx.version); n > 0 {
				return n
			}
		}
	}
	return job.Chunk.TotalSize
}

// addStoredByClass adds what j stored in each class to r.StoredByClass.
func (r *Result) addStoredByClass(j *Job) {
	j.storedByClassMu.Lock()
	defer j.storedByClassMu.Unlock()
	for class, t := range j.storedByClass {
		if r.StoredByClass == nil {
			r.StoredByClass = make(map[types.StorageClass]ClassTotal, len(j.storedByClass))
		}
		sum := r.StoredByClass[class]
		sum.Bytes += t.Bytes
		sum.Stored += t.Stored
		sum.Objects += t.Objects
		r.StoredByClass[class] = sum
	}
}

// StoredBytes returns what S3 stores of the run's upload in every class
// (ClassTotal.Stored), which the budget prices its storage on (#1702).
func (r *Result) StoredBytes() int64 {
	var n int64
	for _, t := range r.StoredByClass {
		n += t.Stored
	}
	return n
}
