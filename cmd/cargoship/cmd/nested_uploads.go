package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
)

// allowNestedUploadsFlag is the flag delete and dataset prune take to delete
// what is in, or beside, an upload root nested in their own (#2877, #2935).
const allowNestedUploadsFlag = "allow-nested-uploads"

// nestedUploadsIssue is the issue a refusal over a nested upload root names.
const nestedUploadsIssue = "https://github.com/scttfrdmn/cargoship/issues/2877"

// allowNestedUploadsUsage is that flag's help, what it deletes named by the
// command's own words for what it removes.
func allowNestedUploadsUsage(removed string) string {
	return "Delete " + removed + " though some of what it deletes, or aborts, is in, or beside, an upload root nested " +
		"in its own, uploads/<id>/ below it, that holds what CargoShip writes in an upload's root (a manifest, a chunk " +
		"or a multipart upload), which it otherwise refuses: another upload may be stored there. It deletes them as " +
		"releases before v0.56.0 did and names each such root once it is done. The budget entries of an upload stored " +
		"there close only in a budget store here that records them at that location; budget reconcile closes the others"
}

// nestedUploads finds the upload roots, P/uploads/<id>/, nested in a
// command's own roots that hold what CargoShip writes in an upload's root
// (#2877, #2935): a manifest-named object directly in it (final, gzipped,
// encrypted, partial or a backup), a chunk under one of its shard-
// directories, or a multipart upload under it. Another upload may be stored
// there, which delete and prune would take with their own objects, and
// whose manifest no reader of the command's upload reads. It reads no
// manifest: what decides is where things are and what they are named.
type nestedUploads struct {
	own   []string               // the command's own roots
	roots map[string]*nestedRoot // each nested root that holds one, by its key
}

// nestedRoot is what a nested upload root holds that marks it.
type nestedRoot struct {
	objects    []string // its manifest-named objects and chunks
	multiparts []string // the keys of the multipart uploads under it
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
// one of them, with more of key after it, that is no own root itself.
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
			if !ok || id == "" || after == "" {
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
// object directly in a nested root, or one under a shard- directory of it,
// marks that root.
func (n *nestedUploads) object(key string) {
	for _, r := range n.rootsOf(key) {
		if nestedUploadMarker(key[len(r):]) {
			n.root(r).objects = appendNew(n.root(r).objects, key)
		}
	}
}

// nestedUploadMarker reports whether rel, an object's key relative to an
// upload root, is one CargoShip writes there: a name directly in it that
// starts with "manifest.", as each manifest object's does, its backups' too,
// or a key under a shard- directory, as each chunk's is. It is the shape
// manifest's ownObjectShaped takes an upload's own object by. A direct
// upload's files are under files/, which marks nothing, so a tree uploaded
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
		n.root(r).multiparts = appendNew(n.root(r).multiparts, key)
	}
}

// root returns the nestedRoot at r, made when there is none.
func (n *nestedUploads) root(r string) *nestedRoot {
	if n.roots[r] == nil {
		n.roots[r] = &nestedRoot{}
	}
	return n.roots[r]
}

// appendNew is s with v appended, when s doesn't hold it already.
func appendNew(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}

// nestedSeen is what a command listed already of its own roots, for
// nestedUploads.look: the keys of the objects and multipart uploads it
// listed, and the roots it listed whole for each.
type nestedSeen struct {
	objects, objectRoots       []string
	multiparts, multipartRoots []string
}

// look takes in what seen lists, and lists, in bucket, each of n's own roots
// that one of objectKeys, the objects the command deletes, is in, for the
// objects under it, and each that one of those or of multipartKeys, the
// multipart uploads it aborts, is in, for the multipart uploads under it,
// unless seen lists the root, or one it is under, whole already. With
// again, the objects listed are instead those of each nested root one of
// objectKeys is in, the check just before the deletes: what stored its
// first manifest or chunk there meanwhile.
func (n *nestedUploads) look(ctx context.Context, client nestedListAPI, bucket string, objectKeys, multipartKeys []string,
	seen nestedSeen, again bool) error {
	for _, k := range seen.objects {
		n.object(k)
	}
	for _, k := range seen.multiparts {
		n.multipart(k)
	}
	in := func(keys []string, o string) bool {
		return slices.ContainsFunc(keys, func(k string) bool { return strings.HasPrefix(k, o) })
	}
	var objects, multiparts []string
	for _, o := range n.own {
		deletes := in(objectKeys, o)
		if deletes && !again && !underAnyRoot(o, seen.objectRoots) {
			objects = append(objects, o)
		}
		if (deletes || in(multipartKeys, o)) && !underAnyRoot(o, seen.multipartRoots) {
			multiparts = append(multiparts, o)
		}
	}
	if again {
		for _, k := range objectKeys {
			for _, r := range n.rootsOf(k) {
				if !underAnyRoot(r, objects) {
					objects = append(objects, r)
				}
			}
		}
	}
	listed, err := listObjectsUnder(ctx, client, bucket, objects)
	if err != nil {
		return err
	}
	for k := range listed {
		n.object(k)
	}
	for _, o := range multiparts {
		p := s3list.NewListMultipartUploadsPaginator(client, &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket),
			Prefix: aws.String(o)})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				return fmt.Errorf("list the multipart uploads under s3://%s/%s: %w", bucket, o, err)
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

// nestedTouch is a nested upload root that a command's keys touch.
type nestedTouch struct {
	root string
	nestedRoot
}

// nestedTouched is what of n a command's keys touch: each nested root one
// of them is in, or beside, under the prefix the upload there was stored
// under (nestedParent), where a direct upload before v0.31.0 stored its
// files; and how many of the keys do.
type nestedTouched struct {
	roots []nestedTouch
	keys  int
}

// touching returns what of n keys, what a command deletes or aborts, touch.
func (n *nestedUploads) touching(keys []string) nestedTouched {
	var t nestedTouched
	touches := map[string]bool{}
	for _, r := range slices.Sorted(maps.Keys(n.roots)) {
		p, in := nestedParent(r), false
		for _, k := range keys {
			if strings.HasPrefix(k, p) {
				in, touches[k] = true, true
			}
		}
		if in {
			t.roots = append(t.roots, nestedTouch{root: r, nestedRoot: *n.roots[r]})
		}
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
	for _, k := range t.multiparts {
		what = append(what, "a multipart upload at "+strings.TrimPrefix(k, t.root))
	}
	if len(what) > 3 {
		return strings.Join(what[:3], ", ") + fmt.Sprintf(" and %d more", len(what)-3)
	}
	return strings.Join(what, ", ")
}

// refusal is the error of a command that would delete, or abort, t's keys
// in bucket, nil when they touch no nested root: refusing says what it
// refuses and that it changed nothing. Each root is named, the first ten,
// with a way to check whether an upload is stored there. A manifest-named
// object, or a chunk, that named reports the command's own manifest names
// may be the file of a direct upload of a tree that holds uploads/<id>/
// itself, of owner ("upload X"), and the error says how to tell.
func (t nestedTouched) refusal(bucket, refusing, owner string, named func(string) bool) error {
	if len(t.roots) == 0 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d object(s) or multipart upload(s) it would delete or abort are in, or beside, %d upload "+
		"root(s) inside its own, uploads/<id>/ below it, that hold what CargoShip writes in an upload's root (a "+
		"manifest, a chunk or a multipart upload), so another upload may be stored there, and would go with them "+
		"(%s):", refusing, t.keys, len(t.roots), nestedUploadsIssue)
	t.list(&b, bucket, "\n  - ", "\n  ")
	var hints []string
	for _, r := range t.roots {
		if named == nil {
			break
		}
		if i := slices.IndexFunc(r.objects, named); i >= 0 {
			k := r.objects[i]
			hints = append(hints, fmt.Sprintf("\n  s3://%s/%s may be %s own file: its manifest names it, as it names "+
				"the files of a tree it uploaded that holds uploads/<id>/ itself. %s shows when it was written, with %s "+
				"other objects if it stored it, and CloudTrail's PutObject events say who wrote it.", bucket, k, owner,
				"aws s3api head-object --bucket "+shellarg.Quote(bucket)+" --key "+shellarg.Quote(k), owner))
		}
	}
	if len(hints) > 3 {
		hints = append(hints[:3], fmt.Sprintf("\n  ... and %d more such", len(hints)-3))
	}
	fmt.Fprintf(&b, "\nCheck each with cargoship list, which lists the upload stored there, if one is: cargoship list "+
		"s3://%s/%s.", bucket, strings.TrimSuffix(t.roots[0].root, "/"))
	b.WriteString(strings.Join(hints, ""))
	fmt.Fprintf(&b, "\nOnce you are sure no other upload is stored there, --%s deletes them as releases before "+
		"v0.56.0 did. An upload stored there keeps its budget entries open in a budget store other than this one, "+
		"such as another machine's; cargoship budget reconcile, run with that store, closes them.", allowNestedUploadsFlag)
	return errors.New(b.String())
}

// list writes each of t's roots in bucket, the first ten, each after item,
// with what it holds, and how many more after more.
func (t nestedTouched) list(b *strings.Builder, bucket, item, more string) {
	for i, r := range t.roots {
		if i == 10 {
			fmt.Fprintf(b, "%s... and %d more", more, len(t.roots)-10)
			break
		}
		fmt.Fprintf(b, "%ss3://%s/%s, which holds %s", item, bucket, r.root, r.holding())
	}
}

// printTaken says, before a command with --allow-nested-uploads deletes t's
// keys, at indent, that it takes them with what it removes.
func (t nestedTouched) printTaken(w io.Writer, bucket, indent string) {
	if len(t.roots) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%sNested uploads:   %d object(s) or multipart upload(s) in, or beside, %d upload root(s) inside "+
		"its own that hold what CargoShip writes in an upload's root; taken with it (--%s):", indent, t.keys,
		len(t.roots), allowNestedUploadsFlag)
	t.list(&b, bucket, "\n"+indent+"  - ", "\n"+indent+"  ")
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
		fmt.Fprintf(&b, "\n%s  - s3://%s/%s", indent, bucket, r.root)
	}
	fmt.Fprintf(&b, "\n%sThe budget entries of an upload stored there closed with what was deleted only in a budget store "+
		"here that records them at that location. One in another budget store, such as another machine's, or recorded "+
		"before v0.52.0, which records no location, stays open: cargoship budget reconcile, run with that store, "+
		"shows it, and cargoship budget reconcile PROJECT --apply closes it.", indent)
	_, _ = fmt.Fprintln(w, b.String())
}
