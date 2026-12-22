package manifest

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
)

// markOwnCleanedRoots refuses each file of m, read from readPrefix in bucket
// with c, that a direct upload before #2052 stored for m's own upload under
// m's prefix as path.Join cleaned it (cleanedFileKey), when an upload's
// manifest is stored in that upload's root there: "<cleaned>/uploads/<id>/",
// or one of the other uploads/ trees of the datasets stored at the cleaned
// prefix (compactedRootTrees), with m's upload ID (#2738). Such a root is
// the root of an upload stored at the cleaned prefix, whose files those are,
// not m's: a manifest planted under the prefix as typed, x//y, that claims
// that upload's ID read them, since #2052, with no checksum, which no such
// read requires. The file is read under the prefix as typed, where nothing
// was stored, and the readers refuse it, naming that manifest
// (cleanedRootHeldError), as a compacted version's merged file is refused
// when a dataset is stored at the cleaned prefix (markCompactedAncestors).
//
// A real direct upload before #2052 stores its manifests under the prefix
// as typed, and its files in that root, which holds no manifest of its own.
// One from v0.31.0 to v0.43.x stored its files directly in the root, with no
// files/ directory, so one whose source held a file with a manifest object's
// name there, such as manifest.json, is refused too: what is stored in the
// root can't tell that file from another upload's manifest, and m, which can
// name any object of the root by a path it claims, can't vouch for it.
//
// It is the readPrefix rule markCompactedAncestors takes: a read from another
// prefix, or from the cleaned prefix itself, as a copy of the dataset there
// is read, reads nothing in that root, so nothing is listed. A listing S3
// refuses leaves the files read as v0.54.0 read them: it can't tell, and no
// role was refused them before. #2778 review, 3: any other failure, a 503, a
// timeout or a cancelled context, is the read's (cleanedRootUncheckedError).
//
// #2778 review, 1: a manifest there that records m's upload ID and names
// each of those files at the key m reads it at, with its size and checksum,
// is that upload's own, as a copy of the tree from x//y to x/y stores the
// manifest there: reading them gives exactly what it says, so nothing is
// taken from another upload, and nothing is refused (copiedHere). read
// reads the manifest object at a key; nil reads none, and refuses.
func markOwnCleanedRoots(ctx context.Context, c s3.ListObjectsV2APIClient, read func(key string) (*Manifest, error),
	bucket, readPrefix string, m *Manifest) {
	cleaned := cleanedPrefix(m.Prefix)
	if c == nil || cleaned == "" || !IsUploadIDSegment(m.UploadID) || cleanedPath(readPrefix) != cleanedPath(m.Prefix) ||
		NormalizePrefix(readPrefix) == cleaned {
		return
	}
	var own []*FileEntry
	for i := range m.Files {
		if f := &m.Files[i]; f.ancestorErr == nil && cleanedFileKey(m, f) {
			own = append(own, f)
		}
	}
	if len(own) == 0 {
		return
	}
	files := UploadsPrefix(cleaned) + m.UploadID + "/"
	if IsRootedPrefix(m.Prefix) && !m.readUnrooted && NormalizePrefix(readPrefix) == NormalizePrefix(m.Prefix) {
		files = "/" + files // read as stored, rooted (#2143)
	}
	at := NewObjectKeys(m, readPrefix)
	judgeOwnRoot(ctx, c, read, bucket, m.Prefix, m.UploadID, files, own,
		func(f *FileEntry) string { return at.Key(f.S3Key) }, ownRootManifests)
}

// judgeOwnRoot judges own, the files a direct upload before #2052 stored
// for upload id under prefix as path.Join cleaned it, in root files, which
// keyOf gives the key a read reads each at, by the manifests roots finds
// in that root (markOwnCleanedRoots): none, or one that is a copy of the
// upload's (copiedHere), leaves them read there; any other refuses them,
// and a failure of roots other than S3's refusal does too.
func judgeOwnRoot(ctx context.Context, c s3.ListObjectsV2APIClient, read func(string) (*Manifest, error),
	bucket, prefix, id, files string, own []*FileEntry, keyOf func(*FileEntry) string,
	roots func(context.Context, s3.ListObjectsV2APIClient, string, string, string) ([]string, error)) {
	cleaned := cleanedPrefix(prefix)
	keys, err := roots(ctx, c, bucket, cleaned, id)
	if err != nil {
		// #2778 review, 3: only S3's refusal reads them unchecked, as
		// v0.54.0 read them; any other failure is the read's.
		for _, f := range own {
			f.ancestorErr = &cleanedRootUncheckedError{bucket: bucket, prefix: prefix, version: id, files: files, err: err}
		}
		return
	}
	if len(keys) == 0 || copiedHere(id, keyOf, own, keys, read) {
		return
	}
	for _, f := range own {
		f.ancestorErr = &cleanedRootHeldError{bucket: bucket, prefix: prefix, cleaned: cleaned, version: id,
			files: files, manifest: keys[0]}
	}
}

// markOwnCleanedRootsOfView is markOwnCleanedRoots of m, a view of a chain
// read back from its JSON and its state, as a manifest cache reads one
// (MarkCachedView): each file its own version stored under its prefix as
// path.Join cleaned it, judged as a read of that version from readPrefix
// judges it, by the prefix that version records and the upload ID its key
// is in. The state never keeps the verdict, which is one listing's (#2704
// review, 1 and 2), and the listing is made afresh, and kept for the process
// (freshRootManifests), as freshPrefixHoldsUpload's is.
func markOwnCleanedRootsOfView(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, readPrefix string, m *Manifest) {
	type root struct{ prefix, id string }
	var order []root
	own := map[root][]*FileEntry{}
	at := NewObjectKeys(m, readPrefix)
	for i := range m.Files {
		f := &m.Files[i]
		if f.ancestorErr != nil || f.ancestorOf.root != "" || f.ancestorKey || !f.cleanedKey && !cleanedFileKey(m, f) {
			continue
		}
		p := m.Prefix
		if f.recordedIn.set {
			p = f.recordedIn.prefix
		}
		cleaned := cleanedPrefix(p)
		if cleaned == "" || cleanedPath(readPrefix) != cleanedPath(p) || NormalizePrefix(readPrefix) == cleaned {
			continue
		}
		rest, ok := strings.CutPrefix(strings.TrimPrefix(at.Key(f.S3Key), "/"), UploadsPrefix(cleaned))
		id, _, ok2 := strings.Cut(rest, "/")
		if !ok || !ok2 || !IsUploadIDSegment(id) {
			continue
		}
		r := root{p, id}
		if _, seen := own[r]; !seen {
			order = append(order, r)
		}
		own[r] = append(own[r], f)
	}
	var read func(string) (*Manifest, error)
	if client, ok := c.(*s3.Client); ok && client != nil {
		read = func(key string) (*Manifest, error) { return readManifestObject(ctx, client, bucket, key) }
	}
	for _, r := range order {
		files := UploadsPrefix(cleanedPrefix(r.prefix)) + r.id + "/"
		if strings.HasPrefix(at.Key(own[r][0].S3Key), "/") {
			files = "/" + files // read as stored, rooted (#2143)
		}
		judgeOwnRoot(ctx, c, read, bucket, r.prefix, r.id, files, own[r],
			func(f *FileEntry) string { return at.Key(f.S3Key) }, freshRootManifests)
	}
}

// copiedHere reports whether each manifest object of keys, in the root of
// m's own files under the prefix as path.Join cleaned it, records m's upload
// ID and names each of own, those files, read from readPrefix, at the key m
// reads it at, with its size and checksum (#2778 review, 1). It reads each
// with read, and reports false when read is nil or fails, as for a partial
// or encrypted manifest, whose files it can't compare.
func copiedHere(id string, keyOf func(*FileEntry) string, own []*FileEntry, keys []string,
	read func(string) (*Manifest, error)) bool {
	if read == nil {
		return false
	}
	for _, key := range keys {
		h, err := read(key)
		if err != nil || h == nil || h.UploadID != id {
			return false
		}
		tree := strings.TrimSuffix(key, path.Base(key))
		tree = strings.TrimSuffix(strings.TrimSuffix(tree, id+"/"), uploadsDir)
		hk := NewObjectKeys(h, strings.TrimRight(tree, "/"))
		named := map[string][]*FileEntry{}
		for i := range h.Files {
			if f := &h.Files[i]; f.S3Key != "" {
				named[hk.Key(f.S3Key)] = append(named[hk.Key(f.S3Key)], f)
			}
		}
		for _, f := range own {
			if !slices.ContainsFunc(named[keyOf(f)], func(g *FileEntry) bool {
				return g.Size == f.Size && g.Checksum == f.Checksum
			}) {
				return false
			}
		}
	}
	return true
}

// readManifestObject reads the plaintext manifest object at key in bucket,
// a final one, compressed or not, for copiedHere. Any other is an error.
func readManifestObject(ctx context.Context, c *s3.Client, bucket, key string) (*Manifest, error) {
	name := path.Base(key)
	if name != ManifestFileNameGZ && name != ManifestFileName {
		return nil, fmt.Errorf("s3://%s/%s isn't a final plaintext manifest", bucket, key)
	}
	data, _, _, err := downloadS3ObjectStored(ctx, c, bucket, key)
	if err != nil {
		return nil, err
	}
	if name == ManifestFileName {
		return FromJSON(data)
	}
	return FromJSONCompressed(data)
}

// rootManifests is what a listing of the uploads/ trees of the datasets
// stored at a prefix found (cleanedRootManifests, #2778 review, 2): by
// upload ID, each upload root it read a key of in any of them, with the keys
// of the objects with a manifest object's name (IsManifestObjectName)
// directly in it, in tree order, none for a root that holds none.
type rootManifests map[string][]string

// cleanedRootManifests lists each uploads/ tree of the datasets stored at
// prefix (compactedRootTrees) once, as uploadsTreeHoldsManifest lists it,
// but to its end, and returns the roots it read (#2778 review, 2).
// markOwnCleanedRoots listed each version's own root in each tree, four
// LISTs a version, so a chain of 5,000 versions made 20,000 where v0.54.0
// made about 4.
func cleanedRootManifests(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string) (rootManifests, error) {
	roots := rootManifests{}
	for _, base := range compactedRootTrees(prefix) {
		err := walkUploadsTree(ctx, c, bucket, base, func(id, name, key string) bool {
			keys, seen := roots[id]
			if !strings.Contains(name, "/") && IsManifestObjectName(name) {
				keys = append(keys, key)
			} else if !seen {
				keys = []string{}
			}
			roots[id] = keys
			return false
		})
		if err != nil && !isAccessDenied(err) { // #2778 review, 3: a denied tree is one it can't tell of
			return nil, err
		}
	}
	return roots, nil
}

// rootListings holds the listings of cleanedRootManifests this process
// made, per S3 client, bucket and prefix, as heldVerdicts holds
// cachedPrefixHoldsUpload's.
var rootListings struct {
	sync.Mutex
	of map[heldVerdictKey]rootManifests
}

// ownRootManifests returns the keys of the manifest objects directly in
// upload root id of any uploads/ tree of the datasets stored at prefix
// (markOwnCleanedRoots). The trees are listed once in the process for each
// S3 client c, bucket and prefix (cleanedRootManifests); an error isn't
// kept. A root that listing didn't read, one stored since, is listed on its
// own (cachedRootHoldsManifest): an upload stored at the prefix since has an
// ID a manifest read later can claim. A client that isn't an *s3.Client
// lists each time.
func ownRootManifests(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string) ([]string, error) {
	client, ok := c.(*s3.Client)
	var roots rootManifests
	if ok && client != nil {
		key := heldVerdictKey{client: weak.Make(client), bucket: bucket, prefix: prefix}
		rootListings.Lock()
		roots = rootListings.of[key]
		rootListings.Unlock()
		if roots == nil {
			var err error
			if roots, err = cleanedRootManifests(ctx, c, bucket, prefix); err != nil {
				return nil, err
			}
			rootListings.Lock()
			if rootListings.of == nil || len(rootListings.of) >= maxHeldVerdicts {
				rootListings.of = map[heldVerdictKey]rootManifests{}
			}
			rootListings.of[key] = roots
			rootListings.Unlock()
		}
	} else {
		var err error
		if roots, err = cleanedRootManifests(ctx, c, bucket, prefix); err != nil {
			return nil, err
		}
	}
	if keys, seen := roots[id]; seen {
		return keys, nil
	}
	held, err := cachedRootHoldsManifest(ctx, c, bucket, prefix, id)
	if err != nil || held == "" {
		return nil, err
	}
	return []string{held}, nil
}

// freshRootManifests is ownRootManifests on a listing made for this call,
// which replaces the one the process keeps, or, when it fails, drops it
// (markOwnCleanedRootsOfView): a ghostship agent reads its cache's view back
// each cycle, for as long as it runs. A root the listing didn't read holds
// none.
func freshRootManifests(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string) ([]string, error) {
	roots, err := cleanedRootManifests(ctx, c, bucket, prefix)
	if client, ok := c.(*s3.Client); ok && client != nil {
		key := heldVerdictKey{client: weak.Make(client), bucket: bucket, prefix: prefix}
		rootListings.Lock()
		switch {
		case err != nil:
			delete(rootListings.of, key)
		case rootListings.of == nil || len(rootListings.of) >= maxHeldVerdicts:
			rootListings.of = map[heldVerdictKey]rootManifests{key: roots}
		default:
			rootListings.of[key] = roots
		}
		rootListings.Unlock()
	}
	if err != nil {
		return nil, err
	}
	return roots[id], nil
}

// rootHoldsManifest returns the key of an object with a manifest object's
// name (IsManifestObjectName) directly in upload root id of any uploads/
// tree of the datasets stored at prefix (compactedRootTrees), the first it
// finds, and "" for none (markOwnCleanedRoots). It lists, in each, only the
// names a manifest object can have: those that start with "manifest", one
// level down.
func rootHoldsManifest(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string) (string, error) {
	for _, tree := range compactedRootTrees(prefix) {
		root := tree + id + "/"
		in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root + manifestName),
			Delimiter: aws.String("/")}
		for {
			out, err := s3list.ListObjectsV2(ctx, c, in)
			if err != nil && isAccessDenied(err) {
				break // #2778 review, 3: a tree it can't tell of
			}
			if err != nil {
				return "", fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range out.Contents {
				key := aws.ToString(o.Key)
				if name, ok := strings.CutPrefix(key, root); ok && IsManifestObjectName(name) {
					return key, nil
				}
			}
			if !aws.ToBool(out.IsTruncated) {
				break
			}
			next := aws.ToString(out.NextContinuationToken)
			if next == "" || next == aws.ToString(in.ContinuationToken) {
				return "", fmt.Errorf("list s3://%s/%s: S3 said more objects follow, but gave no way on", bucket, root)
			}
			in.ContinuationToken = aws.String(next)
		}
	}
	return "", nil
}

// rootVerdicts holds the verdicts of rootHoldsManifest this process reached,
// per S3 client, bucket, prefix and upload ID (cachedRootHoldsManifest).
var rootVerdicts struct {
	sync.Mutex
	of map[rootVerdictKey]string
}

// rootVerdictKey is what a verdict of rootVerdicts is of, its client held
// weakly, as heldVerdictKey holds one.
type rootVerdictKey struct {
	client             weak.Pointer[s3.Client]
	bucket, prefix, id string
}

// cachedRootHoldsManifest is rootHoldsManifest, reached once in the process
// for each S3 client c, bucket, prefix and upload ID, as
// cachedPrefixHoldsUpload is: every read of a version, each version of a
// chain and each shell command, would list its root again. An error isn't
// kept. A verdict that none is held can't go stale to a reader's cost: an
// upload stored at the prefix since has an ID no manifest read before it
// could know to claim. A client that isn't an *s3.Client lists each time.
func cachedRootHoldsManifest(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string) (string, error) {
	client, ok := c.(*s3.Client)
	if !ok || client == nil {
		return rootHoldsManifest(ctx, c, bucket, prefix, id)
	}
	key := rootVerdictKey{client: weak.Make(client), bucket: bucket, prefix: prefix, id: id}
	rootVerdicts.Lock()
	held, seen := rootVerdicts.of[key]
	rootVerdicts.Unlock()
	if seen {
		return held, nil
	}
	held, err := rootHoldsManifest(ctx, c, bucket, prefix, id)
	if err != nil {
		return held, err
	}
	rootVerdicts.Lock()
	defer rootVerdicts.Unlock()
	if rootVerdicts.of == nil || len(rootVerdicts.of) >= maxHeldVerdicts {
		rootVerdicts.of = map[rootVerdictKey]string{}
	}
	rootVerdicts.of[key] = held
	return held, nil
}

// cleanedRootHeldError is why a read doesn't read a file a direct upload
// before #2052 stored for the version's own upload under its prefix as
// path.Join cleaned it (markOwnCleanedRoots, #2738): an upload's manifest is
// stored at manifest, in that upload's root, files, so the files there are
// that upload's.
type cleanedRootHeldError struct {
	bucket, prefix, cleaned string
	version, files          string
	manifest                string
}

func (e *cleanedRootHeldError) Error() string {
	return fmt.Sprintf("can't read the files of upload %s under s3://%s/%s, where a direct upload before v0.52.0 "+
		"to s3://%s/%s stored them: an upload's manifest is stored at s3://%s/%s, so they are the files of an upload "+
		"stored at the prefix %s, which this version, recorded under %q, doesn't own. No flag makes cargoship read "+
		"them from this version. Restore its other files by path. If that object is a file of this upload's own, as "+
		"a direct upload from v0.31.0 to v0.43.x stored a source file named like a manifest beside the others, copy "+
		"them from s3://%s/%s with an S3 client (#2738)",
		e.version, e.bucket, e.files, e.bucket, e.prefix, e.bucket, e.manifest, e.cleaned, e.prefix, e.bucket, e.files)
}

// cleanedRootUncheckedError is why a read doesn't read a file a direct
// upload before #2052 stored for the version's own upload under its prefix
// as path.Join cleaned it, in root files (markOwnCleanedRoots, #2778 review,
// 3): the listing that checks whether an upload's manifest is stored there
// failed with err, other than by S3's refusal.
type cleanedRootUncheckedError struct {
	bucket, prefix string
	version, files string
	err            error
}

func (e *cleanedRootUncheckedError) Error() string {
	return fmt.Sprintf("can't read the files of upload %s under s3://%s/%s, where a direct upload before v0.52.0 to "+
		"s3://%s/%s stored them: can't tell whether an upload's manifest is stored there, which would make them that "+
		"upload's: %v. Run it again once S3 answers the listing (#2738)", e.version, e.bucket, e.files, e.bucket, e.prefix, e.err)
}

func (e *cleanedRootUncheckedError) Unwrap() error { return e.err }

// IsCleanedRootUnchecked reports whether err, an ObjectKeys.CompactedRootErr,
// refuses a version's own file because the listing that checks its root
// under the prefix as path.Join cleaned it failed (cleanedRootUncheckedError,
// #2778 review, 3).
func IsCleanedRootUnchecked(err error) bool {
	var unchecked *cleanedRootUncheckedError
	return errors.As(err, &unchecked)
}

// IsCleanedRootHeld reports whether err, an ObjectKeys.CompactedRootErr,
// refuses a version's own file because its root under the prefix as
// path.Join cleaned it holds an upload's manifest (markOwnCleanedRoots,
// #2738): the file is that upload's, and delete leaves it where it is
// stored, as a delete before v0.55.0 kept it (#2088 review H1).
func IsCleanedRootHeld(err error) bool {
	var held *cleanedRootHeldError
	return errors.As(err, &held)
}
