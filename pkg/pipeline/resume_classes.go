package pipeline

import (
	"context"
	"fmt"
	"maps"
	"os"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// resumedClasses is the storage class of each object stored under the upload
// a run resumes, by full key, listed once when the first stored object is
// skipped (#1497).
type resumedClasses struct {
	once  sync.Once
	byKey map[string]types.StorageClass
}

// resumedClass returns the storage class of the object at key, which the
// interrupted run stored and this resume skips, for the budget ledger (#1497).
// rule is the class this run would store it in. Without --auto-tier that is the
// configured class, the class every object is stored in. Under --auto-tier the
// interrupted run chose each class from access times, and reading a file to
// upload it can update its access time, so the rule can now name another class:
// the class is read from one listing of the upload's objects instead (one
// request per 1,000 objects). A key the listing doesn't show, or a listing that
// fails, falls back to rule.
func (p *Pipeline) resumedClass(ctx context.Context, key string, rule types.StorageClass) types.StorageClass {
	if p == nil || p.config == nil || p.config.TierSelector == nil || !p.config.TierSelector.Enabled {
		return rule
	}
	client, ok := p.config.S3Client.(listObjectsAPI)
	if !ok {
		return rule
	}
	p.resumed.once.Do(func() {
		base := manifest.UploadKey(p.config.S3Prefix, p.config.UploadID, "")
		byKey, err := listStoredClasses(ctx, client, p.config.S3Bucket, base)
		if err != nil {
			fmt.Printf("Warning: could not list the storage classes of the objects upload %s already stored (%v); "+
				"the budget records them in the class --auto-tier picks for them now\n", p.config.UploadID, err)
		}
		p.resumed.byKey = byKey
	})
	if class, ok := p.resumed.byKey[key]; ok {
		return class
	}
	return rule
}

// replacedClasses returns the storage class of each object of left, which
// the interrupted run stored and deleteReplaced deletes, as S3 lists it, by
// key. #2049 review M1: it took resumedClass's, which without --auto-tier is
// the class configured, with nothing listed. A lifecycle rule can have moved
// the object since, to GLACIER at 90 days under the archive-optimization
// template, so its early deletion was booked in the class configured, and
// the rest of its minimum was dropped. The sweep and `cargoship delete` book
// the class S3 lists, and so does this now, with or without --auto-tier: it
// lists each of the upload's roots (sweepRoots), so a state whose prefix
// stores its chunks under the legacy root is listed there too, which
// resumedClass doesn't. A key no listing shows, or what a listing that fails
// leaves out, which it warns of, falls back to the class configured.
func (p *Pipeline) replacedClasses(ctx context.Context, left map[string]replacedObject) map[string]types.StorageClass {
	configured := types.StorageClass(p.config.S3StorageClass)
	listed := map[string]types.StorageClass{}
	if client, ok := p.config.S3Client.(listObjectsAPI); ok && len(left) > 0 {
		for _, root := range p.sweepRoots() {
			byKey, err := listStoredClasses(ctx, client, p.config.S3Bucket, root)
			if err != nil {
				fmt.Fprintf(os.Stderr, "⚠️  Could not list the storage classes of the stored objects this resume "+
					"deletes (%v); the budget books the early deletion of one it doesn't list in %s, the class "+
					"configured\n", err, classOrStandard(configured))
			}
			maps.Copy(listed, byKey)
		}
	}
	classes := make(map[string]types.StorageClass, len(left))
	for key := range left {
		class, ok := listed[key]
		if !ok {
			class = configured
		}
		classes[key] = class
	}
	return classes
}

// classOrStandard is class, or STANDARD for "", as S3 reads no class.
func classOrStandard(class types.StorageClass) types.StorageClass {
	if class == "" {
		return types.StorageClassStandard
	}
	return class
}

// resumedChunkClass is resumedClass for the stored chunk a resume skips job
// for, under cfg's bucket prefix.
func (p *Pipeline) resumedChunkClass(ctx context.Context, job *Job, cfg *S3UploaderConfig) types.StorageClass {
	rule := job.chunkClass(cfg)
	chunk, ok := p.resumeIdx.storedChunkFor(job.Chunk.Files)
	if !ok {
		return rule
	}
	return p.resumedClass(ctx, objectKeyFor(cfg.Prefix, chunk.S3Key), rule)
}

// listStoredClasses lists the storage class of every object under prefix.
// S3 lists a STANDARD object's class as STANDARD; an empty one is read as
// STANDARD too.
func listStoredClasses(ctx context.Context, client listObjectsAPI, bucket, prefix string) (map[string]types.StorageClass, error) {
	out := map[string]types.StorageClass{}
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return out, fmt.Errorf("list s3://%s/%s: %w", bucket, prefix, err)
		}
		for _, o := range page.Contents {
			class := types.StorageClass(o.StorageClass)
			if class == "" {
				class = types.StorageClassStandard
			}
			out[aws.ToString(o.Key)] = class
		}
	}
	return out, nil
}
