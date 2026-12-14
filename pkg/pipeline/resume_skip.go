package pipeline

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// headObjectAPI is the one S3 call the resume skip check needs.
type headObjectAPI interface {
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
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
// #2201: the object is checked on every resume, one HEAD per chunk it would
// skip. Only `create upload --resume --skip-existing` asked S3, so the others
// skipped a chunk a partial `delete` had removed, and completed an upload whose
// manifest named it. A chunk that is gone, or can't be checked, is sent again.
func (p *Pipeline) alreadyStored(ctx context.Context, job *Job, client headObjectAPI, bucket, prefix string) (bool, error) {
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
	out, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		if isNoSuchKeyErr(err) {
			return false, nil // recorded but gone: upload it again
		}
		return false, fmt.Errorf("check stored chunk %s: %w", key, err)
	}
	if n := manifest.StoredChunkSize(&chunk, p.resumeIdx.version); n > 0 && aws.ToInt64(out.ContentLength) != n {
		return false, nil
	}
	return true, nil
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
// pre-#2052 form (storedDirectFile). #2201: on every resume, one HEAD per file
// it would skip, of at most the direct-mode file limit.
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
	out, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(e.S3Key)})
	if err != nil {
		if isNoSuchKeyErr(err) {
			return false, nil // recorded but gone: send it again
		}
		return false, fmt.Errorf("check stored file %s: %w", e.S3Key, err)
	}
	return aws.ToInt64(out.ContentLength) == e.Size, nil
}
