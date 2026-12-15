package pipeline

import (
	"context"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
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
	// found stored, the size the --auto-tier listing gives it, or else its
	// object's size as its manifest entry records it
	// (manifest.StoredChunkSize) (resumedChunkBytes); and an object a resume
	// left billed (Result.Undeleted), the same, or a listed object's size.
	// Where none of those is known it counts the bytes, and sets Estimated.
	Stored int64
	// Objects is the data objects stored: chunks, or direct files.
	Objects int64
	// Estimated is set when Stored includes bytes the budget can't take as
	// what S3 stores (#2094 review): an estimate, a chunk's files' bytes for
	// its object's, or the parts of an open multipart upload, which S3 bills
	// and no listing shows. Result.StoredBytes is then 0, not known, and the
	// budget records the class's entry on its raw bytes, which reconcile
	// measures, rather than as measured, whose excess over the listing
	// reconcile books deleted, with an early-deletion charge.
	Estimated bool
}

// add adds o to t.
func (t *ClassTotal) add(o ClassTotal) {
	t.Bytes += o.Bytes
	t.Stored += o.Stored
	t.Objects += o.Objects
	t.Estimated = t.Estimated || o.Estimated
}

// SmallTotal is, of a class's objects (ClassTotal.Objects), those whose
// sizes a run knows, Sized, and of them those under 128 KB, of what S3
// stores of each, Small (#2198). S3 bills each object in STANDARD_IA,
// ONEZONE_IA and GLACIER_IR at no less than 128 KB, and charges
// INTELLIGENT_TIERING's fee on each of 128 KB or more. A class's average
// object size can't say what that bills a mix of sizes.
type SmallTotal struct {
	Sized int64
	Small pricingfallback.SmallObjects
}

// add counts o, one object of a known size, in t, unless what S3 stores of
// it is an estimate.
func (t *SmallTotal) add(o ClassTotal) {
	if o.Objects != 1 || o.Estimated {
		return
	}
	t.Sized++
	t.Small.Add(o.Stored)
}

// plus is t and o, summed.
func (t SmallTotal) plus(o SmallTotal) SmallTotal {
	t.Sized += o.Sized
	t.Small.Objects += o.Small.Objects
	t.Small.Bytes += o.Small.Bytes
	return t
}

// SmallObjectsIn is, of what the run stored in class (StoredByClass), the
// objects under 128 KB, their count and what S3 stores of them (#2198):
// what the budget bills each at the class's minimum by. nil where the run
// doesn't know each object's size, which the budget then bills on the
// objects' average size: a class with an object a resume found and
// couldn't size, what it left out of its manifest and couldn't delete, or
// where what S3 stores of it is an estimate (ClassTotal.Estimated).
func (r *Result) SmallObjectsIn(class types.StorageClass) *pricingfallback.SmallObjects {
	if r == nil {
		return nil
	}
	t, sized := r.StoredByClass[class], r.SmallByClass[class]
	if t.Estimated || t.Objects <= 0 || sized.Sized != t.Objects {
		return nil
	}
	small := sized.Small
	return &small
}

// SmallObjects is SmallObjectsIn of every class the run stored in, summed,
// of its StoredObjects: nil unless each class's is known, and the classes
// hold every object StoredObjects counts (a direct resume's counts the files
// it found stored, which no class does), or the run stored nothing.
func (r *Result) SmallObjects() *pricingfallback.SmallObjects {
	if r == nil || len(r.StoredByClass) == 0 {
		return nil
	}
	var sum pricingfallback.SmallObjects
	var objects int64
	for class, t := range r.StoredByClass {
		s := r.SmallObjectsIn(class)
		if s == nil {
			return nil
		}
		sum.Objects += s.Objects
		sum.Bytes += s.Bytes
		objects += t.Objects
	}
	if objects != r.StoredObjects() {
		return nil
	}
	return &sum
}

// DeletedSmallIn is, of what the run deleted in class that a stopped run
// stored, the sweep's (Swept.ByClass) and deleteReplaced's
// (ReplacedDeleted), the objects under 128 KB, their count and what S3
// stored of them (#2275): what the budget bills each at the class's
// minimum by, and its early deletion. nil where the run doesn't know each
// one's size, as for an object deleteReplaced deleted whose size is an
// estimate, which the budget then bills on the objects' average size, and
// where it deleted none.
func (r *Result) DeletedSmallIn(class types.StorageClass) *pricingfallback.SmallObjects {
	if r == nil {
		return nil
	}
	swept, replaced := r.Swept.ByClass[class], r.ReplacedDeleted[class]
	objects := swept.Objects + replaced.Objects
	sized := r.Swept.SmallByClass[class].plus(r.ReplacedSmallByClass[class])
	if objects <= 0 || sized.Sized != objects {
		return nil
	}
	small := sized.Small
	return &small
}

// addSmallByClass adds, of what j stored in each class, the objects whose
// sizes it knows, and those under 128 KB, to r.SmallByClass (#2198).
func (r *Result) addSmallByClass(j *Job) {
	j.storedByClassMu.Lock()
	defer j.storedByClassMu.Unlock()
	for class, t := range j.smallByClass {
		if r.SmallByClass == nil {
			r.SmallByClass = make(map[types.StorageClass]SmallTotal, len(j.smallByClass))
		}
		r.SmallByClass[class] = r.SmallByClass[class].plus(t)
	}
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
	j.addTotal(class, ClassTotal{Bytes: bytes, Stored: stored, Objects: objects})
}

// addTotal is addStored of o.
func (j *Job) addTotal(class types.StorageClass, o ClassTotal) {
	if class == "" {
		class = types.StorageClassStandard
	}
	j.storedByClassMu.Lock()
	defer j.storedByClassMu.Unlock()
	if j.storedByClass == nil {
		j.storedByClass = make(map[types.StorageClass]ClassTotal, 1)
	}
	t := j.storedByClass[class]
	t.add(o)
	j.storedByClass[class] = t
	// #2198: and of one object, its size.
	if j.smallByClass == nil {
		j.smallByClass = make(map[types.StorageClass]SmallTotal, 1)
	}
	sized := j.smallByClass[class]
	sized.add(o)
	j.smallByClass[class] = sized
}

// addSent counts j's chunk, which its upload stored in class (#1497, #1702):
// the bytes archived, and what S3 stores of them (storedChunkBytes).
func (j *Job) addSent(class types.StorageClass) {
	stored, estimated := j.storedChunkBytes()
	j.addTotal(class, ClassTotal{Bytes: atomic.LoadInt64(&j.ArchiveSize), Stored: stored, Objects: 1, Estimated: estimated})
}

// addResumed counts the stored chunk a resume skips for job, in the class
// the interrupted run stored it in (resumedChunkClass, #1497): its files'
// bytes, which the interrupted run archived (#1820), and what S3 stores of
// it (resumedChunkBytes, #1702). #2199: in Result.ResumedByClass too, since
// S3 has billed it since that run.
func (p *Pipeline) addResumed(ctx context.Context, job *Job, cfg *S3UploaderConfig) {
	class := p.resumedChunkClass(ctx, job, cfg)
	stored, estimated := p.resumedChunkBytes(ctx, job, cfg)
	t := ClassTotal{Bytes: job.Chunk.TotalSize, Stored: stored, Objects: 1, Estimated: estimated}
	job.addTotal(class, t)
	job.addFound(class, t)
}

// addFound counts o, which a resume found stored in class, in j's
// resumedByClass (#2199). An unset class is STANDARD, as for addTotal.
func (j *Job) addFound(class types.StorageClass, o ClassTotal) {
	if class == "" {
		class = types.StorageClassStandard
	}
	j.storedByClassMu.Lock()
	defer j.storedByClassMu.Unlock()
	if j.resumedByClass == nil {
		j.resumedByClass = make(map[types.StorageClass]ClassTotal, 1)
	}
	t := j.resumedByClass[class]
	t.add(o)
	j.resumedByClass[class] = t
}

// storedChunkBytes is what S3 stores of j's uploaded chunk (#1702): the bytes
// of its archive stream the upload sent, which are the object, since a
// failed attempt is retried only before it read any (retryableAfter). Where
// none were counted, the bytes archived, an estimate (ClassTotal.Estimated).
func (j *Job) storedChunkBytes() (stored int64, estimated bool) {
	if n := j.ArchiveBytesConsumed(); n > 0 {
		return n, false
	}
	return atomic.LoadInt64(&j.ArchiveSize), true
}

// resumedChunkBytes is what S3 stores of the chunk a resume skips for job
// (#1702): under --auto-tier, the size S3 lists it at, in the listing the
// resume makes for its class (resumedSize); else its object's size, as the
// interrupted run's manifest records it, where that is the bytes it wrote
// (manifest.StoredChunkSize); else the bytes of its files,
// job.Chunk.TotalSize, an estimate (ClassTotal.Estimated, #2094 review).
func (p *Pipeline) resumedChunkBytes(ctx context.Context, job *Job, cfg *S3UploaderConfig) (stored int64, estimated bool) {
	if p != nil && p.resumeIdx != nil {
		if chunk, ok := p.resumeIdx.storedChunkFor(job.Chunk.Files); ok {
			if n, ok := p.resumedSize(ctx, objectKeyFor(cfg.Prefix, chunk.S3Key)); ok {
				return n, false
			}
			if n := manifest.StoredChunkSize(&chunk, p.resumeIdx.version); n > 0 {
				return n, false
			}
		}
	}
	return job.Chunk.TotalSize, true
}

// addStoredByClass adds what j stored in each class to r.StoredByClass, and
// what of it a resume found stored to r.ResumedByClass (#2199).
func (r *Result) addStoredByClass(j *Job) {
	j.storedByClassMu.Lock()
	defer j.storedByClassMu.Unlock()
	addClassTotals(&r.StoredByClass, j.storedByClass)
	addClassTotals(&r.ResumedByClass, j.resumedByClass)
}

// addClassTotals adds each class's total of from to *to, making *to when it
// is nil and from has any.
func addClassTotals(to *map[types.StorageClass]ClassTotal, from map[types.StorageClass]ClassTotal) {
	for class, t := range from {
		if *to == nil {
			*to = make(map[types.StorageClass]ClassTotal, len(from))
		}
		sum := (*to)[class]
		sum.add(t)
		(*to)[class] = sum
	}
}

// StoredBytes returns what S3 stores of the run's upload in every class
// (ClassTotal.Stored), which the budget prices its storage on (#1702), or 0,
// not known, when a class's includes an estimate (ClassTotal.Estimated).
func (r *Result) StoredBytes() int64 {
	var n int64
	for _, t := range r.StoredByClass {
		if t.Estimated {
			return 0
		}
		n += t.Stored
	}
	return n
}
