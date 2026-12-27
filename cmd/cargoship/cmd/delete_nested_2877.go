package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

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
// A manifest whose read S3, KMS or the network refuses refuses the delete,
// unless --allow-unreadable (refusal): what it names can't be told from the
// upload's own objects. The objects in its root are kept all the same. An
// object named like a manifest that the upload's manifest names, a file of
// its own such as a web app's manifest.json, or a plaintext one no reader
// takes for a manifest (notAManifest), refuses nothing, and names nothing;
// the objects in its root are kept. It is checked again just before
// deleting: the upload's roots are listed again (the #2918 review, round 1,
// finding 2), so a manifest stored inside them meanwhile is found, the
// manifests are read again, and what is in their roots, and what they name,
// is kept too.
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
}

// nestedUnreadable is a root of an upload stored inside the one deleted
// whose manifest couldn't be read (judgeNested).
type nestedUnreadable struct {
	root string
	err  error
}

// judgeNested judges, for a delete whose upload's own roots are own, whose
// listing of them is listed, and whose manifest names the keys in names (every
// key the upload may have), which of candidates, the objects there it would
// delete, named or not, are another upload's (nestedUploads). It reads the
// manifest of each upload root inside own that listed shows holding one,
// final or partial.
func judgeNested(ctx context.Context, client *s3.Client, kmsClient *kms.Client, bucket string, own []string,
	listed existingSet, names, candidates []string) *nestedUploads {
	held := heldNestedRoots(own, listed)
	n := &nestedUploads{held: map[string]string{}, roots: held, read: map[string]bool{}, unheld: map[string]string{},
		named: map[string][]string{}}
	isNamed, candidate := map[string]bool{}, map[string]bool{}
	for _, k := range names {
		isNamed[k] = true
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
		if !isNamed[k] {
			n.unheld[k] = roots[0]
		}
	}
	for _, root := range slices.Sorted(maps.Keys(held)) {
		m, prefix, err := readNestedManifest(ctx, client, kmsClient, bucket, own, root)
		if err != nil {
			// A file of this upload's own named like a manifest, such as a
			// web app's manifest.json, in a directory named uploads, isn't
			// one, nor is a plaintext object no reader takes for one: the
			// objects in its root are kept, and it names nothing. The #2918
			// review, round 1, finding 1: only JSON that records no upload
			// ID was, so a browser extension's manifest.json, whose fields
			// clash with a manifest's, refused the delete of an upload with
			// no manifest. Only a read S3, KMS or the network refused
			// refuses it now.
			if !manifestObjectsNamed(root, listed, isNamed) && !notAManifest(root, listed, err) {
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
	return n
}

// heldNestedRoots returns, as a set, the upload roots inside own that hold an
// object named like an upload's manifest directly in them, of those listed
// holds: an upload's root (manifest.UploadRootsOf of the object's own key),
// longer than one of own and starting with it.
func heldNestedRoots(own []string, listed existingSet) map[string]bool {
	held := map[string]bool{}
	for k := range listed {
		i := strings.LastIndex(k, "/")
		if i < 0 {
			continue
		}
		dir, name := k[:i+1], k[i+1:]
		if !manifest.IsManifestObjectName(name) || held[dir] || !insideOwn(own, dir) {
			continue
		}
		if slices.Contains(manifest.UploadRootsOf(k), dir) {
			held[dir] = true
		}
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
// directly in root, of those listed holds, is one of named: a file of the
// upload deleted, which its manifest names.
func manifestObjectsNamed(root string, listed existingSet, named map[string]bool) bool {
	found := false
	for k := range listed {
		name, ok := strings.CutPrefix(k, root)
		if !ok || strings.Contains(name, "/") || !manifest.IsManifestObjectName(name) {
			continue
		}
		if !named[k] {
			return false
		}
		found = true
	}
	return found
}

// notAManifest reports whether err, the failure to read the manifest stored in
// root (readNestedManifest), says only that what is there isn't one: every
// object named like a manifest directly in root, of those listed holds, has a
// plaintext manifest's name, with no "encrypted" among its dot-separated
// parts, and err is no refusal of its read (readRefused). Such an object is
// not JSON, or JSON of another shape, or a format no release writes, as a web
// app's or a browser extension's manifest.json is, or a name no reader reads.
func notAManifest(root string, listed existingSet, err error) bool {
	for k := range listed {
		name, ok := strings.CutPrefix(k, root)
		if ok && !strings.Contains(name, "/") && manifest.IsManifestObjectName(name) &&
			slices.Contains(strings.Split(name, "."), "encrypted") {
			return false
		}
	}
	return !readRefused(err)
}

// readRefused reports whether err is a failure to get an object's bytes, not
// to take them for a manifest: an answer of S3 or KMS (smithy.APIError) but
// that the object isn't there, a refused read where a release before v0.44.0
// stored a manifest (manifest.RootedReadRefusedError), an SDK operation's
// failure, the network's, a body cut short, a context's end, or the read of an
// encrypted manifest (manifest.ErrEncryptedManifest).
func readRefused(err error) bool {
	var refused *manifest.RootedReadRefusedError
	if errors.As(err, &refused) {
		return true
	}
	if manifest.IsNotFound(err) {
		return false
	}
	var api smithy.APIError
	var op *smithy.OperationError
	var netErr net.Error
	return errors.As(err, &api) || errors.As(err, &op) || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, manifest.ErrEncryptedManifest)
}

// readNestedManifest reads the manifest stored in root, an upload root inside
// own, final or partial, and returns it with the prefix it is read under. A
// root with no manifest a reader finds, though an object named like one is
// there, is an error, as is a manifest that records another upload, or one
// read from outside own: under a root with a leading slash, a reader looks
// first where the prefix with no slash puts it.
func readNestedManifest(ctx context.Context, client *s3.Client, kmsClient *kms.Client, bucket string, own []string,
	root string) (*manifest.Manifest, string, error) {
	dir := strings.TrimSuffix(root, "/")
	id := dir[strings.LastIndex(dir, "/")+1:]
	base := strings.TrimSuffix(dir, id) // "<prefix>/uploads/", or "<prefix>//uploads/"
	prefix := strings.TrimSuffix(strings.TrimSuffix(base, "uploads/"), "/")
	rooted := strings.HasPrefix(root, "/")
	m, src, err := manifest.DownloadFromS3WithOptions(ctx, client, kmsClient, bucket, prefix, id,
		manifest.DownloadOptions{RootedLocation: rooted})
	if err == nil && !slices.ContainsFunc(own, func(o string) bool { return strings.HasPrefix(src.Key, o) }) {
		return nil, "", fmt.Errorf("the manifest read for it, s3://%s/%s, is outside this upload's root", bucket, src.Key)
	}
	if err == nil || !manifest.IsNotFound(err) {
		return m, prefix, err
	}
	if rooted {
		m, err = manifest.DownloadRootedPartialManifestUnder(ctx, client, kmsClient, bucket, prefix, base, id)
	} else {
		m, err = manifest.DownloadPartialManifestFromS3WithDecryption(ctx, client, kmsClient, bucket, prefix, id)
	}
	switch {
	case manifest.IsNotFound(err):
		return nil, "", fmt.Errorf("an object there is named like a manifest, but no manifest of upload %s is read there: %w",
			id, err)
	case err != nil:
		return nil, "", err
	case m.UploadID != id:
		return nil, "", &manifest.UploadIDMismatchError{Requested: id, Recorded: m.UploadID}
	}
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
	maps.Copy(n.held, o.held)
	maps.Copy(n.roots, o.roots)
	maps.Copy(n.read, o.read)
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
		"(s3:GetObject, or kms:Decrypt on its key) and retry, or re-run with --allow-unreadable to delete it anyway: the "+
		"objects in those roots are kept, but not what their manifests name elsewhere under this upload's "+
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

// keepNestedOpen takes out of open's stale multipart uploads, and returns,
// those in an upload root inside own, the upload's own roots (#2877): one
// there may be the run of an upload stored inside this one's, and delete
// aborted it. Whether that root holds a manifest doesn't matter, as an
// object the sweep would take there is kept either way (nestedUploads). One
// still receiving parts refuses the delete, as any does
// (openUploads.refusal).
func keepNestedOpen(open *openUploads, own []string) (kept []types.MultipartUpload) {
	if open == nil {
		return nil
	}
	var stale []types.MultipartUpload
	for _, u := range open.stale {
		if len(nestedRootsOf(own, aws.ToString(u.Key))) > 0 {
			kept = append(kept, u)
			continue
		}
		stale = append(stale, u)
	}
	open.stale = stale
	return kept
}

// printKeptNestedOpen names on w kept, the stale multipart uploads in an
// upload root inside the upload's own roots, own, that a delete leaves open
// (keepNestedOpen), by that root.
func printKeptNestedOpen(w io.Writer, bucket string, own []string, kept []types.MultipartUpload) {
	if len(kept) == 0 {
		return
	}
	count := map[string]int{}
	for _, u := range kept {
		count[nestedRootsOf(own, aws.ToString(u.Key))[0]]++
	}
	_, _ = fmt.Fprintf(w, "   Not aborted:      %d multipart upload(s) in an upload root inside this upload's, which may be "+
		"the run of an upload stored there; S3 bills their parts until they are aborted (#2877):\n", len(kept))
	for i, r := range slices.Sorted(maps.Keys(count)) {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more such roots\n", len(count)-10)
			break
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s (%d)\n", bucket, r, count[r])
	}
}
