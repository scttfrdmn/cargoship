package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// allowNestedUploadsFlag is the flag delete and dataset prune take to delete
// what is in, or beside, an upload root nested in their own (#2877, #2935).
const allowNestedUploadsFlag = "allow-nested-uploads"

// nestedUploadsIssue is the issue a refusal over a nested upload root names.
const nestedUploadsIssue = "https://github.com/scttfrdmn/cargoship/issues/2877"

// allowNestedUploadsUsage is that flag's help, what it deletes named by the
// command's own words for what it removes; multiparts says whether the
// command aborts multipart uploads, which then mark a nested root too, and
// unreadable whether it takes --allow-unreadable, which deletes a nested
// root whose manifest it can't read (#3166 review round 12).
func allowNestedUploadsUsage(removed string, multiparts, unreadable bool) string {
	takes := "deletes"
	if multiparts {
		takes = "deletes, or aborts,"
	}
	unread := "refused too"
	if unreadable {
		unread = "refused too, unless --allow-unreadable is given as well, which deletes it unjudged"
	}
	return "Delete " + removed + " though some of what it " + takes + " is in, or beside, an upload root nested in " +
		"its own, uploads/<id>/ below it, that holds what CargoShip writes in an upload's root (" +
		nestedMarks(multiparts) + "), which it otherwise refuses: another upload may be stored there. It deletes them " +
		"as releases before v0.56.0 did and names each such root once it is done. It reads each manifest there " +
		"first: one a later release wrote is refused whatever the flags (#3166), and one it can't read is " + unread +
		". A root it can't list is refused whatever the flags. The budget entries of an upload " +
		"stored there close only in a budget store here that records them at that location; budget reconcile closes " +
		"the others"
}

// nestedMarks says what marks a nested root: a manifest, a chunk or a file
// under its files/ (#2964), but one a manifest the command read names in
// its own files/ (filesMark), and a multipart upload, for a command that
// aborts them.
func nestedMarks(multiparts bool) string {
	if multiparts {
		return "a manifest, a chunk, a file under files/ (unless a manifest it read names it, in its own files/), " +
			"or a multipart upload"
	}
	return "a manifest, a chunk or a file under files/ (unless a manifest it read names it, in its own files/)"
}

// nestedTaken says what a command takes that touches a nested root: the
// objects it deletes, and the multipart uploads it aborts, for one that does.
func nestedTaken(multiparts bool) string {
	if multiparts {
		return "object(s) or multipart upload(s)"
	}
	return "object(s)"
}

// nestedUploads finds the upload roots, P/uploads/<id>/, nested in a
// command's own roots that hold what CargoShip writes in an upload's root
// (#2877, #2935): a manifest-named object directly in it (final, gzipped,
// encrypted, partial or a backup), a chunk under one of its shard-
// directories, a file under its files/ (#2964), unless the root is in the
// files/ of one of the command's own roots and a manifest the command read
// names the file, or, for delete, which aborts them, a multipart upload under
// it. Another upload may be stored there, which delete and prune would take
// with their own objects, and whose manifest no reader of the command's
// upload reads. It reads no manifest: what decides is where things are, what
// they are named, and whether the command's own manifests name them.
type nestedUploads struct {
	own        []string               // the command's own roots
	roots      map[string]*nestedRoot // each nested root that holds one, by its key
	multiparts bool                   // the multipart uploads under own were looked at (lookMultiparts)
	// named reports whether a manifest the command read names key: delete's
	// upload's, final or partial, and prune's dataset's versions. nil names
	// nothing, as for an upload with no manifest, so every file under a
	// nested root's files/ marks it.
	named func(key string) bool
	// trees holds the files/ of each of the command's own roots whose upload
	// may store its tree there (filesTree): a nested root under one may be a
	// directory of that tree, uploads/<x>/ of a web site's, so a file in its
	// files/ that named names marks nothing (#2964 review, round 1). A file
	// under any other nested root's files/ marks it whatever names it: a
	// planted manifest can name each file of an upload that saved none.
	trees map[string]bool
	// looks counts the looks it made, each of which counts anew the files
	// under the nested roots it lists (nestedRoot.files).
	looks int
}

// addTrees takes the files/ of each of roots, roots of the command's own
// whose upload may store its tree there, into n.trees.
func (n *nestedUploads) addTrees(roots ...string) {
	if n.trees == nil {
		n.trees = map[string]bool{}
	}
	for _, r := range roots {
		if strings.HasSuffix(r, "/") {
			n.trees[r+nestedFilesDir] = true
		}
	}
}

// inTree reports whether r, a nested root, is in one of n.trees.
func (n *nestedUploads) inTree(r string) bool {
	for i := range len(r) {
		if r[i] == '/' && n.trees[r[:i+1]] {
			return true
		}
	}
	return false
}

// filesTree reports whether the upload whose manifest is m may store its
// tree under files/ in its roots, as a direct upload since v0.44.0 does: one
// whose manifest records no chunk, or wasn't read (nil). A chunked upload
// stores no tree there, so nothing under its files/ is its own.
func filesTree(m *manifest.Manifest) bool {
	return m == nil || len(m.Chunks) == 0 && m.TotalChunks == 0
}

// nestedRoot is what a nested upload root holds that marks it, each once.
type nestedRoot struct {
	objects    []string // its manifest-named objects and chunks
	multiparts []string // the keys of the multipart uploads under it
	held       map[nestedHeld]bool
	// unnamed is the first file under its files/ that marks it, in one of the
	// command's own trees, that no manifest the command read names: the
	// command's own upload may have stored it, as an interrupted one stores
	// each file before its partial manifest names it (#2964 review, round 1).
	unnamed string
	// file is the first, by key, of the files under its files/ that mark it,
	// and files how many the latest look that listed it found (filesLook):
	// holding each, as objects holds the rest, kept every key of an upload
	// of half a million files in memory, and listed each (#2964 review, round
	// 2, 3). namedFile is the first of them a manifest the command read
	// names, for the refusal.
	file, namedFile  string
	files, filesLook int
}

// markFile takes in key, a file under r's files/ that marks it, found by
// look: r holds the first such, by key, and counts each once a look.
func (r *nestedRoot) markFile(key string, look int) {
	if r.file == "" || key < r.file {
		r.file = key
	}
	if r.filesLook != look {
		r.filesLook, r.files = look, 0
	}
	r.files++
}

// nestedHeld is one of what a nestedRoot holds: an object's key, or a
// multipart upload's.
type nestedHeld struct {
	key       string
	multipart bool
}

// hold adds key to what r holds, an object's or, multipart, a multipart
// upload's, unless r holds it already: a set, as an inner upload of 100,000
// chunks makes a list scan for each too slow.
func (r *nestedRoot) hold(key string, multipart bool) {
	h := nestedHeld{key: key, multipart: multipart}
	if r.held[h] {
		return
	}
	if r.held == nil {
		r.held = map[nestedHeld]bool{}
	}
	r.held[h] = true
	if multipart {
		r.multiparts = append(r.multiparts, key)
	} else {
		r.objects = append(r.objects, key)
	}
}

// nestedListAPI is the listings nestedUploads makes; *s3.Client satisfies
// it.
type nestedListAPI interface {
	s3.ListObjectsV2APIClient
	s3.ListMultipartUploadsAPIClient
}

// newNestedUploads is the nestedUploads of a command that takes keys, read
// under prefix: its own roots are the upload root at prefix that each of
// keys is in (uploadRootOf), in either spelling, and each of extra, the
// roots it takes as its own elsewhere (a rooted root, the root under the
// prefix path.Join cleaned).
func newNestedUploads(prefix string, keys []string, extra ...[]string) *nestedUploads {
	n := &nestedUploads{roots: map[string]*nestedRoot{}}
	add := func(r string) {
		if strings.HasSuffix(r, "/") && !slices.Contains(n.own, r) {
			n.own = append(n.own, r)
		}
	}
	for _, k := range keys {
		if r, ok := uploadRootOf(prefix, k); ok {
			add(r)
		}
	}
	for _, rs := range extra {
		for _, r := range rs {
			add(r)
		}
	}
	slices.Sort(n.own)
	return n
}

// rootsOf returns the upload roots nested in n's own roots that key is in,
// outermost first: each key[:j] that ends in an uploads/<id>/ segment below
// one of them, with more of key after it, that is no own root itself. The
// pre-#1012 spelling, <prefix>//uploads/<id>/ (manifest.UploadsPrefixes),
// is one: its uploads/ follows a slash too.
func (n *nestedUploads) rootsOf(key string) []string {
	var out []string
	for _, o := range n.own {
		rest, ok := strings.CutPrefix(key, o)
		if !ok {
			continue
		}
		for i := 0; i < len(rest); {
			j := strings.Index(rest[i:], uploadsSegment)
			if j < 0 {
				break
			}
			at := i + j
			i = at + 1
			if at > 0 && rest[at-1] != '/' {
				continue
			}
			id, after, ok := strings.Cut(rest[at+len(uploadsSegment):], "/")
			if !ok || !manifest.IsUploadIDSegment(id) || after == "" {
				continue
			}
			r := o + rest[:at+len(uploadsSegment)+len(id)+1]
			if !slices.Contains(n.own, r) && !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	slices.SortFunc(out, func(a, b string) int { return len(a) - len(b) })
	return out
}

// uploadsSegment is the key segment an upload root's ID follows.
const uploadsSegment = "uploads/"

// object takes in key, an object listed under n's own roots: a manifest-named
// object directly in a nested root, one under a shard- directory of it, or
// one under its files/ (filesMark), marks that root.
func (n *nestedUploads) object(key string) {
	for _, r := range n.rootsOf(key) {
		rel := key[len(r):]
		if nestedUploadMarker(rel) {
			n.root(r).hold(key, false)
			continue
		}
		if marks, own := n.filesMark(key, r, rel); marks {
			nr := n.root(r)
			nr.markFile(key, n.looks)
			switch {
			case own && (nr.unnamed == "" || key < nr.unnamed):
				nr.unnamed = key
			case !own && n.named != nil && n.named(key) && (nr.namedFile == "" || key < nr.namedFile):
				nr.namedFile = key
			}
		}
	}
}

// filesMark reports whether key, at rel in nested root r, is a file under
// r's files/ that marks r (#2964), and whether r is in one of n.trees. Until
// its first manifest is saved, a direct upload's root holds only its files:
// a run between its first file and its first partial manifest, and a sync
// with --writer-id, which saves none, for all of its run. Delete took them,
// and the upload's manifest then named files that were gone. A tree the
// command's own upload stored that holds uploads/<x>/files/ itself, as a web
// site's may, is in its files/ and named by its manifest, so it marks
// nothing there; anywhere else a file there marks r whatever names it.
func (n *nestedUploads) filesMark(key, r, rel string) (marks, own bool) {
	if len(rel) <= len(nestedFilesDir) || !strings.HasPrefix(rel, nestedFilesDir) {
		return false, false
	}
	if !n.inTree(r) {
		return true, false
	}
	return n.named == nil || !n.named(key), true
}

// nestedFilesDir is the directory of an upload root a direct upload stores
// its files under.
const nestedFilesDir = "files/"

// nestedUploadMarker reports whether rel, an object's key relative to an
// upload root, is one CargoShip writes there: a name directly in it that
// starts with "manifest.", as each manifest object's does, its backups' too,
// or a key under a shard- directory, as each chunk's is. It is the shape
// manifest's ownObjectShaped takes an upload's own object by. A direct
// upload's files are under files/, which marks a root only as filesMark
// says, so a tree uploaded
// with a directory named uploads doesn't make one of its subdirectories a
// nested root.
func nestedUploadMarker(rel string) bool {
	if !strings.Contains(rel, "/") {
		return strings.HasPrefix(rel, "manifest.")
	}
	return strings.HasPrefix(rel, "shard-")
}

// multipart takes in key, a multipart upload's under n's own roots, which
// marks each nested root it is under.
func (n *nestedUploads) multipart(key string) {
	for _, r := range n.rootsOf(key) {
		n.root(r).hold(key, true)
	}
}

// root returns the nestedRoot at r, made when there is none.
func (n *nestedUploads) root(r string) *nestedRoot {
	if n.roots[r] == nil {
		n.roots[r] = &nestedRoot{}
	}
	return n.roots[r]
}

// nestedSeen is what a command listed already of its own roots, for
// nestedUploads.look: the keys of the objects and multipart uploads it
// listed, and the roots it listed whole for each.
type nestedSeen struct {
	objects, objectRoots       []string
	multiparts, multipartRoots []string
}

// look is lookObjects, then lookMultiparts: what delete, which aborts the
// multipart uploads it finds stale, looks at.
func (n *nestedUploads) look(ctx context.Context, client nestedListAPI, bucket string, objectKeys, multipartKeys []string,
	seen nestedSeen, again bool) error {
	if err := n.lookObjects(ctx, client, bucket, objectKeys, seen, again); err != nil {
		return err
	}
	return n.lookMultiparts(ctx, client, bucket, objectKeys, multipartKeys, seen)
}

// lookObjects takes in the objects seen lists, and lists, in bucket, each of
// n's own roots that one of objectKeys, the objects the command deletes, is
// in, unless seen lists the root, or one it is under, whole already. With
// again, what it lists is instead each nested root one of objectKeys is in,
// the check just before the deletes: what stored its first manifest or
// chunk there meanwhile.
func (n *nestedUploads) lookObjects(ctx context.Context, client s3.ListObjectsV2APIClient, bucket string,
	objectKeys []string, seen nestedSeen, again bool) error {
	n.looks++
	for _, k := range seen.objects {
		n.object(k)
	}
	var roots []string
	for _, o := range n.own {
		if !again && hasKeyUnder(objectKeys, o) && !underAnyRoot(o, seen.objectRoots) {
			roots = append(roots, o)
		}
	}
	if again {
		listing := map[string]bool{}
		for _, k := range objectKeys {
			for _, r := range n.rootsOf(k) {
				if !listing[r] && !underAnyRoot(r, roots) {
					listing[r] = true
					roots = append(roots, r)
				}
			}
		}
	}
	for _, r := range roots {
		listed, err := listObjectsUnder(ctx, client, bucket, []string{r})
		if err != nil {
			return &nestedListError{root: r, err: err}
		}
		for k := range listed {
			n.object(k)
		}
	}
	return nil
}

// nestedListError is a nested look's listing that failed, err, which names
// it: of the objects under root, or, multiparts, of the multipart uploads
// there. #3166 review round 13: what it failed by decides the way on from
// it (nestedWayOn), as a retry is none from S3 refusing a policy's listing.
type nestedListError struct {
	root       string
	multiparts bool
	err        error
}

// Error implements error.
func (e *nestedListError) Error() string { return e.err.Error() }

// Unwrap returns the listing's error.
func (e *nestedListError) Unwrap() error { return e.err }

// lookMultiparts takes in the multipart uploads seen lists, and lists, in
// bucket, those under each of n's own roots that one of objectKeys, or of
// multipartKeys, the multipart uploads the command aborts, is in, unless
// seen lists the root, or one it is under, whole already. Only a command
// that aborts multipart uploads looks: prune aborts none, and a nested root
// that only a multipart upload marks holds no object it deletes, as a part
// is no object, and a chunk its upload completed marks the root itself.
func (n *nestedUploads) lookMultiparts(ctx context.Context, client s3.ListMultipartUploadsAPIClient, bucket string,
	objectKeys, multipartKeys []string, seen nestedSeen) error {
	n.multiparts = true
	for _, k := range seen.multiparts {
		n.multipart(k)
	}
	for _, o := range n.own {
		if !hasKeyUnder(objectKeys, o) && !hasKeyUnder(multipartKeys, o) || underAnyRoot(o, seen.multipartRoots) {
			continue
		}
		p := s3list.NewListMultipartUploadsPaginator(client, &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket),
			Prefix: aws.String(o)})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				return &nestedListError{root: o, multiparts: true,
					err: fmt.Errorf("list the multipart uploads under s3://%s/%s: %w", bucket, o, err)}
			}
			for _, u := range page.Uploads {
				if k := aws.ToString(u.Key); strings.HasPrefix(k, o) {
					n.multipart(k)
				}
			}
		}
	}
	return nil
}

// hasKeyUnder reports whether one of keys is under root.
func hasKeyUnder(keys []string, root string) bool {
	return slices.ContainsFunc(keys, func(k string) bool { return strings.HasPrefix(k, root) })
}

// underAnyRoot reports whether key is under one of roots.
func underAnyRoot(key string, roots []string) bool {
	return slices.ContainsFunc(roots, func(r string) bool { return strings.HasPrefix(key, r) })
}

// nestedParent is the prefix the upload at nested root r was stored under:
// r without its uploads/<id>/.
func nestedParent(r string) string {
	p := strings.TrimSuffix(r, "/")
	return strings.TrimSuffix(p[:strings.LastIndex(p, "/")+1], uploadsSegment)
}

// cleanedPrefix is p, a prefix that ends in a slash, as path.Join cleans it:
// its // collapsed and its . and .. segments resolved, a leading slash kept
// (#2964). It is "" for one that cleans to nothing, or to the bucket root.
func cleanedPrefix(p string) string {
	c := path.Clean(p)
	if c == "." || c == "/" || strings.HasPrefix(c, "../") || c == ".." {
		return ""
	}
	return c + "/"
}

// nestedTouch is a nested upload root that a command's keys touch.
type nestedTouch struct {
	root string
	nestedRoot
}

// nestedTouched is what of n a command's keys touch: each nested root one
// of them is in, or beside, under the prefix the upload there was stored
// under (nestedParent), where a direct upload before v0.31.0 stored its
// files; and how many of the keys do. A root whose upload was stored right
// in one of the command's own roots, at <own root>uploads/<id>/, is touched
// only by what is in it: beside it are the command's own objects, which
// such an upload's files can't be told from.
//
// #2964: keys and roots are matched as they are, and once cleaned as
// path.Join cleans them (cleanedPrefix), as a direct upload's files were
// keyed. One before v0.31.0 stored its files at path.Join(prefix, path),
// beside a manifest it stored at the prefix as given: for p// at p/<path>
// beside p//uploads/<id>/, and for x//y at x/y/<path>. One from v0.31.0 to
// v0.51.x stored them under x/y/uploads/<id>/ beside x//y/uploads/<id>/
// (#2052).
type nestedTouched struct {
	roots      []nestedTouch
	keys       int
	multiparts bool // the command aborts multipart uploads, which mark a root too
}

// touching returns what of n keys, what a command deletes or aborts, touch.
// Each key's prefixes are looked up, so it takes the length of the keys,
// however many roots there are.
func (n *nestedUploads) touching(keys []string) nestedTouched {
	t := nestedTouched{multiparts: n.multiparts}
	own := map[string]bool{}
	for _, o := range n.own {
		own[o] = true
		if c := cleanedPrefix(o); c != "" {
			own[c] = true
		}
	}
	// The prefix a key touches a root under, to the roots: as they are
	// (at), and cleaned (cleaned), for a key cleaned.
	at, cleaned := map[string][]string{}, map[string][]string{}
	for r := range n.roots {
		p := nestedParent(r)
		if own[p] || own[cleanedPrefix(p)] {
			p = r
		}
		at[p] = append(at[p], r)
		if c := cleanedPrefix(p); c != "" && c != p {
			cleaned[c] = append(cleaned[c], r)
		}
	}
	if len(at) == 0 {
		return t
	}
	// Each key is counted once, by its spelling cleaned: prune's keys hold
	// each object's other spellings too, as its pre-#1012 one, p//uploads/.
	in, touches := map[string]bool{}, map[string]bool{}
	touch := func(k, as string, at map[string][]string) {
		for i := range len(as) {
			if as[i] != '/' {
				continue
			}
			for _, r := range at[as[:i+1]] {
				in[r], touches[path.Clean(k)] = true, true
			}
		}
	}
	for _, k := range keys {
		touch(k, k, at)
		if len(cleaned) > 0 {
			touch(k, path.Clean(k), cleaned)
		}
	}
	for _, r := range slices.Sorted(maps.Keys(in)) {
		t.roots = append(t.roots, nestedTouch{root: r, nestedRoot: *n.roots[r]})
	}
	t.keys = len(touches)
	return t
}

// holding says what t holds that marks it, up to three of them, by their
// keys in it.
func (t nestedTouch) holding() string {
	var what []string
	for _, k := range t.objects {
		what = append(what, strings.TrimPrefix(k, t.root))
	}
	more := 0
	if t.file != "" {
		what = append(what, strings.TrimPrefix(t.file, t.root))
		more = t.files - 1
	}
	for _, k := range t.multiparts {
		what = append(what, "a multipart upload at "+strings.TrimPrefix(k, t.root))
	}
	if len(what) > 3 {
		more += len(what) - 3
		what = what[:3]
	}
	if more > 0 {
		return strings.Join(what, ", ") + fmt.Sprintf(" and %d more", more)
	}
	return strings.Join(what, ", ")
}

// refusal is the error of a command that would delete, or abort, t's keys
// in bucket, nil when they touch no nested root: refusing says what it
// refuses and that it changed nothing. Each root is named, the first ten,
// with the commands that check what it holds (checks), and what a list that
// can't read it means: an upload there may still be running, or was
// interrupted (#2982). A manifest-named
// object, or a chunk, that named reports the command's own manifest names
// may be the file of a direct upload of a tree that holds uploads/<id>/
// itself, of owner ("upload X"), and the error says how to tell.
func (t nestedTouched) refusal(bucket, refusing, owner string, named func(string) bool) error {
	if len(t.roots) == 0 {
		return nil
	}
	var b strings.Builder
	takes := "delete"
	if t.multiparts {
		takes = "delete or abort"
	}
	fmt.Fprintf(&b, "%s: %d %s it would %s are in, or beside, %d upload root(s) inside its own, uploads/<id>/ below "+
		"it, that hold what CargoShip writes in an upload's root (%s), so another upload may be stored there, and "+
		"would go with them (%s):", refusing, t.keys, nestedTaken(t.multiparts), takes, len(t.roots),
		nestedMarks(t.multiparts), nestedUploadsIssue)
	t.list(&b, bucket, "\n  - ", "\n  ", termsafe.Line)
	var hints []string
	check := func(k string) string {
		return fmt.Sprintf("%s shows when it was written, with %s other objects if it stored it, and CloudTrail's "+
			"PutObject events say who wrote it.", "aws s3api head-object --bucket "+shellarg.Quote(bucket)+" --key "+
			shellarg.Quote(k), owner)
	}
	// The #3079 review, round 4, 1: a key that can't be shown on one line as
	// it is (lineSafe) is shown escaped, with no command, which couldn't
	// name it.
	shown := func(k string) (string, string) {
		if !lineSafe(k) {
			return termsafe.Line(k), "It is shown escaped: " + unsafeKeyWhy + "."
		}
		return k, check(k)
	}
	for _, r := range t.roots {
		if named != nil {
			k := r.namedFile
			if i := slices.IndexFunc(r.objects, named); i >= 0 {
				k = r.objects[i]
			}
			if k != "" {
				k, how := shown(k)
				hints = append(hints, fmt.Sprintf("\n  s3://%s/%s may be %s own file: its manifest names it, as it "+
					"names the files of a tree it uploaded that holds uploads/<id>/ itself. %s", bucket, k, owner, how))
				continue
			}
		}
		// #2964 review, round 1: and one its own may have stored that no
		// manifest names yet, which nothing tells from another upload's.
		if k := r.unnamed; k != "" {
			k, how := shown(k)
			hints = append(hints, fmt.Sprintf("\n  s3://%s/%s may be %s own file, though no manifest it read names "+
				"it: it is under %s files/, where an interrupted run stores each file before its partial manifest "+
				"names it. %s", bucket, k, owner, owner, how))
		}
	}
	if len(hints) > 3 {
		hints = append(hints[:3], fmt.Sprintf("\n  ... and %d more such", len(hints)-3))
	}
	// #2982: list reads only a final manifest, so it fails on an upload
	// still running or interrupted, which a root may hold, and a failure
	// isn't "nothing there": each root's checks, and what they mean.
	// Review round 1: nor does aws s3 ls show a multipart upload that hasn't
	// completed, all a root may hold of a running upload.
	fmt.Fprintf(&b, "\nBefore you pass --%s, check each root. cargoship list lists an upload only once it has saved "+
		"its final manifest, and fails, as with NoSuchKey, on one that holds only its files, under files/, or only a "+
		"partial manifest: a root it can't read may still hold an upload that is still running, or was interrupted. "+
		"aws s3 ls --recursive lists the objects a root holds, and when each was written, but no multipart upload "+
		"that hasn't completed, as a running upload's chunk or large file is until it is stored: aws s3api "+
		"list-multipart-uploads lists those, and when each began. CloudTrail's PutObject and CreateMultipartUpload "+
		"events say who wrote them. If anything there is recent, an object or a multipart upload, an upload may "+
		"still be storing there: wait, and check again.", allowNestedUploadsFlag)
	t.checks(&b, bucket)
	b.WriteString(strings.Join(hints, ""))
	fmt.Fprintf(&b, "\nOnce you are sure no other upload is stored there, --%s deletes them as releases before "+
		"v0.56.0 did. An upload stored there keeps its budget entries open in a budget store other than this one, "+
		"such as another machine's; cargoship budget reconcile, run with that store, closes them.", allowNestedUploadsFlag)
	return errors.New(b.String())
}

// checks writes the commands that check what each of t's roots in bucket
// holds, the first ten (#2982): cargoship list, which reads its upload's
// final manifest; aws s3 ls --recursive, which lists every object there with
// when it was written, a running or interrupted upload's too; and aws s3api
// list-multipart-uploads, which lists the multipart uploads there that
// haven't completed, which aws s3 ls doesn't (review round 1). Each is at
// the root as the keys that mark it spell it, which rootsOf takes from
// them: a root matched collapsed is one of its own, with its own checks.
// The #3079 review, round 3, 3: one that can't be shown on one line as it
// is (lineSafe) is shown escaped, with no command, which couldn't name it.
func (t nestedTouched) checks(b *strings.Builder, bucket string) {
	for i, r := range t.roots {
		if i == 10 {
			fmt.Fprintf(b, "\n  ... and %d more root(s), each checked the same way", len(t.roots)-10)
			break
		}
		if !lineSafe(r.root) {
			fmt.Fprintf(b, "\n  s3://%s/%s%s", bucket, termsafe.Line(r.root), escapedKey)
			continue
		}
		url := "s3://" + bucket + "/" + r.root
		fmt.Fprintf(b, "\n  cargoship list %s\n  aws s3 ls --recursive %s\n  aws s3api list-multipart-uploads --bucket %s "+
			"--prefix %s", shellarg.Quote(strings.TrimSuffix(url, "/")), shellarg.Quote(url), shellarg.Quote(bucket),
			shellarg.Quote(r.root))
	}
}

// list writes each of t's roots in bucket, the first ten, each after item,
// with what it holds, and how many more after more: each as show gives it,
// as a listing may give any. A refusal or a warning, on stderr, shows each
// on one line (termsafe.Line, the #3079 review, round 3, 3); a plan on
// stdout as termsafe.LineFor writes it there, so piped it is data, as it
// is (round 4).
func (t nestedTouched) list(b *strings.Builder, bucket, item, more string, show func(string) string) {
	for i, r := range t.roots {
		if i == 10 {
			fmt.Fprintf(b, "%s... and %d more", more, len(t.roots)-10)
			break
		}
		fmt.Fprintf(b, "%ss3://%s/%s, which holds %s", item, bucket, show(r.root), show(r.holding()))
	}
}

// lineFor returns the func that shows a key as termsafe.LineFor writes it
// to w.
func lineFor(w io.Writer) func(string) string {
	return func(s string) string { return termsafe.LineFor(w, s) }
}

// printTaken says, before a command with --allow-nested-uploads deletes t's
// keys, at indent, that it takes them with what it removes.
func (t nestedTouched) printTaken(w io.Writer, bucket, indent string) {
	if len(t.roots) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%sNested uploads:   %d %s in, or beside, %d upload root(s) inside its own that hold what "+
		"CargoShip writes in an upload's root; taken with it (--%s):", indent, t.keys, nestedTaken(t.multiparts),
		len(t.roots), allowNestedUploadsFlag)
	t.list(&b, bucket, "\n"+indent+"  - ", "\n"+indent+"  ", lineFor(w))
	_, _ = fmt.Fprintln(w, b.String())
}

// printDeleted says, once a command with --allow-nested-uploads deleted, at
// indent, each nested root it deleted in, or beside, and which budget
// entries of an upload stored there it doesn't close: this budget store's
// record of the deletion closes those it holds at that location (#2687),
// and none in another store, nor one recorded before v0.52.0, which records
// no location.
func (t nestedTouched) printDeleted(w io.Writer, bucket, indent string) {
	if len(t.roots) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%sNested uploads:   taken in, or beside, %d upload root(s) inside its own that held what "+
		"CargoShip writes in an upload's root (--%s):", indent, len(t.roots), allowNestedUploadsFlag)
	for i, r := range t.roots {
		if i == 10 {
			fmt.Fprintf(&b, "\n%s  ... and %d more", indent, len(t.roots)-10)
			break
		}
		fmt.Fprintf(&b, "\n%s  - s3://%s/%s", indent, bucket, termsafe.LineFor(w, r.root)) // the #3079 review, round 4, 2
	}
	fmt.Fprintf(&b, "\n%sThe budget entries of an upload stored there closed with what was deleted only in a budget store "+
		"here that records them at that location. One in another budget store, such as another machine's, or recorded "+
		"before v0.52.0, which records no location, stays open: cargoship budget reconcile, run with that store, "+
		"shows it, and cargoship budget reconcile PROJECT --apply closes it.", indent)
	_, _ = fmt.Fprintln(w, b.String())
}
