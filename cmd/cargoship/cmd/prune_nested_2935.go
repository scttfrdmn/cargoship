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

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunedNested is what a prune keeps, of the objects the pruned versions'
// manifests name in those versions' own roots, as another upload's: one
// stored inside a pruned version's root, at a prefix such as
// <p>/uploads/<v1>/inner, whose root is <p>/uploads/<v1>/inner/uploads/<B>/
// (#2935). Prune judged only the objects outside the pruned versions' roots
// (prunedOutside, #2662), so a version whose manifest names a key in such a
// root, planted or altered with s3:PutObject alone, had prune delete it: B's
// manifest, chunks or files, or the data a dataset stored there reads in an
// ancestor's root once a prune of it compacted its version.
//
// An upload root inside a pruned version's root is one of the roots of a
// key's uploads/ segments (manifest.UploadRootsOf), longer than the
// version's root and starting with it (manifest.InUploadRootBelow). It holds
// an upload's manifest when an object directly in it has a manifest object's
// name (manifest.IsManifestObjectName), the rule manifest.StoredUploads
// asks of a root. When a key the prune would delete is in such a root, the
// pruned versions' roots are listed whole, one LIST per 1,000 of their
// objects, and judged from that listing, as delete judges an upload's own
// (#2877): a LIST of each root's manifest objects, as Holding makes, finds no
// manifest stored in another root, as a compacted version's is beside its
// ancestors'. Otherwise, as for a genuine chunked version, it makes no
// request. Of the keys it would delete there:
//   - one in such a root that holds a manifest is kept, whichever manifest
//     names it;
//   - each manifest stored in such a root is read, final or partial, and any
//     key it names is kept, as its data.
//
// One in such a root that holds no manifest is the version's, as a direct
// upload's file in a source directory named uploads is, and is deleted, as
// before, when only direct versions name it. One a chunked version names
// there is kept (unheld): a chunked version's chunks are never in such a
// root, so it may be the chunk of an upload stored there that hasn't saved
// its first manifest yet (the #2918 review, round 2, finding 3, for prune). A
// manifest that can't be read refuses the prune (refusal), whether S3, KMS
// or the network refuses its read, a newer release wrote it, or it doesn't
// parse, and no flag goes past it, as prune is refused over any manifest
// under the prefix it can't read (#919). A plain manifest.json alone in its
// root that doesn't parse as one (prunedNotAManifest), such as a web app's,
// refuses nothing and names nothing; the objects in its root are kept. A
// manifest there that records another upload's ID, as a copy's does, is read
// re-rooted at its root's, and each is read at its own root
// (readPrunedNestedManifest). Round 2, findings 1 and 2: a manifest prune
// couldn't parse, and one a copy recorded another ID in, were taken for no
// manifest, and what they name deleted. The #2943 review, round 1, finding
// 1: so was one whose every object named like a manifest a pruned version
// names, which a plant of it may: it refuses as any other now.
//
// This is, for prune, what nestedUploads is for delete (#2918), copied under
// names of its own while both are open: fold the two once both have landed.
// Prune aborts no multipart upload, so delete's rule for those (keepOpen) has
// no copy here.
type prunedNested struct {
	// held maps each key kept in the root of an upload stored inside a pruned
	// version's own, whose manifest is stored there, to that root.
	held map[string]string
	// read is the roots of held whose manifests were read: the others hold
	// an object named like one that isn't one.
	read map[string]bool
	// unheld maps each key kept in an upload root inside a pruned version's
	// own that holds no manifest, which a chunked version names, to that
	// root, the deepest.
	unheld map[string]string
	// named maps each other key kept to the uploads stored inside the pruned
	// versions' roots whose manifests name it.
	named map[string][]string
	// stored is the keys kept that the listing holds, which are said.
	stored map[string]bool
	// unreadable is each root holding a manifest whose read was refused, and
	// why, sorted by root.
	unreadable []prunedNestedUnreadable
}

// prunedNestedUnreadable is a root of an upload stored inside a pruned
// version's root whose manifest couldn't be read (judgePrunedNested).
type prunedNestedUnreadable struct {
	root string
	err  error
}

// judgePrunedNested judges which of the objects a prune of plan, read under
// prefix in bucket, would delete in the pruned versions' own roots
// (pruneDeletionKeys, but their manifests) are another upload's
// (prunedNested). It returns nil, with no request made, when none of them is
// in an upload root inside those roots; an error when their listing fails.
func judgePrunedNested(ctx context.Context, client *s3.Client, kmsClient *kms.Client, bucket, prefix string,
	plan *manifest.PrunePlan) (*prunedNested, error) {
	own := prunedOwnRoots(prefix, plan)
	manifests := map[string]bool{}
	for _, k := range prunedManifestKeys(prefix, plan) {
		manifests[k] = true
	}
	var candidates []string
	nested := false
	for _, k := range pruneDeletionKeys(prefix, plan) {
		if manifests[k] || len(underRoots([]string{k}, own)) == 0 {
			continue
		}
		candidates = append(candidates, k)
		nested = nested || len(prunedNestedRootsOf(own, k)) > 0
	}
	if !nested {
		return nil, nil
	}
	byChunked := prunedChunkedKeys(prefix, plan) // the #2943 review, round 1, finding 3
	objects, err := listObjectsUnder(ctx, client, bucket, own)
	if err != nil {
		return nil, err
	}
	listed := make(map[string]bool, len(objects))
	for k := range objects {
		listed[k] = true
	}
	held := prunedHeldNestedRoots(own, listed)
	n := &prunedNested{held: map[string]string{}, read: map[string]bool{}, unheld: map[string]string{},
		named: map[string][]string{}, stored: map[string]bool{}}
	candidate := map[string]bool{}
	for _, k := range candidates {
		candidate[k] = true
		roots := prunedNestedRootsOf(own, k)
		if len(roots) == 0 {
			continue
		}
		if i := slices.IndexFunc(roots, func(r string) bool { _, ok := held[r]; return ok }); i >= 0 {
			n.held[k] = roots[i]
			continue
		}
		if byChunked[k] { // round 2, finding 3
			n.unheld[k] = roots[0]
		}
	}
	for _, root := range slices.Sorted(maps.Keys(held)) {
		m, readPrefix, err := readPrunedNestedManifest(ctx, client, kmsClient, bucket, root)
		if err != nil {
			// Round 2, finding 1: any failure but a plain manifest.json's
			// that doesn't parse refuses the prune; no flag goes past it,
			// so a failure delete would stop on (nestedReadFailed) refuses
			// it too. The #2943 review, round 1, finding 1: whoever names
			// the objects there, as a plant of a pruned version may.
			if !prunedNotAManifest(held[root], err) {
				n.unreadable = append(n.unreadable, prunedNestedUnreadable{root: root, err: err})
			}
			continue
		}
		n.read[root] = true
		namedKeysOf(m, readPrefix, func(k string) {
			_, inHeld := n.held[k]
			_, inUnheld := n.unheld[k]
			if candidate[k] && !inHeld && !inUnheld && !slices.Contains(n.named[k], m.UploadID) {
				n.named[k] = append(n.named[k], m.UploadID)
			}
		})
	}
	for _, k := range n.keptKeys() {
		if listed[k] {
			n.stored[k] = true
		}
	}
	return n, nil
}

// prunedOwnRoots returns the roots of the versions a prune of plan, read
// under prefix, removes (uploadRoots).
func prunedOwnRoots(prefix string, plan *manifest.PrunePlan) []string {
	var own []string
	for _, m := range plan.Prune {
		own = append(own, uploadRoots(prefix, m.UploadID)...)
	}
	return own
}

// prunedChunkedKeys returns, as a set, the keys a prune of plan, read under
// prefix, deletes for a version that isn't a direct upload: those
// pruneDeletionKeys returns for a prune of that version alone. The #2943
// review, round 1, finding 3: they were the keys its manifest names
// (namedKeysOf), which needn't be the set pruneDeletionKeys builds, with its
// legacy twins (prunedLegacyTwin) and prior keys (PrunablePriorKeys).
func prunedChunkedKeys(prefix string, plan *manifest.PrunePlan) map[string]bool {
	out := map[string]bool{}
	for _, m := range plan.Prune {
		if m.IsDirectUpload() {
			continue
		}
		one := *plan
		one.Prune = []*manifest.Manifest{m}
		for _, k := range pruneDeletionKeys(prefix, &one) {
			out[k] = true
		}
	}
	return out
}

// prunedHeldNestedRoots returns the upload roots inside own that hold an
// object named like an upload's manifest directly in them, of those listed
// holds, each with the names of those objects, sorted: an upload's root
// (manifest.UploadRootsOf of the object's own key), longer than one of own
// and starting with it. The #2918 review, round 3, finding 4, for prune:
// those names are what a root that can't be read is judged by
// (prunedNotAManifest), which scanned the whole listing again for each such
// root. It is delete's heldNestedRoots, copied.
func prunedHeldNestedRoots(own []string, listed map[string]bool) map[string][]string {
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
			root = prunedInsideOwn(own, dir) && slices.Contains(manifest.UploadRootsOf(k), dir)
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

// prunedNestedRootsOf returns the upload roots key may be in, in every
// spelling (manifest.UploadRootsOf), that are inside one of own, the deepest
// first.
func prunedNestedRootsOf(own []string, key string) []string {
	var roots []string
	for _, r := range manifest.UploadRootsOf(key) {
		if prunedInsideOwn(own, r) {
			roots = append(roots, r)
		}
	}
	return roots
}

// prunedInsideOwn reports whether root is inside one of own, longer than it
// and starting with it (manifest.InUploadRootBelow).
func prunedInsideOwn(own []string, root string) bool {
	return slices.ContainsFunc(own, func(o string) bool { return len(root) > len(o) && strings.HasPrefix(root, o) })
}

// prunedNotAManifest reports whether err, the failure to read the manifest
// stored in a root (readPrunedNestedManifest), says only that what is there
// isn't one: the object named like a manifest directly in the root, names
// (prunedHeldNestedRoots), is a plain manifest.json alone, and err is a
// failure to parse it (prunedManifestParseFailure), as a web app's or a
// browser extension's manifest.json is not JSON, or JSON of another shape.
// The #2918 review, round 2, finding 1: any other object named like a
// manifest, gzipped, partial, encrypted or a backup, and any other failure, a
// newer release's format (manifest.ErrNeedsNewerCargoship) among them, is a
// manifest prune can't read, whatever names it (the #2943 review, round 1,
// finding 1). It is delete's notAManifest, copied.
func prunedNotAManifest(names []string, err error) bool {
	return len(names) == 1 && names[0] == manifest.ManifestFileName && prunedManifestParseFailure(err)
}

// prunedManifestParseFailure reports whether err says the object read isn't
// JSON a manifest decodes from: it isn't JSON, or a field's type isn't a
// manifest's, or it records no upload ID, which no release writes. It is
// delete's manifestParseFailure, copied.
func prunedManifestParseFailure(err error) bool {
	var syntax *json.SyntaxError
	var typed *json.UnmarshalTypeError
	var mismatch *manifest.UploadIDMismatchError
	return errors.As(err, &syntax) || errors.As(err, &typed) || errors.As(err, &mismatch) && mismatch.Recorded == ""
}

// readPrunedNestedManifest reads the manifest stored in root, an upload root
// inside a pruned version's, final or partial, at that root only, and returns
// it with the prefix it is read under. A root with no manifest a reader
// finds, though an object named like one is there, is an error, as is a
// manifest that records no upload ID. One that records another upload's ID,
// as a copy or a move of an upload does, is read re-rooted at its root's
// (manifest.DownloadOptions.AllowRelocated): the #2918 review, round 2,
// finding 2, for prune. The #2918 review, round 3, finding 2, and the #2943
// review, round 1, finding 2: it was read by its prefix, which a read
// normalizes, so one in a root with a leading slash, or under the legacy
// "//uploads/", was read where the other spelling puts it first, and a
// partial manifest was read with no check that it was inside the pruned
// versions' roots; each is read at its own root now
// (manifest.DownloadManifestUnder, manifest.DownloadRootedPartialManifestUnder,
// which reads at any base). It is delete's readNestedManifest, copied.
func readPrunedNestedManifest(ctx context.Context, client *s3.Client, kmsClient *kms.Client, bucket string,
	root string) (*manifest.Manifest, string, error) {
	dir := strings.TrimSuffix(root, "/")
	id := dir[strings.LastIndex(dir, "/")+1:]
	base := strings.TrimSuffix(dir, id) // "<prefix>/uploads/", or "<prefix>//uploads/"
	prefix := strings.TrimSuffix(strings.TrimSuffix(base, "uploads/"), "/")
	m, _, err := manifest.DownloadManifestUnder(ctx, client, kmsClient, bucket, prefix, base, id, manifest.DownloadOptions{})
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
	manifest.RelocateUploadID(m, id) // a partial manifest's copy, as the final one's
	return m, prefix, nil
}

// keeps reports whether n keeps key.
func (n *prunedNested) keeps(key string) bool {
	if n == nil {
		return false
	}
	_, held := n.held[key]
	_, unheld := n.unheld[key]
	_, named := n.named[key]
	return held || unheld || named
}

// prunedNestedOthers returns whether a key the budget store's record of a
// prune lists, rec, is another upload's, for the record to leave it out
// (deletionRecord.omitting): one judged keeps, at the plan or just before the
// deletes, or one in an upload root inside the roots of the versions a prune
// of plan, read under prefix, removes that holds an object named like a
// manifest, by the record's listing before the deletion. The #2943 review,
// round 1, finding 4: such an object, listed with the version's root, was
// what the prune left of that version, whose entry stayed open on another
// upload's bytes. It is nil, leaving none out, for a nil rec.
func prunedNestedOthers(rec *deletionRecord, prefix string, plan *manifest.PrunePlan,
	judged ...*prunedNested) func(key string) bool {
	if rec == nil {
		return nil
	}
	own := prunedOwnRoots(prefix, plan)
	listed := make(map[string]bool, len(rec.before))
	for k := range rec.before {
		listed[k] = true
	}
	held := prunedHeldNestedRoots(own, listed)
	return func(key string) bool {
		if slices.ContainsFunc(judged, func(n *prunedNested) bool { return n.keeps(key) }) {
			return true
		}
		return slices.ContainsFunc(prunedNestedRootsOf(own, key), func(r string) bool { _, ok := held[r]; return ok })
	}
}

// leave returns keys without those n keeps.
func (n *prunedNested) leave(keys []string) []string {
	if n == nil {
		return keys
	}
	return slices.DeleteFunc(slices.Clone(keys), n.keeps)
}

// keptKeys returns every key n keeps, sorted.
func (n *prunedNested) keptKeys() []string {
	if n == nil {
		return nil
	}
	keys := slices.Concat(slices.Collect(maps.Keys(n.held)), slices.Collect(maps.Keys(n.unheld)),
		slices.Collect(maps.Keys(n.named)))
	slices.Sort(keys)
	return slices.Compact(keys)
}

// since returns n without what before kept, which the plan has said, for
// the check just before the deletes: what it keeps there is out of the keys
// the prune deletes already.
func (n *prunedNested) since(before *prunedNested) *prunedNested {
	if n == nil || before == nil {
		return n
	}
	out := &prunedNested{held: map[string]string{}, read: n.read, unheld: map[string]string{}, named: map[string][]string{},
		stored: n.stored, unreadable: n.unreadable}
	for k, r := range n.held {
		if !before.keeps(k) {
			out.held[k] = r
		}
	}
	for k, r := range n.unheld {
		if !before.keeps(k) {
			out.unheld[k] = r
		}
	}
	for k, by := range n.named {
		if !before.keeps(k) {
			out.named[k] = by
		}
	}
	return out
}

// refusal returns why the prune of dataset datasetID, in bucket, is refused
// over the manifests stored inside the pruned versions' roots whose reads
// were refused, or nil. changed says what the prune changed so far.
func (n *prunedNested) refusal(bucket, datasetID, changed string) error {
	if n == nil || len(n.unreadable) == 0 {
		return nil
	}
	var each []string
	for _, u := range n.unreadable {
		each = append(each, fmt.Sprintf("s3://%s/%s: %v", bucket, u.root, u.err))
	}
	return fmt.Errorf("refusing to prune dataset %s, so %s: the manifest of an upload stored inside the root of a version "+
		"it removes can't be read, so what that manifest names there can't be told from the version's own objects (%s). "+
		"Prune deletes no object in such an upload's root, nor any its manifest names "+
		"(https://github.com/scttfrdmn/cargoship/issues/2935). Fix the access (s3:GetObject, or kms:Decrypt on its key) "+
		"and retry, or prune with the cargoship that wrote it if it needs a newer one; no flag goes past this. Check who "+
		"stored that upload there before you change anything",
		datasetID, changed, strings.Join(each, "; "))
}

// storedKept returns the keys n keeps that S3 stores, by the listing, sorted.
func (n *prunedNested) storedKept() []string {
	if n == nil {
		return nil
	}
	return slices.DeleteFunc(n.keptKeys(), func(k string) bool { return !n.stored[k] })
}

// print names on w what n keeps that S3 stores, in bucket, by the root each
// is in; since is "" at the plan, and says why they are said again just
// before the deletes.
func (n *prunedNested) print(w io.Writer, bucket, since string) {
	if n == nil {
		return
	}
	read, unread := map[string]string{}, map[string]string{}
	for k, r := range n.held {
		switch {
		case !n.stored[k]:
		case n.read[r]:
			read[k] = r
		default:
			unread[k] = r
		}
	}
	printPrunedNestedRoots(w, bucket, since, read, "in the root of an upload stored inside a pruned version's root, "+
		"whose manifest is stored there: they are that upload's, which prune never deletes, flag or not. A version that "+
		"names another upload's objects may have been planted by anyone who may write under the prefix: check who wrote "+
		"the versions that name one")
	printPrunedNestedRoots(w, bucket, since, unread, "in an upload root inside a pruned version's root that holds an "+
		"object named like an upload's manifest, which isn't one: they may be another upload's, so prune keeps them. If "+
		"that object is a file of the version's, such as a web app's manifest.json, remove them by hand once you have "+
		"checked that no upload is stored there")
	unheld := map[string]string{}
	for k, r := range n.unheld {
		if n.stored[k] {
			unheld[k] = r
		}
	}
	printPrunedNestedRoots(w, bucket, since, unheld, "in an upload root inside a pruned version's root that holds no "+
		"manifest, though a version that isn't a direct upload names them, and only a direct upload's files are stored "+
		"in such a root: they may be an upload's stored there that hasn't saved its first manifest yet, so prune keeps "+
		"them. Check who stored them, and remove them by hand if they are the version's")
	var named, ids []string
	for k, by := range n.named {
		if !n.stored[k] {
			continue
		}
		named = append(named, k)
		for _, id := range by {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	if len(named) == 0 {
		return
	}
	slices.Sort(named)
	slices.Sort(ids)
	_, _ = fmt.Fprintf(w, "  Not deleted%s: %d object(s) the pruned versions' manifests name that the manifest of an "+
		"upload stored inside a pruned version's root names (%s): they are its data, which prune never deletes, flag or "+
		"not (#2935):\n", since, len(named), strings.Join(ids, ", "))
	for i, k := range named {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more\n", len(named)-10)
			break
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s\n", bucket, k)
	}
}

// printPrunedNestedRoots names on w the keys of in, in bucket, by the root
// each maps to, and why they are kept; since is print's.
func printPrunedNestedRoots(w io.Writer, bucket, since string, in map[string]string, why string) {
	if len(in) == 0 {
		return
	}
	count := map[string]int{}
	for _, r := range in {
		count[r]++
	}
	roots := slices.Sorted(maps.Keys(count))
	_, _ = fmt.Fprintf(w, "  Not deleted%s: %d object(s) the pruned versions' manifests name %s (#2935):\n", since,
		len(in), why)
	for i, r := range roots {
		if i == 10 {
			_, _ = fmt.Fprintf(w, "     ... and %d more such roots\n", len(roots)-10)
			break
		}
		_, _ = fmt.Fprintf(w, "     - s3://%s/%s (%d object(s))\n", bucket, r, count[r])
	}
}

// warn says on w, stderr, what print lists, as a warning, as
// prunedOutsideJudgment.warnKept does (#2795): a version that names another
// upload's objects may have been planted, and the prune exits 0. since is
// print's. It names the first object, and is written so it can't act on the
// terminal (terminalSafe): the keys are what a manifest names.
func (n *prunedNested) warn(w io.Writer, bucket, since string) {
	kept := n.storedKept()
	if len(kept) == 0 {
		return
	}
	_, _ = fmt.Fprintln(w, terminalSafe(fmt.Sprintf("Warning: dataset prune: %d object(s) the pruned versions' manifests "+
		"name in the root of an upload stored inside a pruned version's root, or that its manifest names, were not "+
		"deleted%s, the first s3://%s/%s. A version that names another upload's objects may have been planted by anyone "+
		"who may write under the prefix: check who wrote the versions that name one (Not deleted, on stdout) (#2935).",
		len(kept), since, bucket, kept[0])))
}
