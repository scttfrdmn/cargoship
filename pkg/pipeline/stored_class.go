package pipeline

import (
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ClassTotal is what an upload stored in one storage class (#1497).
type ClassTotal struct {
	// Bytes counts as Result.TotalBytes does: a chunk's archived bytes, a
	// direct file's size. A chunk a resume found already stored counts its
	// files' bytes.
	Bytes int64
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

// addStored counts objects of bytes stored in class against j. Thread-safe: a
// direct job's files finish on several workers. An unset class is STANDARD,
// the class S3 stores an object in when the request names none.
func (j *Job) addStored(class types.StorageClass, bytes, objects int64) {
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
	t.Objects += objects
	j.storedByClass[class] = t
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
		sum.Objects += t.Objects
		r.StoredByClass[class] = sum
	}
}
