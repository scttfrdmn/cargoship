package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// headObjectAPI is the S3 call of the resume's reads of one object each:
// refuseCompletedResume's of a final manifest, replacedClasses', and the
// skip check's where its listing failed (storedObjectsAPI).
type headObjectAPI interface {
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// storedObjectsAPI is the S3 calls the resume skip check makes; *s3.Client
// satisfies it. It lists the upload's root, and HEADs an object only where
// that listing failed, or there is no root to list (#2270:
// resumeIndex.storedSize).
type storedObjectsAPI interface {
	listObjectsAPI
	headObjectAPI
}

// resumeIndex is a snapshot of what a resumed upload had already stored, taken
// from its partial manifest before the re-scan starts (#904).
//
// Resume used to skip a chunk whenever a stored chunk had the same ID. Chunk IDs
// come from a per-run counter shared by concurrent scan batches, so they are not
// stable between runs: the same ID can name a different set of files. Skipping
// on an ID match left files bound to objects that do not hold them. The index lets
// a chunk be skipped only when a stored chunk holds exactly the same files, each
// with the same size and modification time.
type resumeIndex struct {
	entries  map[string]manifest.FileEntry // path#part -> stored entry
	perChunk map[string]int                // chunk S3Key -> stored entries bound to it
	// perChunkBytes is the size of the stored entries bound to each chunk,
	// what the budget counts of one a resume couldn't delete (#1959).
	perChunkBytes map[string]int64
	chunks        map[string]manifest.ChunkEntry // uploaded chunks by S3Key
	// version is the format of the manifest the chunks are read from, which
	// says whether a chunk's CompressedSize is its object's (#1702).
	version string
	// nextChunkID is above every chunk ID the stored state uses, so a new chunk's
	// key (derived from its ID) can never overwrite a stored chunk object.
	nextChunkID int
	// prefix is the upload's prefix, as its manifest records it, which the
	// readers resolve its keys under (storedAtKey).
	prefix string
	// listed is what the skip check listed of the objects S3 holds under
	// the upload (#2270).
	listed storedListings
	// matched holds, for each entry, by path#part, whose file recheckStored
	// re-read and found still at its recorded checksum, the identity and
	// status change time of the file it read (#2369, and its review). It is
	// written before the stages start, and only read after. sourcePath and
	// mounts are what the skip opens a file under to check it is still that
	// file (stillAsReread).
	matched    map[string]recheckStat
	sourcePath string
	mounts     *smbMounts
	// storedOver is whether sameObject has warned of an object stored over
	// since the interrupted run stored it (#2700).
	storedOver atomic.Bool
}

// unchanged reports whether the resume may take e's file, which the scan
// found with the identity scanned, as the one the interrupted run stored,
// once its size and modification time match (#2369): e records no checksum
// to judge its bytes by, as with --no-file-checksums, or recheckStored
// re-read the file and found its bytes still have it, and that file had
// the identity scanned (#2369 review: a file renamed over it since has
// another). A file recheckStored didn't read, or found changed, is stored
// again. The skip itself checks, too, that the file hasn't changed since
// the re-read (stillAsReread).
func (ix *resumeIndex) unchanged(e manifest.FileEntry, scanned string) bool {
	if e.Checksum == "" {
		return true
	}
	st, ok := ix.matched[chunkFileKey(e.Path, e.PartIndex)]
	return ok && scanned != "" && st.id == identityHash(scanned)
}

func chunkFileKey(path string, part int) string { return path + "#" + strconv.Itoa(part) }

// newResumeIndex indexes the stored state of m, a manifest built from a partial
// manifest (whose never-stored entries NewBuilderFromExisting has already dropped).
func newResumeIndex(m *manifest.Manifest) *resumeIndex {
	ix := &resumeIndex{
		entries:  make(map[string]manifest.FileEntry, len(m.Files)),
		perChunk: make(map[string]int),

		perChunkBytes: make(map[string]int64),
		chunks:        make(map[string]manifest.ChunkEntry, len(m.Chunks)),
		version:       m.Version,
		prefix:        m.Prefix,
	}
	maxID := -1
	for _, c := range m.Chunks {
		if c.ID > maxID {
			maxID = c.ID
		}
		if c.S3Key != "" && !c.UploadedAt.IsZero() {
			ix.chunks[c.S3Key] = c
		}
	}
	for _, f := range m.Files {
		if f.ChunkID > maxID {
			maxID = f.ChunkID
		}
		if f.S3Key == "" {
			continue
		}
		ix.entries[chunkFileKey(f.Path, f.PartIndex)] = f
		ix.perChunk[f.S3Key]++
		ix.perChunkBytes[f.S3Key] += f.Size
	}
	ix.nextChunkID = maxID + 1
	return ix
}

// storedPaths returns the paths of the files the resumed upload stored, each
// once, sorted; nil for a run that resumes nothing.
func (ix *resumeIndex) storedPaths() []string {
	if ix == nil {
		return nil
	}
	seen := make(map[string]bool, len(ix.entries))
	var out []string
	for _, e := range ix.entries {
		if !seen[e.Path] {
			seen[e.Path] = true
			out = append(out, e.Path)
		}
	}
	slices.Sort(out)
	return out
}

// storedChunkFor returns the stored chunk holding exactly files, unchanged:
// each at its recorded size and modification time, and, where its entry
// records a checksum, with the bytes it has (#2369: unchanged).
func (ix *resumeIndex) storedChunkFor(files []chunking.File) (manifest.ChunkEntry, bool) {
	if ix == nil || len(files) == 0 {
		return manifest.ChunkEntry{}, false
	}
	first, ok := ix.entries[chunkFileKey(files[0].Path, files[0].PartIndex)]
	if !ok {
		return manifest.ChunkEntry{}, false
	}
	chunk, ok := ix.chunks[first.S3Key]
	if !ok || ix.perChunk[chunk.S3Key] != len(files) {
		return manifest.ChunkEntry{}, false
	}
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		key := chunkFileKey(f.Path, f.PartIndex)
		e, ok := ix.entries[key]
		if !ok || seen[key] || e.S3Key != chunk.S3Key || e.Size != f.Size || !e.ModTime.Equal(f.ModTime) ||
			e.Offset != f.Offset || e.Length != f.Length || !ix.unchanged(e, scannedID(f)) {
			return manifest.ChunkEntry{}, false
		}
		seen[key] = true
	}
	return chunk, true
}

// alreadyStored reports whether a resumed run may skip uploading job, because a
// stored chunk already holds exactly its files (#904), and its object is still
// in S3, at the size the chunk records when its writer recorded the bytes it
// wrote (manifest.StoredChunkSize). Existence alone was never enough: under
// unstable chunk IDs, the object at a job's own key may hold other files.
//
// #2201: the object is checked on every resume. Only `create upload --resume
// --skip-existing` asked S3, so the others skipped a chunk a partial `delete`
// had removed, and completed an upload whose manifest named it. A chunk that
// is gone, or can't be checked, is sent again.
//
// #2270: it is looked up in a listing of the upload's root (chunkListRoot),
// not HEADed. A --write-only fleet writer's role may s3:GetObject its
// manifests alone, so S3 refused each HEAD of a chunk, 403, and every resume
// of a failed cycle, the recovery the fleet guide gives, failed on the first
// stored chunk. The role may list its own prefix. The listing is made once,
// one request per 1,000 objects, where the HEADs were one per chunk. A chunk
// it doesn't list, or lists at another size, is sent again. A listing that
// fails is made again, up to storedListAttempts times; where it still
// fails, the chunk is HEADed as before (storedSize), and a HEAD that fails
// too fails the check.
func (p *Pipeline) alreadyStored(ctx context.Context, job *Job, client storedObjectsAPI, bucket, prefix string) (bool, error) {
	if p == nil || p.config == nil || !p.config.ResumeMode {
		return false, nil
	}
	chunk, ok := p.resumeIdx.storedChunkFor(job.Chunk.Files)
	if !ok {
		return false, nil
	}
	if client == nil {
		return false, nil // can't check: upload it again
	}
	key := objectKeyFor(prefix, chunk.S3Key)
	size, _, stored, err := p.resumeIdx.storedSize(ctx, client, bucket, chunkListRoot(prefix, chunk.S3Key), key)
	if err != nil {
		return false, fmt.Errorf("check stored chunk %s: %w", key, err)
	}
	if !stored {
		return false, nil // recorded but gone: upload it again
	}
	if n := manifest.StoredChunkSize(&chunk, p.resumeIdx.version); n > 0 && size != n {
		return false, nil
	}
	// #2369 review: last, each checksummed file is still the one the
	// re-read found at its checksum.
	return p.stillAsReread(ctx, job.Chunk.Files), nil
}

// chunkListRoot returns the root the skip check lists to find a stored
// chunk, whose key relative to prefix is rel (#2270): the upload's
// uploads/<id>/ under prefix as the uploaders join it (objectKeyFor). A
// resume state saved before #1012 with the prefix "p/" stores its chunks
// under p//uploads/<id>/, which S3 keeps apart from p/uploads/<id>/, and
// lists that. A key with no such root is listed under its own directory.
func chunkListRoot(prefix, rel string) string {
	if rest, ok := strings.CutPrefix(rel, "uploads/"); ok {
		if id, _, ok := strings.Cut(rest, "/"); ok && id != "" {
			return objectKeyFor(prefix, "uploads/"+id+"/")
		}
	}
	return keyDir(objectKeyFor(prefix, rel))
}

// directListRoot returns the root the skip check lists to find the object a
// direct file's entry records at recorded, which this run keys at key
// (#2270): the upload's uploads/<id>/ as recorded has it. That is key's
// root, or, for the key a release before #2052 gave the file
// (storedAtKey), that root cleaned, with the leading slash of a prefix a
// resume state before #1012 carries.
//
// #2270 review: where key doesn't give it, the root is recorded's first
// uploads/<id>/, as a chunk's is (chunkListRoot), and "" where recorded
// has none: such a file is HEADed (storedSize). The file's own directory
// was listed, one listing for each directory of the upload.
func (p *Pipeline) directListRoot(recorded, key string) string {
	id := p.config.UploadID
	if id == "" {
		return ""
	}
	if rel, ok := strings.CutPrefix(key, manifest.UploadKey(p.config.S3Prefix, id, "")); ok && rel != "" {
		if root, ok := strings.CutSuffix(recorded, rel); ok && strings.HasSuffix(root, "/") {
			return root
		}
	}
	seg := "uploads/" + id + "/"
	for i := 0; ; {
		j := strings.Index(recorded[i:], seg)
		if j < 0 {
			return ""
		}
		if i += j; i == 0 || recorded[i-1] == '/' {
			return recorded[:i+len(seg)]
		}
		i++
	}
}

// keyDir returns key up to its last "/", or key itself when it has none, so
// a listing of it lists key and nothing outside key's directory.
func keyDir(key string) string {
	if i := strings.LastIndex(key, "/"); i >= 0 {
		return key[:i+1]
	}
	return key
}

// storedSize returns the size S3 holds the object at key at, a stored
// object a resume would skip, which is under root in bucket, its ETag, as S3
// gives it ("" where it gives none, #2700), and whether S3 holds one
// (#2270). It is looked up in the listing of root (storedListings). Where
// that listing failed, key is HEADed, as the check did before: a role
// or a store that answers a HEAD and not a listing of the upload, as a proxy
// that refuses the listing does, resumes as it did. A HEAD that fails too,
// for any reason but a 404, is the check's error, which names both.
//
// #2270 review: so is a client that can't list (and the S3 client always
// can), and a root of "", which says there is no root to list. A check whose
// context ends returns that context's error, and HEADs nothing.
func (ix *resumeIndex) storedSize(ctx context.Context, client headObjectAPI, bucket, root, key string) (int64, string, bool, error) {
	var err error
	if lister, ok := client.(listObjectsAPI); ok && root != "" {
		var size int64
		var etag string
		var listed bool
		size, etag, listed, err = ix.listed.size(ctx, lister, bucket, root, key)
		if err == nil {
			return size, etag, listed, nil
		}
		if endedBy(ctx, err) {
			return 0, "", false, err
		}
	}
	out, herr := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	switch {
	case herr == nil:
		return aws.ToInt64(out.ContentLength), aws.ToString(out.ETag), true, nil
	case isNoSuchKeyErr(herr):
		return 0, "", false, nil
	case err == nil:
		return 0, "", false, herr
	}
	return 0, "", false, fmt.Errorf("%w; and a HEAD of it failed: %w", err, herr)
}

// endedBy reports whether err is the end of ctx, the check's own, and not a
// failure of S3's.
func endedBy(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled)
}

// storedListAttempts is how many times the skip check lists a root before
// it HEADs each object under it instead (#2270 review).
const storedListAttempts = 3

// storedListRetryDelay is how long the skip check waits before it lists a
// root again, times the failures so far: the SDK has retried each listing,
// with its own backoff, before it fails.
const storedListRetryDelay = time.Second

// storedListings is what the skip check of a resume has listed of the
// objects S3 holds under the upload it resumes (#2270). Each root is listed
// once, by the first check of an object under it, which the checks made
// meanwhile wait for.
//
// #2270 review: only a listing that succeeds is kept. It was made in a
// sync.Once, bound to the context of the check that made it, and a failure
// was kept for the resume: one 503 SlowDown that outlasted the SDK's
// retries sent every check after it to a HEAD, which a --write-only
// writer's role is refused, and the resume failed as #2270 did. A listing
// that fails is made again, by the check that made it, up to
// storedListAttempts times a root, and only then is each check of the root
// sent to a HEAD, warned of once a resume. One the check's context ended
// isn't a failure, and the next check makes it again. A check waiting for
// another's listing returns when its own context ends.
type storedListings struct {
	mu     sync.Mutex
	roots  map[string]*storedListing // by bucket and root
	warned bool

	// retryDelay is storedListRetryDelay where 0; a test sets it.
	retryDelay time.Duration
}

// storedListing is one root's listing: the size and the ETag (#2700) of each
// object under it, by key, once a listing succeeds. turn is held by the one
// check that lists the root, or reads what it listed, at a time, and guards
// the rest.
type storedListing struct {
	turn     chan struct{}
	sizes    map[string]int64
	etags    map[string]string
	failures int
	err      error // the last failure's
}

// size returns the size S3 lists the object at key at, from the listing of
// root, which key is under, in bucket, its ETag, as S3 lists it (#2700), and
// whether S3 lists the object.
func (s *storedListings) size(ctx context.Context, client listObjectsAPI, bucket, root, key string) (int64, string, bool, error) {
	s.mu.Lock()
	if s.roots == nil {
		s.roots = make(map[string]*storedListing, 1)
	}
	id := bucket + "/" + root // a bucket's name holds no "/"
	l := s.roots[id]
	if l == nil {
		l = &storedListing{turn: make(chan struct{}, 1)}
		s.roots[id] = l
	}
	delay := s.retryDelay
	s.mu.Unlock()
	if delay == 0 {
		delay = storedListRetryDelay
	}

	select {
	case l.turn <- struct{}{}:
	case <-ctx.Done():
		return 0, "", false, ctx.Err()
	}
	defer func() { <-l.turn }()
	for l.sizes == nil && l.failures < storedListAttempts {
		if l.failures > 0 {
			t := time.NewTimer(time.Duration(l.failures) * delay)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return 0, "", false, ctx.Err()
			}
		}
		sizes, etags, err := listStoredObjects(ctx, client, bucket, root)
		if err == nil {
			l.sizes, l.etags = sizes, etags
			break
		}
		if endedBy(ctx, err) {
			return 0, "", false, err // not the listing's failure: the next check makes it again
		}
		l.failures++
		l.err = err
		if l.failures == storedListAttempts {
			s.warn(err)
		}
	}
	if l.sizes == nil {
		return 0, "", false, l.err
	}
	n, ok := l.sizes[key]
	return n, l.etags[key], ok, nil
}

// all returns the size of each object S3 lists under root in bucket, by
// key: the listing size looks keys up in, which it makes when no check has
// yet (#2312 review round 4: refuseOverLegacy, so a resume lists the root
// once). Once made, a root's sizes are never written again, so they are
// read here without its turn, which size took and gave back after them.
func (s *storedListings) all(ctx context.Context, client listObjectsAPI, bucket, root string) (map[string]int64, error) {
	if _, _, _, err := s.size(ctx, client, bucket, root, root); err != nil {
		return nil, err
	}
	s.mu.Lock()
	l := s.roots[bucket+"/"+root]
	s.mu.Unlock()
	return l.sizes, nil
}

// warn says, once a resume, that a listing failed each time it was made, so
// the check HEADs each object under its root.
func (s *storedListings) warn(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warned {
		return
	}
	s.warned = true
	_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  Could not list what the upload stored, to check the objects this resume skips "+
		"(%v, %d times). It checks each with a HEAD instead, which needs s3:GetObject on the object\n", err, storedListAttempts)
}

// listStoredSizes lists the size of each object under root in bucket, by
// key. The keys are asked for URL-encoded (EncodingType url): a key can hold
// a character XML 1.0 can't carry, such as U+0001 in a file's name, and the
// SDK's XML decoder refuses the whole page, so one such direct file would
// fail every resume of its upload. They are decoded where S3 says it
// encoded them; a store that ignores the request lists them as they are.
//
// #2270 review: a key S3 says it encoded that doesn't decode is left out,
// so the object the check looks for is one the listing doesn't match, and
// is stored again. It failed the listing, and with it the check of every
// object under the root. url.QueryUnescape decodes it, as S3 encodes a
// space as "+".
func listStoredSizes(ctx context.Context, client listObjectsAPI, bucket, root string) (map[string]int64, error) {
	sizes, _, err := listStoredObjects(ctx, client, bucket, root)
	return sizes, err
}

// listStoredObjects is listStoredSizes, and the ETag of each object, by key,
// as S3 lists it (#2700).
func listStoredObjects(ctx context.Context, client listObjectsAPI, bucket, root string) (map[string]int64, map[string]string, error) {
	sizes, etags := map[string]int64{}, map[string]string{}
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
		Prefix: aws.String(root), EncodingType: types.EncodingTypeUrl})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
		}
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if page.EncodingType == types.EncodingTypeUrl {
				if key, err = url.QueryUnescape(key); err != nil {
					continue // matches no key the check looks up
				}
			}
			sizes[key] = aws.ToInt64(o.Size)
			etags[key] = aws.ToString(o.ETag)
		}
	}
	return sizes, etags, nil
}

// sameObject reports whether etag, the ETag S3 lists or HEADs the object at
// e's key at, is the one e records the interrupted run's PUT returned
// (#2700). A resume skipped a direct file whose object S3 held at its
// recorded size, whatever bytes the object held: one stored over since at
// that size, as a resume stopped before it saved its progress leaves when it
// sent the file again (a file changed, then put back), kept the other
// bytes, and the upload completed naming them, which only verify --deep and
// a restore found. An entry that records no ETag, one written before
// v0.55.0, is judged by its size, as before. One that records one, of an
// object S3 gives none for, is sent again. The first object stored over is
// warned of, once a resume.
func (ix *resumeIndex) sameObject(e manifest.FileEntry, etag string) bool {
	if e.ObjectETag == "" {
		return true
	}
	if etag != "" && strings.Trim(etag, `"`) == strings.Trim(e.ObjectETag, `"`) {
		return true
	}
	if ix.storedOver.CompareAndSwap(false, true) {
		// #2720 review: each ETag quoted (%q), as the path is: one is S3's,
		// the other the partial manifest's.
		listed := "no ETag"
		if etag != "" {
			listed = fmt.Sprintf("the ETag %q", strings.Trim(etag, `"`))
		}
		_, _ = fmt.Fprintf(termsafe.Stderr(), "⚠️  %q: the object the interrupted run stored for it has %s, not the ETag %q that run "+
			"recorded, so something stored over it since; this run stores the file again, and any other it finds "+
			"stored over (#2700)\n", e.Path, listed, strings.Trim(e.ObjectETag, `"`))
	}
	return false
}

// chunkFiles lists job's files in the form BindChunkFiles takes.
func chunkFiles(files []chunking.File) []manifest.ChunkFile {
	out := make([]manifest.ChunkFile, len(files))
	for i, f := range files {
		out[i] = manifest.ChunkFile{Path: f.Path, PartIndex: f.PartIndex, Size: f.Size, ModTime: f.ModTime}
	}
	return out
}

// storedDirectFile returns the stored entry of a direct-mode file: the object
// the interrupted run stored for it at key, recorded with the file's current
// size and modification time (#1318).
//
// #1628: and with a mode. Every release from v0.47.0 records a direct file's
// mode, and one up to v0.51.1 recorded it last, in a builder call of its own,
// after the MD5. A partial manifest saved between those calls recorded the
// file as stored with neither, and a resume that kept the entry restored the
// file 0644 and gave DVC no MD5 for it. Such a file is sent again, and
// recorded whole.
//
// #2052: a run before #2052 stored the file at the key path.Join gave it, the
// prefix cleaned (x/y/uploads/<id>/files/… under x//y), which is the file's
// too: it is where the interrupted run stored it, and its entry records it.
// Sent again, it would be stored at key, and the object at the recorded key
// left, under no root anything lists. #2107 review: but not under a prefix
// that cleans to the bucket root (storedAtKey).
//
// #2369: and, where the entry records a checksum, with the bytes it has
// (unchanged).
func (ix *resumeIndex) storedDirectFile(f chunking.File, key string) (manifest.FileEntry, bool) {
	if ix == nil {
		return manifest.FileEntry{}, false
	}
	e, ok := ix.entries[chunkFileKey(f.Path, f.PartIndex)]
	if !ok || !storedAtKey(ix.prefix, e.S3Key, key) || e.Size != f.Size || !e.ModTime.Equal(f.ModTime) || e.Mode == nil ||
		!ix.unchanged(e, scannedID(f)) {
		return manifest.FileEntry{}, false
	}
	return e, true
}

// storedAtKey reports whether recorded, the key a partial manifest records
// for a direct file of an upload under prefix, is key, the one this run gives
// it, or the key a release before #2052 gave it: key path.Join-ed, which
// cleans the prefix, with the leading slash of a prefix a resume state before
// #1012 can carry.
//
// #2107 review, Medium: not when the prefix cleans to the bucket root, as
// "x/.." and "." do (cleansToRoot). There the key before #2052 is a
// bucket-root upload's, uploads/<id>/files/…, which nothing tells from such
// an upload's own, so the readers resolve it under the prefix as typed
// (manifest cleanedPrefix), where nothing was written. Taken for the file's,
// it left a resumed upload that couldn't restore, or verify, any file the
// interrupted run stored. Such a file is sent again, to key, and the
// interrupted run's copy stays at the bucket root.
func storedAtKey(prefix, recorded, key string) bool {
	if recorded == key {
		return true
	}
	return recorded != "" && !cleansToRoot(prefix) && strings.TrimLeft(recorded, "/") == path.Clean(key)
}

// cleansToRoot reports whether prefix names the bucket root by a detour: it
// isn't the root, but path.Join cleans it to the root, as it does "." and
// "x/..".
func cleansToRoot(prefix string) bool {
	p := manifest.NormalizePrefix(prefix)
	return p != "" && path.Clean(p) == "."
}

// directFileStored reports whether a resumed direct upload may skip sending
// file, because the interrupted run stored it, unchanged, at key (#1318: every
// file was sent again), and its object is still in S3 at its recorded size, as
// alreadyStored requires of a chunk: at its recorded key, which is key or its
// pre-#2052 form (storedDirectFile). #2201: on every resume. #2270: in a
// listing of the upload's root (directListRoot), as alreadyStored checks a
// chunk: a --write-only fleet writer's policy denies a GetObject of
// uploads/*/files/* outright, so a HEAD of each file failed the resume.
// #2270 review: client is a headObjectAPI, as the pipeline's S3 client is
// an interface{}: one that can't list, as a test's double can't, HEADs the
// file as before, where one that can't HEAD either sends it again.
func (p *Pipeline) directFileStored(ctx context.Context, file chunking.File, key string, client headObjectAPI, bucket string) (bool, error) {
	if p == nil || p.config == nil || !p.config.ResumeMode {
		return false, nil
	}
	e, ok := p.resumeIdx.storedDirectFile(file, key)
	if !ok {
		return false, nil
	}
	if client == nil {
		return false, nil // can't check: send it again
	}
	size, etag, stored, err := p.resumeIdx.storedSize(ctx, client, bucket, p.directListRoot(e.S3Key, key), e.S3Key)
	if err != nil {
		return false, fmt.Errorf("check stored file %s: %w", e.S3Key, err)
	}
	if !stored || size != e.Size {
		return false, nil // not stored: recorded but gone, so send it again
	}
	if !p.resumeIdx.sameObject(e, etag) {
		return false, nil // #2700: stored over since: send it again
	}
	// #2369 review: last, the file is still the one the re-read found at
	// its checksum.
	return p.stillAsReread(ctx, []chunking.File{file}), nil
}
