package manifest

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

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
//
// #2778 review round 2: the roots are listed in the scope of ctx's read
// (ownRootScope), a chain's or a view's, once each in it, and nothing listed
// is kept past it; a read with no scope lists for m alone, its own root.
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
	scope := ownRootScopeOf(ctx)
	if scope == nil {
		scope = &ownRootScope{}
	}
	at := NewObjectKeys(m, readPrefix)
	judgeOwnRoot(ctx, c, read, bucket, m.Prefix, m.UploadID, files, own,
		func(f *FileEntry) string { return at.Key(f.S3Key) }, scope)
}

// judgeOwnRoot judges own, the files a direct upload before #2052 stored
// for upload id under prefix as path.Join cleaned it, in root files, which
// keyOf gives the key a read reads each at, by the manifests scope lists
// in that root (markOwnCleanedRoots): none, or one that is a copy of the
// upload's (copiedHere), leaves them read there; any other refuses them,
// and a failure of the listing other than S3's refusal does too.
func judgeOwnRoot(ctx context.Context, c s3.ListObjectsV2APIClient, read func(string) (*Manifest, error),
	bucket, prefix, id, files string, own []*FileEntry, keyOf func(*FileEntry) string, scope *ownRootScope) {
	cleaned := cleanedPrefix(prefix)
	keys, err := scope.manifests(ctx, c, bucket, cleaned, id)
	if err != nil {
		// #2778 review, 3: only S3's refusal reads them unchecked, as
		// v0.54.0 read them; any other failure is the read's.
		for _, f := range own {
			f.ancestorErr = &cleanedRootUncheckedError{bucket: bucket, prefix: prefix, version: id, files: files, err: err}
		}
		return
	}
	if len(keys) == 0 {
		return
	}
	held, err := notCopied(bucket, id, keyOf, own, keys, read)
	if err != nil {
		for _, f := range own { // #2778 review round 2, 3
			f.ancestorErr = &cleanedRootUncheckedError{bucket: bucket, prefix: prefix, version: id, files: files, err: err}
		}
		return
	}
	if held == "" {
		return
	}
	for _, f := range own {
		f.ancestorErr = &cleanedRootHeldError{bucket: bucket, prefix: prefix, cleaned: cleaned, version: id,
			files: files, manifest: held}
	}
}

// markOwnCleanedRootsOfView is markOwnCleanedRoots of m, a view of a chain
// read back from its JSON and its state, as a manifest cache reads one
// (MarkCachedView): each file its own version stored under its prefix as
// path.Join cleaned it, judged as a read of that version from readPrefix
// judges it, by the prefix that version records and the upload ID its key
// is in. The state never keeps the verdict, which is one listing's (#2704
// review, 1 and 2), and the listing is made afresh for each call, in a scope
// of its own (ownRootScope), which nothing keeps past it (#2778 review round
// 2, 4). #2778 review round 2, 1: round 1 walked the trees once for each
// version, so a view of 20 made 80 LISTs. The call knows how many roots it
// judges under each cleaned prefix before it lists any (ownRootScope.expect):
// up to ownRootThreshold it lists each one's own root, and past them each
// tree once.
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
	scope := &ownRootScope{}
	ids := map[string]map[string]bool{}
	for _, r := range order {
		p := cleanedPrefix(r.prefix)
		if ids[p] == nil {
			ids[p] = map[string]bool{}
		}
		ids[p][r.id] = true
	}
	for p, of := range ids {
		scope.expect(bucket, p, len(of))
	}
	for _, r := range order {
		files := UploadsPrefix(cleanedPrefix(r.prefix)) + r.id + "/"
		if strings.HasPrefix(at.Key(own[r][0].S3Key), "/") {
			files = "/" + files // read as stored, rooted (#2143)
		}
		judgeOwnRoot(ctx, c, read, bucket, r.prefix, r.id, files, own[r],
			func(f *FileEntry) string { return at.Key(f.S3Key) }, scope)
	}
}

// notCopied returns the key of the first manifest object of keys, in the
// root of upload id's own files under the prefix as path.Join cleaned it,
// in bucket, that isn't a copy of the version's (copiedHere, #2778 review,
// 1): one that records another upload ID or doesn't name each of own, those
// files, as the version reads them (keyOf), or one it can't compare, a
// partial or encrypted one, or one that doesn't decode (errUncompared). ""
// when each is a copy. It reads each with read; a nil read compares none,
// and refuses by the first.
//
// #2778 review round 2, 3: any failure of that read refused the files for
// good, "No flag makes cargoship read them", a 503, a timeout or a
// cancelled read alike. A manifest gone since the listing is none. One S3
// refuses the read of can't be told of, as a tree it refuses the listing of
// can't, and is passed over: unless another refuses them, the files are
// read as v0.54.0 read them. Any other failure is the read's error.
func notCopied(bucket, id string, keyOf func(*FileEntry) string, own []*FileEntry, keys []string,
	read func(string) (*Manifest, error)) (string, error) {
	if read == nil {
		return keys[0], nil
	}
	for _, key := range keys {
		if name := path.Base(key); name != ManifestFileNameGZ && name != ManifestFileName {
			return key, nil // a partial or encrypted one, whose files it can't compare
		}
		h, err := read(key)
		switch {
		case err == nil:
		case errors.Is(err, errUncompared):
			return key, nil
		case isNotFound(err), isAccessDenied(err):
			continue
		default:
			return "", fmt.Errorf("read s3://%s/%s: %w", bucket, key, err)
		}
		if !copiedHere(h, key, id, keyOf, own) {
			return key, nil
		}
	}
	return "", nil
}

// copiedHere reports whether h, the manifest object at key in the root of
// upload id's own files under the prefix as path.Join cleaned it, records
// that upload ID and names each of own, those files, at the key the version
// reads it at (keyOf), with its size and checksum (#2778 review, 1), as a
// copy of the tree from x//y to x/y stores one.
func copiedHere(h *Manifest, key, id string, keyOf func(*FileEntry) string, own []*FileEntry) bool {
	if h == nil || h.UploadID != id {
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
	return true
}

// errUncompared is the error of a manifest object notCopied can't compare
// with a version: one that isn't a final plaintext manifest, or that
// doesn't decode. Such a manifest isn't a copy of the version's, and
// refuses its files.
var errUncompared = errors.New("not a manifest it can compare")

// readManifestObject reads the plaintext manifest object at key in bucket,
// a final one, compressed or not, for notCopied. Any other, and one that
// doesn't decode, is errUncompared; a failure of the GET is S3's error.
func readManifestObject(ctx context.Context, c *s3.Client, bucket, key string) (*Manifest, error) {
	name := path.Base(key)
	if name != ManifestFileNameGZ && name != ManifestFileName {
		return nil, fmt.Errorf("s3://%s/%s isn't a final plaintext manifest: %w", bucket, key, errUncompared)
	}
	data, _, _, err := downloadS3ObjectStored(ctx, c, bucket, key)
	if err != nil {
		return nil, err
	}
	var m *Manifest
	if name == ManifestFileName {
		m, err = FromJSON(data)
	} else {
		m, err = FromJSONCompressed(data)
	}
	if err != nil {
		return nil, fmt.Errorf("s3://%s/%s: %w: %w", bucket, key, errUncompared, err)
	}
	return m, nil
}

// ownRootThreshold is how many upload IDs under one prefix as path.Join
// cleaned it a read judges by listing each one's own root in each uploads/
// tree of the datasets stored there, four LISTs an ID, before it lists each
// of those trees once to its end instead (ownRootScope, #2778 review round
// 2, 2). Round 1 walked every tree to its end for any read, so a restore of
// one version under x//y listed every root of a large dataset stored at x/y;
// round 0 listed each version's own root, so a chain of 5,000 versions made
// 20,000 LISTs. A read of a few versions now lists their roots alone, and one
// of more, a long chain or a view of one, a bounded number: 4 × 8 for the
// first eight, and one walk of each tree.
const ownRootThreshold = 8

// ownRootScope is what one read lists of the upload roots under prefixes as
// path.Join cleaned them, to judge each version's own files a direct upload
// before #2052 stored there (markOwnCleanedRoots, #2778 review round 2): one
// chain read (ResolveChain), one MarkCachedView call, or one read of many
// versions that a caller scopes (WithOwnRootScope). Within it each root is
// listed once, and nothing it lists is kept past it (#2778 review round 2,
// 4): round 1 kept a listing for the process, so a shell session or a
// ghostship agent read a root as holding no manifest for as long as it ran,
// after an upload stored its manifest there. A read with no scope has one
// of its own.
type ownRootScope struct {
	mu sync.Mutex
	of map[ownRootPlace]*ownRootListing
}

// ownRootPlace is a bucket and a prefix as path.Join cleaned it, whose
// uploads/ trees (compactedRootTrees) an ownRootListing lists.
type ownRootPlace struct{ bucket, prefix string }

// ownRootListing is what an ownRootScope listed at one ownRootPlace.
type ownRootListing struct {
	asked    map[string]bool     // the upload IDs whose roots were asked of
	expected int                 // how many a view will ask of (expect)
	roots    map[string][]string // by upload ID, the manifest objects listed directly in its root, in tree order
	walked   bool                // each tree was listed to its end: a root not in roots holds none
	denied   map[string]bool     // the trees S3 refused a listing of (#2778 review round 2, 5)
	err      error               // a listing that failed other than by S3's refusal: the read's, for each root not listed
}

// ownRootScopeKey is the context key of a read's ownRootScope.
type ownRootScopeKey struct{}

// WithOwnRootScope returns ctx scoped to one read of the versions read with
// it, for the check of each version's own files a direct upload before
// v0.52.0 stored under its prefix as path.Join cleaned it (#2738): the roots
// of those files are listed once for the read, and nothing listed is kept
// past it. A ctx scoped already is returned as it is. ResolveChain scopes the
// chain it reads; a caller that reads every version of a prefix, one after
// another, scopes them, or each lists its own root.
func WithOwnRootScope(ctx context.Context) context.Context {
	if ownRootScopeOf(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, ownRootScopeKey{}, &ownRootScope{})
}

// ownRootScopeOf returns the ownRootScope ctx is scoped to, nil for none.
func ownRootScopeOf(ctx context.Context) *ownRootScope {
	s, _ := ctx.Value(ownRootScopeKey{}).(*ownRootScope)
	return s
}

// listing returns what s listed at bucket and prefix, which s.mu guards.
func (s *ownRootScope) listing(bucket, prefix string) *ownRootListing {
	if s.of == nil {
		s.of = map[ownRootPlace]*ownRootListing{}
	}
	at := ownRootPlace{bucket, prefix}
	l := s.of[at]
	if l == nil {
		l = &ownRootListing{asked: map[string]bool{}, roots: map[string][]string{}, denied: map[string]bool{}}
		s.of[at] = l
	}
	return l
}

// expect tells s that a read will ask of n upload roots under prefix, the
// prefix as path.Join cleaned it, in bucket, as a view knows before it asks
// (markOwnCleanedRootsOfView): over ownRootThreshold, the first ask lists
// each tree once.
func (s *ownRootScope) expect(bucket, prefix string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.listing(bucket, prefix)
	l.expected = max(l.expected, n)
}

// manifests returns the keys of the manifest objects directly in upload
// root id of any uploads/ tree of the datasets stored at prefix, the prefix
// as path.Join cleaned it, in bucket (compactedRootTrees), in tree order,
// none for a root that holds none, or that is in a tree S3 refused a
// listing of, which can't tell (#2778 review round 2, 5). Up to
// ownRootThreshold IDs, it lists each one's root in each tree; past them, each
// tree once, to its end. A tree S3 refuses isn't listed again in the read,
// and a listing that fails otherwise is the error of each root not listed
// before it.
func (s *ownRootScope) manifests(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.listing(bucket, prefix)
	if keys, seen := l.roots[id]; seen || l.walked {
		return keys, nil
	}
	if l.err != nil {
		return nil, l.err
	}
	l.asked[id] = true
	if max(len(l.asked), l.expected) <= ownRootThreshold {
		keys, err := listOwnRoot(ctx, c, bucket, prefix, id, l.denied)
		if err != nil {
			l.err = err
			return nil, err
		}
		l.roots[id] = keys
		return keys, nil
	}
	if err := l.walk(ctx, c, bucket, prefix); err != nil {
		l.err = err
		return nil, err
	}
	return l.roots[id], nil
}

// walk lists each uploads/ tree of the datasets stored at prefix in bucket
// (compactedRootTrees) that S3 hasn't refused, once, to its end, as
// uploadsTreeHoldsManifest lists one, and records each root's manifest
// objects in l (ownRootScope.manifests).
func (l *ownRootListing) walk(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string) error {
	roots := map[string][]string{}
	for _, base := range compactedRootTrees(prefix) {
		if l.denied[base] {
			continue
		}
		err := walkUploadsTree(ctx, c, bucket, base, func(id, name, key string) bool {
			if !strings.Contains(name, "/") && IsManifestObjectName(name) {
				roots[id] = append(roots[id], key)
			}
			return false
		})
		if err != nil && isAccessDenied(err) { // #2778 review, 3: a tree it can't tell of
			l.denied[base] = true
			continue
		}
		if err != nil {
			return err
		}
	}
	l.roots, l.walked = roots, true
	return nil
}

// listOwnRoot returns the keys of the objects with a manifest object's name
// (IsManifestObjectName) directly in upload root id of each uploads/ tree of
// the datasets stored at prefix in bucket (compactedRootTrees) but those in
// denied, in tree order (ownRootScope.manifests). It lists, in each, only
// the names a manifest object can have: those that start with "manifest",
// one level down. A tree S3 refuses the listing of is added to denied.
func listOwnRoot(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, id string, denied map[string]bool) ([]string, error) {
	var keys []string
	for _, tree := range compactedRootTrees(prefix) {
		if denied[tree] {
			continue
		}
		root := tree + id + "/"
		in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root + manifestName),
			Delimiter: aws.String("/")}
		for {
			out, err := s3list.ListObjectsV2(ctx, c, in)
			if err != nil && isAccessDenied(err) {
				denied[tree] = true // #2778 review, 3: a tree it can't tell of
				break
			}
			if err != nil {
				return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range out.Contents {
				key := aws.ToString(o.Key)
				if name, ok := strings.CutPrefix(key, root); ok && IsManifestObjectName(name) {
					keys = append(keys, key)
				}
			}
			if !aws.ToBool(out.IsTruncated) {
				break
			}
			next := aws.ToString(out.NextContinuationToken)
			if next == "" || next == aws.ToString(in.ContinuationToken) {
				return nil, fmt.Errorf("list s3://%s/%s: S3 said more objects follow, but gave no way on", bucket, root)
			}
			in.ContinuationToken = aws.String(next)
		}
	}
	return keys, nil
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
// 3): the listing that checks whether an upload's manifest is stored there,
// or, since round 2, 3, the read of one stored there that tells whether it
// is a copy of the version's (notCopied), failed with err, other than by
// S3's refusal.
type cleanedRootUncheckedError struct {
	bucket, prefix string
	version, files string
	err            error
}

func (e *cleanedRootUncheckedError) Error() string {
	return fmt.Sprintf("can't read the files of upload %s under s3://%s/%s, where a direct upload before v0.52.0 to "+
		"s3://%s/%s stored them: can't tell whether an upload's manifest stored there makes them that upload's: %v. "+
		"Run it again once S3 answers (#2738)", e.version, e.bucket, e.files, e.bucket, e.prefix, e.err)
}

func (e *cleanedRootUncheckedError) Unwrap() error { return e.err }

// IsCleanedRootUnchecked reports whether err, an ObjectKeys.CompactedRootErr,
// refuses a version's own file because the listing that checks its root
// under the prefix as path.Join cleaned it, or the read of a manifest there,
// failed (cleanedRootUncheckedError, #2778 review, 3).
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
