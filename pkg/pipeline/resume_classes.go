package pipeline

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// resumedClasses is the storage class of each object stored under the upload
// a run resumes, by full key, listed once when the first stored object is
// skipped (#1497), and the size it is listed at (#2094 review).
type resumedClasses struct {
	once  sync.Once
	byKey map[string]listedObject
}

// listedObject is an object as listStoredClasses lists it: its class, and its
// size, 0 where the listing gives none.
type listedObject struct {
	class types.StorageClass
	size  int64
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
//
// #2064: the listing is of each of the upload's roots (sweepRoots), as the
// sweep's is. It listed only the upload's own uploads/<id>/ under the prefix
// normalized, so a resume state saved before #1012 with a prefix such as
// "p/", whose chunks are stored at p//uploads/<id>/…, found none of them:
// each stored chunk it skipped, the tier its scan gave a stored file, and
// each chunk it couldn't delete took the class this run picks, not the one S3
// holds it in. Its direct files are under the first root, as buildS3Key keys
// them as the manifests are keyed (#2052). A root whose listing fails is
// warned of, and the pages it read and the other roots' listings still count.
//
// #2095 item 2: a run before #2052 stored a direct file under a prefix with
// an interior "//", or a "." or ".." segment, under the prefix cleaned
// (x/y/uploads/<id>/files/… under x//y), which neither root is, and a resume
// skips it there (storedAtKey). It took rule, and so did such a file the
// resume couldn't delete. The upload's own files/ root under the prefix
// cleaned (cleanedFilesRoot) is listed too. Each key is looked up exactly:
// the one the file's entry records (storedFileClass, noteUndeleted). The
// listing is read only, for the class, and only of the upload's files: the
// cleaned prefix's other uploads, and their chunks, aren't listed (#2088
// review H1).
//
// #2127: that root was manifest.CleanedFilesRoot's, which names none for a
// prefix that cleans to the bucket root, as x/.. and . do. The resume deletes
// a replaced file in the bucket root's uploads/<id>/files/ there all the same
// (scopeOf), so one it couldn't delete took rule, at its entry's bytes. The
// listing covers the root the deletion does.
func (p *Pipeline) resumedClass(ctx context.Context, key string, rule types.StorageClass) types.StorageClass {
	if o, ok := p.resumedObject(ctx, key); ok {
		return o.class
	}
	return rule
}

// resumedSize returns the size S3 lists the object at key at, in the listing
// resumedClass makes under --auto-tier, and whether it lists one (#2094
// review): what S3 stores of an object the interrupted run stored, which the
// budget prices it on.
func (p *Pipeline) resumedSize(ctx context.Context, key string) (int64, bool) {
	o, ok := p.resumedObject(ctx, key)
	return o.size, ok && o.size > 0
}

// resumedObject returns the object at key as resumedClass's listing lists it,
// listing the upload's roots on the first call. Without --auto-tier, or an S3
// client that lists, there is no listing.
func (p *Pipeline) resumedObject(ctx context.Context, key string) (listedObject, bool) {
	if p == nil || p.config == nil || p.config.TierSelector == nil || !p.config.TierSelector.Enabled {
		return listedObject{}, false
	}
	client, ok := p.config.S3Client.(listObjectsAPI)
	if !ok {
		return listedObject{}, false
	}
	cleaned := p.cleanedFilesRoot()
	p.resumed.once.Do(func() {
		p.resumed.byKey = map[string]listedObject{}
		roots := p.sweepRoots()
		if cleaned != "" {
			roots = append(roots, cleaned)
		}
		for _, root := range roots {
			byKey, err := listStoredClasses(ctx, client, p.config.S3Bucket, root)
			if err != nil {
				_, _ = fmt.Fprintf(termsafe.Stderr(), "Warning: could not list the storage classes of the objects upload %s already stored (%v); "+
					"the budget records them in the class --auto-tier picks for them now\n", p.config.UploadID, err)
			}
			maps.Copy(p.resumed.byKey, byKey)
		}
	})
	o, ok := p.resumed.byKey[key]
	return o, ok
}

// storedFileClass is resumedClass for the direct file f a resume skips,
// which this run keys at key (DirectUploaderConfig.StoredClass): the class of
// the object at the key f's entry records, the object the skip keeps the
// entry naming (storedDirectFile), as noteUndeleted looks up a replaced
// one's.
//
// #2103 review, Lows 1 and 2: it looked up this run's key, then its form
// cleaned, whichever the entry records. So the file took the class of an
// object the entry doesn't name, one an upload at the cleaned prefix under
// the same ID stored there, or one at this run's key beside the one the
// entry records under the prefix cleaned. A prefix with a leading slash, as
// a state before #1012 carries, has no cleaned root, so its file, stored
// at /x/uploads/<id>/files/…, took rule.
func (p *Pipeline) storedFileClass(ctx context.Context, f chunking.File, key string, rule types.StorageClass) types.StorageClass {
	if p != nil {
		if e, ok := p.resumeIdx.storedDirectFile(f, key); ok {
			key = e.S3Key
		}
	}
	return p.resumedClass(ctx, key, rule)
}

// replacedClassTimeout bounds replacedClasses' reads, which get at most half
// of what is left of their context's deadline, so the deletes after them keep
// the rest (#2056 review round 2). A var so tests can shorten it.
var replacedClassTimeout = 10 * time.Second

// replacedHeads is how many HeadObject requests replacedClasses keeps in
// flight.
const replacedHeads = 8

// replacedClasses returns the storage class S3 holds each of keys in, objects
// the interrupted run stored that deleteReplaced deletes, the size S3 stores
// of each it read one for (sizes), and the keys S3 doesn't hold (gone), for
// the budget's early-deletion booking.
//
// #2115 review: the HEAD that reads a key's class answers its size too
// (ContentLength), and it was dropped, so a replaced chunk was booked at the
// size its entry records, or at its files' bytes, an estimate. One whose HEAD
// answers no size is left out of sizes.
//
// #2049 review M1: it took resumedClass's, which without --auto-tier is the
// class configured, with nothing read. A lifecycle rule can have moved the
// object since, to GLACIER at 90 days under the archive-optimization
// template, so its early deletion was booked in the class configured, and
// the rest of its minimum was dropped. The sweep and `cargoship delete` book
// the class S3 lists, and so does this, with or without --auto-tier.
//
// #2056 review round 2: round 1 listed each of the upload's roots on the
// deletes' bound, so a large upload's listing used it up, and every delete
// then failed. It sends one HEAD per key instead, replacedHeads at a time:
// a resume replaces a few objects, and a HEAD reads the exact key, archived
// or under a legacy root alike. The HEADs have a bound of their own, a child
// of ctx (replacedClassTimeout). A key S3 answers 404 for isn't stored (N1),
// so nothing is booked for it. One whose HEAD fails, is denied or runs out of
// time falls back to the class configured, and one warning says so, and that
// S3 may bill more than is booked if a lifecycle rule moved it.
//
// #2056 review round 3: once the bound runs out, no HEAD is started for the
// keys left (N2): they are unread, as a HEAD on the expired bound would be.
// The warning names one error, the first S3 denied when it denied any, since
// a policy is the one a user can fix, and says which (N3): it named whichever
// finished first, so a 5xx could hide the 403.
func (p *Pipeline) replacedClasses(ctx context.Context, client headObjectAPI, keys []string) (
	classes map[string]types.StorageClass, sizes map[string]int64, gone map[string]bool) {
	configured := types.StorageClass(p.config.S3StorageClass)
	bound := replacedClassTimeout
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline)/2 < bound {
		bound = time.Until(deadline) / 2
	}
	hctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	classes, sizes, gone = make(map[string]types.StorageClass, len(keys)), make(map[string]int64, len(keys)), map[string]bool{}
	var (
		mu     sync.Mutex
		wg     sync.WaitGroup
		unread unreadClasses
	)
	sem := make(chan struct{}, replacedHeads)
	for i, key := range keys {
		sem <- struct{}{}
		if err := hctx.Err(); err != nil {
			<-sem
			mu.Lock()
			for _, k := range keys[i:] {
				classes[k] = configured
			}
			unread.note(len(keys)-i, fmt.Errorf("the reads' bound of %s ran out: %w", bound.Round(time.Millisecond), err))
			mu.Unlock()
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out, err := client.HeadObject(hctx, &s3.HeadObjectInput{Bucket: aws.String(p.config.S3Bucket),
				Key: aws.String(key)})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				classes[key] = classOrStandard(out.StorageClass)
				if out.ContentLength != nil {
					sizes[key] = *out.ContentLength
				}
			case manifest.IsNotFound(err):
				gone[key] = true
			default:
				classes[key] = configured
				unread.note(1, err)
			}
		}()
	}
	wg.Wait()
	if unread.n > 0 {
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not read the storage class of %d %s this resume deletes (%s), so the "+
			"budget books the early deletion of %s in %s, the class configured. If a lifecycle rule moved %s to "+
			"another class since it was stored, S3 may bill more than is booked\n", unread.n,
			plural(unread.n, "stored object", "stored objects"), unread.why(), plural(unread.n, "it", "them"),
			classOrStandard(configured), plural(unread.n, "it", "one"))
	}
	return classes, sizes, gone
}

// unreadClasses is the count of replacedClasses' keys whose class wasn't
// read, and the error its warning names: the first S3 denied, or, when it
// denied none, the first.
type unreadClasses struct {
	n      int
	err    error
	denied bool
}

// note counts n keys unread for err.
func (u *unreadClasses) note(n int, err error) {
	u.n += n
	if denied := deniedHead(err); u.err == nil || (denied && !u.denied) {
		u.err, u.denied = err, denied
	}
}

// why is the warning's reason: the error, and, for more than one key, which
// of theirs it is.
func (u *unreadClasses) why() string {
	switch {
	case u.n == 1:
		return u.err.Error()
	case u.denied:
		return "the first of them S3 denied: " + u.err.Error()
	}
	return "the first of them: " + u.err.Error()
}

// deniedHead reports whether err is S3 refusing a HeadObject: a 403, which
// for a HEAD has no body to name a code. An archived object's HEAD isn't
// refused, as its GET is.
func deniedHead(err error) bool {
	var re *awshttp.ResponseError
	return errors.As(err, &re) && re.HTTPStatusCode() == http.StatusForbidden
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

// listStoredClasses lists the storage class of every object under prefix,
// and its size. S3 lists a STANDARD object's class as STANDARD; an empty one
// is read as STANDARD too.
func listStoredClasses(ctx context.Context, client listObjectsAPI, bucket, prefix string) (map[string]listedObject, error) {
	out := map[string]listedObject{}
	pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix)})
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
			out[aws.ToString(o.Key)] = listedObject{class: class, size: aws.ToInt64(o.Size)}
		}
	}
	return out, nil
}
