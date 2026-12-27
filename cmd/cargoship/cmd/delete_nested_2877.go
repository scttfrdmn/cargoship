package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// nestedUploads is what a delete keeps, of the objects under the upload's own
// roots, as another upload's: one stored inside them, at a prefix such as
// <p>/uploads/<A>/inner, whose root is <p>/uploads/<A>/inner/uploads/<B>/
// (#2877). Delete took every object under uploads/<A>/ for A's: its sweep of
// the objects A's manifest doesn't name (#1432), which takes everything there
// of an upload with no manifest and of one whose partial manifest can't be
// read, checked only the manifests directly under <p>/uploads/, so B's
// manifest, chunks and files went with A, and the delete exited 0.
//
// An upload root inside the upload's own is one of the roots of a key's
// uploads/ segments (manifest.UploadRootsOf) longer than an own root, that
// starts with it (manifest.InUploadRootBelow). It holds an upload's manifest
// when an object directly in it has a manifest object's name
// (manifest.IsManifestObjectName), the rule manifest.StoredUploads.Holding
// asks of a root. The delete has listed its own roots whole, so its listing
// holds every object of every root inside them, and they are judged from it,
// with no request more: Holding would LIST each again, one per directory
// named uploads, per spelling, of a direct upload's tree.
//
// Of those roots:
//   - an object the sweep would take in one, whether it holds a manifest or
//     not, is kept: in one that holds none, it may be an upload's that hasn't
//     saved its first manifest yet, or that saved it under another spelling
//     of its prefix, which no listing from the key finds, as a resume's sweep
//     keeps it (#2125 review B1′);
//   - an object the manifest names in one that holds a manifest is kept, as an
//     object in the root of another upload that holds its manifest is never
//     deleted (#2653): a manifest can name any key, and the upload's own
//     files in a directory named uploads, in one that holds none, are its;
//   - each manifest stored in one is read, and any object it names that the
//     delete would take is kept, as its data: a direct upload before v0.31.0
//     to <p>/uploads/<A>/inner stored its files at
//     <p>/uploads/<A>/inner/<path>, in no upload root inside A's.
//
// A manifest that can't be read refuses the delete, unless --allow-unreadable
// (refusal): what it names can't be told from the upload's own objects. The
// objects in its root are kept all the same. An object named like a manifest
// that the upload's manifest names, a file of its own such as a web app's
// manifest.json, or a plain manifest.json, alone in its root, that doesn't
// parse as one (notAManifest), refuses nothing, and names nothing; the
// objects in its root are kept. A read a context's end stopped
// (nestedReadFailed) is the delete's error. It is checked again just before
// deleting: the upload's roots are listed again (the #2918 review, round 1,
// finding 2), so a manifest stored inside them meanwhile is found, the
// manifests are read again, and what is in their roots, and what they name,
// is kept too.
//
// The #2918 review, round 2: a manifest delete couldn't parse, as a newer
// release's is, one whose gzip is damaged, and a partial one, was taken for
// no manifest, and so was one that records another upload's ID, as a copy
// does (finding 1, 2); an object a chunked upload's manifest names in a root
// that holds none was deleted (finding 3); and a stale multipart upload was
// left open in any such root, though the object there is deleted (finding 4,
// keepOpen).
type nestedUploads struct {
	// held maps each key kept in the root of an upload stored inside the
	// upload's own, whose manifest is stored there, to that root.
	held map[string]string
	// roots is every root holding an object named like a manifest that the
	// judgment found (heldNestedRoots), with a key kept in it or not.
	roots map[string]bool
	// read is the roots of held whose manifests were read: the others hold
	// an object named like one that can't be read as one.
	read map[string]bool
	// unheld maps each key kept in an upload root inside the upload's own
	// that holds no manifest to that root, the deepest.
	unheld map[string]string
	// named maps each other key kept to the uploads stored inside the
	// upload's roots whose manifests name it.
	named map[string][]string
	// unreadable is each root holding a manifest that couldn't be read, and
	// why, sorted by root.
	unreadable []nestedUnreadable
	// isNamed is the set of keys the upload's manifest names, and direct
	// whether it is a direct upload, whose own files, alone of its keys,
	// can be in an upload root inside its own.
	isNamed map[string]bool
	direct  bool
}

// nestedUnreadable is a root of an upload stored inside the one deleted
// whose manifest couldn't be read (judgeNested).
type nestedUnreadable struct {
	root string
	err  error
}

// judgeNested judges, for a delete whose upload's own roots are own, whose
// listing of them is listed, and whose manifest names the keys in names (every
// key the upload may have), and is a direct upload's when direct, which of
// candidates, the objects there it would delete, named or not, are another
// upload's (nestedUploads). It reads the manifest of each upload root inside
// own that listed shows holding one, final or partial. A read that fails
// otherwise than nestedUploads allows for is its error.
//
// The #2918 review, round 2, finding 3: an object the manifest names, in a
// root that holds no manifest, is the upload's only when it is a direct
// upload, whose files' keys hold the source tree's directories. A chunked
// upload's chunks are never there, so one it names there is kept, as an
// upload's that hasn't saved its first manifest yet may be.
func judgeNested(ctx context.Context, client *s3.Client, kmsClient *kms.Client, bucket string, own []string,
	listed existingSet, names, candidates []string, direct bool) (*nestedUploads, error) {
	inRoot := heldNestedRoots(own, listed)
	held := make(map[string]bool, len(inRoot))
	for r := range inRoot {
		held[r] = true
	}
	n := &nestedUploads{held: map[string]string{}, roots: held, read: map[string]bool{}, unheld: map[string]string{},
		named: map[string][]string{}, isNamed: map[string]bool{}, direct: direct}
	candidate := map[string]bool{}
	for _, k := range names {
		n.isNamed[k] = true
	}
	for _, k := range candidates {
		candidate[k] = true
		roots := nestedRootsOf(own, k)
		if len(roots) == 0 {
			continue
		}
		if i := slices.IndexFunc(roots, func(r string) bool { return held[r] }); i >= 0 {
			n.held[k] = roots[i]
			continue
		}
		if !n.isNamed[k] || !direct {
			n.unheld[k] = roots[0]
		}
	}
	for _, root := range slices.Sorted(maps.Keys(held)) {
		m, prefix, err := readNestedManifest(ctx, client, kmsClient, bucket, root)
		if err != nil {
			// A file of this upload's own named like a manifest, such as a
			// web app's manifest.json, in a directory named uploads, isn't
			// one, nor is a plain manifest.json that doesn't parse as one:
			// the objects in its root are kept, and it names nothing. The
			// #2918 review, round 1, finding 1: only JSON that records no
			// upload ID was, so a browser extension's manifest.json, whose
			// fields clash with a manifest's, refused the delete of an
			// upload with no manifest. Round 2, finding 1: but any other
			// failure to parse one, a newer release's, a damaged gzip, a
			// partial manifest's, refuses it, as a read refused does. Round
			// 3, finding 1: and so does any failure but a context's end,
			// which --allow-unreadable goes past.
			switch {
			case manifestObjectsNamed(root, inRoot[root], n.isNamed), notAManifest(inRoot[root], err):
			case nestedReadFailed(err):
				return nil, fmt.Errorf("unable to read the manifest stored in s3://%s/%s, an upload root inside this "+
					"upload's, to tell what it names (https://github.com/scttfrdmn/cargoship/issues/2877): %w", bucket, root, err)
			default:
				n.unreadable = append(n.unreadable, nestedUnreadable{root: root, err: err})
			}
			continue
		}
		n.read[root] = true
		namedKeysOf(m, prefix, func(k string) {
			_, inHeld := n.held[k]
			_, inUnheld := n.unheld[k]
			if candidate[k] && !inHeld && !inUnheld && !slices.Contains(n.named[k], m.UploadID) {
				n.named[k] = append(n.named[k], m.UploadID)
			}
		})
	}
	return n, nil
}

// heldNestedRoots returns the upload roots inside own that hold an object
// named like an upload's manifest directly in them, of those listed holds,
// each with the names of those objects, sorted: an upload's root
// (manifest.UploadRootsOf of the object's own key), longer than one of own
// and starting with it. The #2918 review, round 3, finding 4: those names
// are what a root that can't be read is judged by (manifestObjectsNamed,
// notAManifest), which scanned the whole listing again for each such root.
func heldNestedRoots(own []string, listed existingSet) map[string][]string {
	held, isRoot := map[string][]string{}, map[string]bool{}
	for k := range listed {
		i := strings.LastIndex(k, "/")
		if i < 0 {
			continue
		}
		dir, name := k[:i+1], k[i+1:]
		if !manifest.IsManifestObjectName(name) {
			continue
		}
		root, seen := isRoot[dir]
		if !seen { // the roots of every key in dir are dir's, as none's name is uploads
			root = insideOwn(own, dir) && slices.Contains(manifest.UploadRootsOf(k), dir)
			isRoot[dir] = root
		}
		if root {
			held[dir] = append(held[dir], name)
		}
	}
	for _, names := range held {
		slices.Sort(names)
	}
	return held
}

// nestedRootsOf returns the upload roots key may be in, in every spelling
// (manifest.UploadRootsOf), that are inside one of own, the deepest first.
func nestedRootsOf(own []string, key string) []string {
	var roots []string
	for _, r := range manifest.UploadRootsOf(key) {
		if insideOwn(own, r) {
			roots = append(roots, r)
		}
	}
	return roots
}

// insideOwn reports whether root is inside one of own, longer than it and
// starting with it (manifest.InUploadRootBelow).
func insideOwn(own []string, root string) bool {
	return slices.ContainsFunc(own, func(o string) bool { return len(root) > len(o) && strings.HasPrefix(root, o) })
}

// manifestObjectsNamed reports whether every object named like a manifest
// directly in root, names (heldNestedRoots), is one of named: a file of the
// upload deleted, which its manifest names.
func manifestObjectsNamed(root string, names []string, named map[string]bool) bool {
	return len(names) > 0 && !slices.ContainsFunc(names, func(name string) bool { return !named[root+name] })
}

// notAManifest reports whether err, the failure to read the manifest stored in
// a root (readNestedManifest), says only that what is there isn't one: the
// object named like a manifest directly in the root, names
// (heldNestedRoots), is a plain manifest.json alone, and err is a failure to
// parse it
// (manifestParseFailure), as a web app's or a browser extension's
// manifest.json is not JSON, or JSON of another shape. The #2918 review,
// round 2, finding 1: any other object named like a manifest, gzipped,
// partial, encrypted or a backup, and any other failure, a newer release's
// format (manifest.ErrNeedsNewerCargoship) among them, is a manifest delete
// can't read.
func notAManifest(names []string, err error) bool {
	return len(names) == 1 && names[0] == manifest.ManifestFileName && manifestParseFailure(err)
}

// manifestParseFailure reports whether err says the object read isn't JSON a
// manifest decodes from: it isn't JSON, or a field's type isn't a manifest's,
// or it records no upload ID, which no release writes.
func manifestParseFailure(err error) bool {
	var syntax *json.SyntaxError
	var typed *json.UnmarshalTypeError
	var mismatch *manifest.UploadIDMismatchError
	return errors.As(err, &syntax) || errors.As(err, &typed) || errors.As(err, &mismatch) && mismatch.Recorded == ""
}

// nestedReadFailed reports whether err, the failure to read the manifest
// stored in an upload root inside the upload's own (readNestedManifest), is
// the delete's error, which --allow-unreadable doesn't go past: a context's
// end, as the delete is stopped. Any other says a manifest is there that
// delete can't read, whatever it is: S3's, KMS's or the network's refusal of
// its read, a newer release's format, one that isn't gzip or JSON a manifest
// decodes from, or that a reader refuses otherwise (the #2918 review, round
// 3, finding 1: one this didn't list, as a manifest's field a reader refuses,
// was the delete's error, and the upload could never be deleted).
func nestedReadFailed(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// readNestedManifest reads the manifest stored in root, an upload root inside
// the upload's own, final or partial, at that root only, and returns it with
// the prefix it is read under. A root with no manifest a reader finds, though
// an object named like one is there, is an error, as is a manifest that
// records no upload ID.
//
// The #2918 review, round 2, finding 2: one that records another upload's ID,
// as a copy or a move of an upload does, was an error, which counted as no
// manifest, so what it names elsewhere under the upload's root was deleted.
// It is read re-rooted at the upload ID of its root now
// (manifest.DownloadOptions.AllowRelocated), as delete --allow-relocated
// reads one: the ID it records doesn't matter for what is kept. Round 3,
// finding 2: it was read by its prefix, which a read normalizes, so one in a
// root with a leading slash, or under the legacy "//uploads/", was read
// where the other spelling puts it first, and a manifest there read in its
// place; each is read at its own root now (manifest.DownloadManifestUnder,
// manifest.DownloadRootedPartialManifestUnder, which reads at any base).
func readNestedManifest(ctx context.Context, client *s3.Client, kmsClient *kms.Client, bucket string,
	root string) (*manifest.Manifest, string, error) {
	dir := strings.TrimSuffix(root, "/")
	id := dir[strings.LastIndex(dir, "/")+1:]
	base := strings.TrimSuffix(dir, id) // "<prefix>/uploads/", or "<prefix>//uploads/"
	prefix := strings.TrimSuffix(strings.TrimSuffix(base, "uploads/"), "/")
	m, _, err := manifest.DownloadManifestUnder(ctx, client, kmsClient, bucket, prefix, base, id, manifest.DownloadOptions{})
	// One that records no upload ID is no release's, and stays an error
	// (manifestParseFailure).
	if mismatch := (*manifest.UploadIDMismatchError)(nil); errors.As(err, &mismatch) && mismatch.Recorded != "" {
		m, _, err = manifest.DownloadManifestUnder(ctx, client, kmsClient, bucket, prefix, base, id,
			manifest.DownloadOptions{AllowRelocated: true})
	}
	if err == nil || !manifest.IsNotFound(err) {
		return m, prefix, err
	}
	m, err = manifest.DownloadRootedPartialManifestUnder(ctx, client, kmsClient, bucket, prefix, base, id)
	switch {
	case manifest.IsNotFound(err):
		return nil, "", fmt.Errorf("an object there is named like a manifest, but no manifest of upload %s is read there: %w",
			id, err)
	case err != nil:
		return nil, "", err
	case m.UploadID == "":
		return nil, "", &manifest.UploadIDMismatchError{Requested: id, Recorded: m.UploadID}
	}
	manifest.RelocateUploadID(m, id) // a partial manifest's copy, as the final one's (round 2, finding 2)
	return m, prefix, nil
}

// keeps reports whether n keeps key.
func (n *nestedUploads) keeps(key string) bool {
	if n == nil {
		return false
	}
	_, held := n.held[key]
	_, unheld := n.unheld[key]
	_, named := n.named[key]
	return held || unheld || named
}

// others returns whether a key under the upload's own roots, own, is another
// upload's as n judges it, for the budget store's record of the deletion,
// which leaves it out (deletionRecord.omitting): one n keeps, or one in a
// root inside own that holds an object named like a manifest, which an
// upload stored there may write while the delete runs (the #2943 review,
// round 1, finding 4, for delete).
func (n *nestedUploads) others(own []string) func(key string) bool {
	if n == nil {
		return nil
	}
	return func(key string) bool {
		return n.keeps(key) || slices.ContainsFunc(nestedRootsOf(own, key), func(r string) bool { return n.roots[r] })
	}
}

// leave returns keys without those n keeps.
func (n *nestedUploads) leave(keys []string) []string {
	return slices.DeleteFunc(slices.Clone(keys), n.keeps)
}

// keptKeys returns every key n keeps, sorted.
func (n *nestedUploads) keptKeys() []string {
	if n == nil {
		return nil
	}
	keys := slices.Concat(slices.Collect(maps.Keys(n.held)), slices.Collect(maps.Keys(n.unheld)),
		slices.Collect(maps.Keys(n.named)))
	slices.Sort(keys)
	return slices.Compact(keys)
}

// add adds to n what o keeps, as the re-check just before deleting finds it,
// for the upload's own roots, own. A key n kept in a root that held no
// manifest, which a root it is in holds now, is said kept in that one.
func (n *nestedUploads) add(o *nestedUploads, own []string) {
	if n.roots == nil {
		n.roots = map[string]bool{}
	}
	if n.isNamed == nil {
		n.isNamed = map[string]bool{}
	}
	maps.Copy(n.isNamed, o.isNamed)
	n.direct = n.direct && o.direct
	maps.Copy(n.held, o.held)
	maps.Copy(n.roots, o.roots)
	maps.Copy(n.read, o.read)
	for _, u := range o.unreadable { // the #2918 review, round 3, finding 3: as the re-check read it
		delete(n.read, u.root)
	}
	maps.Copy(n.unheld, o.unheld)
	for k := range n.unheld {
		roots := nestedRootsOf(own, k)
		if i := slices.IndexFunc(roots, func(r string) bool { return o.roots[r] }); i >= 0 {
			n.held[k] = roots[i]
			delete(n.unheld, k)
		}
	}
	for k, by := range o.named {
		_, inHeld := n.held[k]
		_, inUnheld := n.unheld[k]
		if inHeld || inUnheld {
			continue
		}
		for _, id := range by {
			if !slices.Contains(n.named[k], id) {
				n.named[k] = append(n.named[k], id)
			}
		}
	}
	n.unreadable = o.unreadable
}

// refusal returns why the delete of upload uploadID, in bucket, is refused
// over the manifests stored inside its roots that couldn't be read, or nil:
// with allowUnreadable it goes on, and keeps the objects in their roots.
func (n *nestedUploads) refusal(bucket, uploadID string, allowUnreadable bool) error {
	if n == nil || len(n.unreadable) == 0 || allowUnreadable {
		return nil
	}
	var each []string
	for _, u := range n.unreadable {
		each = append(each, fmt.Sprintf("s3://%s/%s: %v", bucket, u.root, u.err))
	}
	return fmt.Errorf("refusing to delete %s, so nothing was deleted: the manifest of an upload stored inside its root "+
		"can't be read, so what that manifest names under it can't be told from this upload's objects (%s). Fix the access "+
		"(s3:GetObject, or kms:Decrypt on its key) and retry, or delete with the cargoship that wrote it if it needs a "+
		"newer one, or re-run with --allow-unreadable to delete it anyway: the objects in those roots are kept, but not "+
		"what their manifests name elsewhere under this upload's "+
		"(https://github.com/scttfrdmn/cargoship/issues/2877)", uploadID, strings.Join(each, "; "))
}

// print names on w what n keeps, in bucket, by the root each is in, and the
// manifests there it couldn't read, which --allow-unreadable let it pass.
func (n *nestedUploads) print(w io.Writer, bucket string) {
	if n == nil {
		return
	}
	read, unread := map[string]string{}, map[string]string{}
	for k, r := range n.held {
		if n.read[r] {
			read[k] = r
		} else {
			unread[k] = r
		}
	}
	printNestedRoots(w, bucket, read, "in the root of an upload stored inside this one's, whose manifest is stored "+
		"there: they are that upload's, not this one's, and delete never deletes them")
	printNestedRoots(w, bucket, unread, "in an upload root inside this upload's that holds an object named like an "+
		"upload's manifest, which can't be read as one: they may be another upload's, so delete keeps them. If that "+
		"object is a file of this upload's, such as a web app's manifest.json, remove them by hand")
	printNestedRoots(w, bucket, n.unheld, "in an upload root inside this upload's that holds no manifest: they may be "+
		"an upload's stored there that hasn't saved its first manifest yet, or saved it under another spelling of its "+
		"prefix. Check who stored them, and remove them by hand if they are this upload's")
	if named := len(slices.DeleteFunc(slices.Collect(maps.Keys(n.unheld)), func(k string) bool { return !n.isNamed[k] })); named > 0 {
		_, _ = fmt.Fprintf(w, "   Of those:         this upload's manifest names %d, though only a direct upload's files are "+
			"stored in such a root, and this upload is not one (#2918)\n", named)
	}
	if len(n.named) > 0 {
		var ids []string
		for _, by := range n.named {
			for _, id := range by {
				if !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
		slices.Sort(ids)
		_, _ = fmt.Fprintf(w, "   Not deleted:      %d object(s) that the manifest of an upload stored inside this one's "+
			"root names (%s): they are its data (#2877)\n", len(n.named), strings.Join(ids, ", "))
		listObjectURLs(w, bucket, slices.Sorted(maps.Keys(n.named)))
	}
	for _, u := range n.unreadable {
		_, _ = fmt.Fprintf(w, "   Not read:         the manifest in s3://%s/%s can't be read (%v); --allow-unreadable is "+
			"set, so the objects in that root are kept, but not what it names elsewhere under this upload's\n",
			bucket, u.root, u.err)
	}
}

// printNestedRoots names on w the keys of in, in bucket, by the root each maps
// to, and why they are kept.
func printNestedRoots(w io.Writer, bucket string, in map[string]string, why string) {
	if len(in) == 0 {
		return
	}
	count := map[string]int{}
	for _, r := range in {
		count[r]++
	}
	roots := slices.Sorted(maps.Keys(count))
	_, _ = fmt.Fprintf(w, "   Not deleted:      %d object(s) %s (#2877):\n", len(in), why)
	for i, r := range roots {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more such roots\n", len(roots)-10)
			break
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s (%d object(s))\n", bucket, r, count[r])
	}
}

// keepOpen takes out of open's stale multipart uploads, and returns, those n
// keeps open in an upload root inside own, the upload's own roots (#2877):
// one there may be the run of an upload stored inside this one's, and delete
// aborted it. It keeps one by the rule n keeps an object there by: one in a
// root that holds an object named like a manifest, which the re-check just
// before deleting finds too (add), and any other but at a key the manifest of
// a direct upload names. The #2918 review, round 2, finding 4: it kept every
// one in such a root, so the interrupted run of a direct upload's own file in
// a directory named uploads was never aborted, the manifest went, and S3
// billed its parts. One still receiving parts refuses the delete, as any does
// (openUploads.refusal).
func (n *nestedUploads) keepOpen(open *openUploads, own []string) (kept []types.MultipartUpload) {
	if open == nil {
		return nil
	}
	var stale []types.MultipartUpload
	for _, u := range open.stale {
		if n.keepsOpen(own, aws.ToString(u.Key)) {
			kept = append(kept, u)
			continue
		}
		stale = append(stale, u)
	}
	open.stale = stale
	return kept
}

// keepsOpen reports whether n keeps open a stale multipart upload at key
// (keepOpen), for the upload's own roots, own.
func (n *nestedUploads) keepsOpen(own []string, key string) bool {
	roots := nestedRootsOf(own, key)
	if len(roots) == 0 {
		return false
	}
	if n == nil {
		return true
	}
	return slices.ContainsFunc(roots, func(r string) bool { return n.roots[r] }) || !n.direct || !n.isNamed[key]
}

// printKeptNestedOpen names on w kept, the stale multipart uploads in an
// upload root inside the upload's own roots, own, that a delete leaves open
// (keepOpen), each with the command that aborts it, as their parts stay
// billed until one does (the #2918 review, round 2, finding 4).
func printKeptNestedOpen(w io.Writer, bucket string, own []string, kept []types.MultipartUpload) {
	if len(kept) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "   Not aborted:      %d multipart upload(s) in an upload root inside this upload's, which may be "+
		"the run of an upload stored there (#2877). Their parts stay billed until they are aborted: if one is this "+
		"upload's, abort it with the command below it\n", len(kept))
	for i, u := range kept {
		key := aws.ToString(u.Key)
		if i == 10 {
			root := ""
			if j := slices.IndexFunc(own, func(o string) bool { return strings.HasPrefix(key, o) }); j >= 0 {
				root = own[j]
			}
			_, _ = fmt.Fprintf(w, "     ... and %d more; list them with: aws s3api list-multipart-uploads --bucket %s --prefix %s\n",
				len(kept)-10, shellarg.Quote(bucket), shellarg.Quote(root))
			break
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s\n       aws s3api abort-multipart-upload --bucket %s --key %s --upload-id %s\n",
			bucket, key, shellarg.Quote(bucket), shellarg.Quote(key), shellarg.Quote(aws.ToString(u.UploadId)))
	}
}
