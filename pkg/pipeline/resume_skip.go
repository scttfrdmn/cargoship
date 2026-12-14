package pipeline

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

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
// that listing failed (#2270: resumeIndex.storedSize).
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

// storedChunkFor returns the stored chunk holding exactly files, unchanged.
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
			e.Offset != f.Offset || e.Length != f.Length {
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
// it doesn't list, or lists at another size, is sent again. Where the
// listing fails, the chunk is HEADed as before (storedSize), and a HEAD that
// fails too fails the check.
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
	size, stored, err := p.resumeIdx.storedSize(ctx, client, bucket, chunkListRoot(prefix, chunk.S3Key), key)
	if err != nil {
		return false, fmt.Errorf("check stored chunk %s: %w", key, err)
	}
	if !stored {
		return false, nil // recorded but gone: upload it again
	}
	if n := manifest.StoredChunkSize(&chunk, p.resumeIdx.version); n > 0 && size != n {
		return false, nil
	}
	return true, nil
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
// resume state before #1012 carries. A key with no such root is listed
// under its own directory.
func (p *Pipeline) directListRoot(recorded, key string) string {
	if id := p.config.UploadID; id != "" {
		if rel, ok := strings.CutPrefix(key, manifest.UploadKey(p.config.S3Prefix, id, "")); ok && rel != "" {
			if root, ok := strings.CutSuffix(recorded, rel); ok && strings.HasSuffix(root, "/") {
				return root
			}
		}
	}
	return keyDir(recorded)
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
// object a resume would skip, which is under root in bucket, and whether S3
// holds one (#2270). It is looked up in the listing of root (storedListings).
// Where that listing failed, key is HEADed, as the check did before: a role
// or a store that answers a HEAD and not a listing of the upload, as a proxy
// that refuses the listing does, resumes as it did. A HEAD that fails too,
// for any reason but a 404, is the check's error, which names both.
func (ix *resumeIndex) storedSize(ctx context.Context, client storedObjectsAPI, bucket, root, key string) (int64, bool, error) {
	size, listed, err := ix.listed.size(ctx, client, bucket, root, key)
	if err == nil {
		return size, listed, nil
	}
	out, herr := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	switch {
	case herr == nil:
		return aws.ToInt64(out.ContentLength), true, nil
	case isNoSuchKeyErr(herr):
		return 0, false, nil
	}
	return 0, false, fmt.Errorf("%w; and a HEAD of it failed: %w", err, herr)
}

// storedListings is what the skip check of a resume has listed of the
// objects S3 holds under the upload it resumes (#2270). Each root is listed
// once, by the first check of an object under it, which the checks made
// meanwhile wait for. A listing that fails is warned of, once, and each
// check of its root falls back to a HEAD (storedSize).
type storedListings struct {
	mu    sync.Mutex
	roots map[string]*storedListing // by bucket and root
}

// storedListing is one root's listing: the size of each object under it,
// by key, or the error it failed with.
type storedListing struct {
	once  sync.Once
	sizes map[string]int64
	err   error
}

// size returns the size S3 lists the object at key at, from the listing of
// root, which key is under, in bucket, and whether S3 lists the object.
func (s *storedListings) size(ctx context.Context, client listObjectsAPI, bucket, root, key string) (int64, bool, error) {
	s.mu.Lock()
	if s.roots == nil {
		s.roots = make(map[string]*storedListing, 1)
	}
	id := bucket + "/" + root // a bucket's name holds no "/"
	l := s.roots[id]
	if l == nil {
		l = &storedListing{}
		s.roots[id] = l
	}
	s.mu.Unlock()
	l.once.Do(func() {
		l.sizes, l.err = listStoredSizes(ctx, client, bucket, root)
		if l.err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  Could not list what the upload stored, to check the objects this resume skips "+
				"(%v). It checks each with a HEAD instead, which needs s3:GetObject on the object\n", l.err)
		}
	})
	if l.err != nil {
		return 0, false, l.err
	}
	n, ok := l.sizes[key]
	return n, ok, nil
}

// listStoredSizes lists the size of each object under root in bucket, by
// key. The keys are asked for URL-encoded (EncodingType url): a key can hold
// a character XML 1.0 can't carry, such as U+0001 in a file's name, and the
// SDK's XML decoder refuses the whole page, so one such direct file would
// fail every resume of its upload. They are decoded where S3 says it
// encoded them; a store that ignores the request lists them as they are.
func listStoredSizes(ctx context.Context, client listObjectsAPI, bucket, root string) (map[string]int64, error) {
	sizes := map[string]int64{}
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
		Prefix: aws.String(root), EncodingType: types.EncodingTypeUrl})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
		}
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if page.EncodingType == types.EncodingTypeUrl {
				if key, err = url.QueryUnescape(key); err != nil {
					return nil, fmt.Errorf("list s3://%s/%s: decode key %q: %w", bucket, root, aws.ToString(o.Key), err)
				}
			}
			sizes[key] = aws.ToInt64(o.Size)
		}
	}
	return sizes, nil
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
func (ix *resumeIndex) storedDirectFile(f chunking.File, key string) (manifest.FileEntry, bool) {
	if ix == nil {
		return manifest.FileEntry{}, false
	}
	e, ok := ix.entries[chunkFileKey(f.Path, f.PartIndex)]
	if !ok || !storedAtKey(ix.prefix, e.S3Key, key) || e.Size != f.Size || !e.ModTime.Equal(f.ModTime) || e.Mode == nil {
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
func (p *Pipeline) directFileStored(ctx context.Context, file chunking.File, key string, client storedObjectsAPI, bucket string) (bool, error) {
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
	size, stored, err := p.resumeIdx.storedSize(ctx, client, bucket, p.directListRoot(e.S3Key, key), e.S3Key)
	if err != nil {
		return false, fmt.Errorf("check stored file %s: %w", e.S3Key, err)
	}
	return stored && size == e.Size, nil // not stored: recorded but gone, so send it again
}
