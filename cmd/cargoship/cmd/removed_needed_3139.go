package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// removal is what a delete or a dataset prune removes, for the check it makes
// once its deletes are done (#3139, removal.checked).
//
// Both re-check just before their deletes, but a version stored after that
// check isn't seen by it: a cron sync that builds on the newest version checks
// it once, just before its manifest PUT, and an `upload --incremental` or a
// fork can build on one a prune removes. Nothing fences the two, as S3 has no
// lock across objects (#1621), so the version stored then is left without
// what it builds on, and its sync exits 0. The check doesn't prevent that; it
// names each such version, exit 1, with what still restores and what to do.
//
// #3139 review rounds 2 and 3: it judges, by one rule, each manifest it lists
// that is new or changed since the last check before the deletes. That check
// judged every other one, with --allow-dependents or --allow-unreadable.
type removal struct {
	s3             *s3.Client
	kms            *kms.Client
	bucket, prefix string
	// what names the run in its errors: "the delete of upload X", "the prune
	// of dataset D". by names it in a line: "this delete", "this prune".
	what, by string
	// before is what the last check before the deletes read.
	before checkedBefore
	// sent is what the run deletes through, which records every key it
	// sends a delete of.
	sent *sentDeletes
}

// checkedBefore is what the last check before a run's deletes read, which the
// check after them judges again only once it has changed.
type checkedBefore struct {
	// manifests are every manifest it read.
	manifests []*manifest.Manifest
	// finals are where it read each final manifest from, with its ETag, and
	// partials each partial manifest it read, by upload ID.
	finals   map[string]manifest.ManifestSource
	partials map[string]*manifest.Manifest
	// passed are the uploads it was let go past (--allow-unreadable,
	// --allow-dependents), and the run's own.
	passed map[string]bool
}

// deleteRemoval is the removal of delete's upload uploadID under prefix, with
// g, the guard's re-check just before the deletes. What it let past is never
// judged again, even once it changes: an unreadable manifest
// (--allow-unreadable), and a dependent (--allow-dependents), as a running
// interrupted upload saves its partial manifest every 30 seconds.
func deleteRemoval(s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string, g *deleteGuard) removal {
	passed := map[string]bool{uploadID: true}
	for _, u := range g.unreadable {
		passed[u.UploadID] = true
	}
	for _, id := range g.dependents() { // #3147 review round 4: let past by --allow-dependents
		passed[id] = true
	}
	return removal{s3: s3Client, kms: kmsClient, bucket: bucket, prefix: prefix,
		what: "the delete of upload " + termsafe.LineFor(termsafe.Stderr(), uploadID), by: "this delete",
		before: checkedBefore{manifests: g.all, finals: g.sources, partials: partialsOf(g.all, g.finals), passed: passed},
		sent:   &sentDeletes{DeleteAPI: s3Client}}
}

// pruneRemoval is the removal of the prune of dataset datasetID under prefix,
// whose last checks before the deletes read the final manifests after, from
// sources, and the partial manifests partials.
func pruneRemoval(s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, datasetID string,
	after []*manifest.Manifest, sources map[string]manifest.ManifestSource, partials []*manifest.Manifest) removal {
	return removal{s3: s3Client, kms: kmsClient, bucket: bucket, prefix: prefix,
		what: "the prune of dataset " + termsafe.LineFor(termsafe.Stderr(), datasetID), by: "this prune",
		before: checkedBefore{manifests: slices.Concat(after, partials), finals: sources,
			partials: partialsOf(partials, nil)},
		sent: &sentDeletes{DeleteAPI: s3Client}}
}

// partialsOf maps the upload ID of each of all that isn't among finals to it.
func partialsOf(all, finals []*manifest.Manifest) map[string]*manifest.Manifest {
	final := make(map[*manifest.Manifest]bool, len(finals))
	for _, m := range finals {
		final[m] = true
	}
	out := map[string]*manifest.Manifest{}
	for _, m := range all {
		if !final[m] {
			out[m.UploadID] = m
		}
	}
	return out
}

// sentDeletes is DeleteAPI's DeleteObjects that records each key of each
// request it sends, whatever S3 answers: one it applies and whose answer is
// lost, or that fails outright, may have deleted every key it names.
type sentDeletes struct {
	manifest.DeleteAPI
	keys []string
}

// DeleteObjects records the keys of in, then sends it.
func (s *sentDeletes) DeleteObjects(ctx context.Context, in *s3.DeleteObjectsInput,
	optFns ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	if in.Delete != nil {
		for _, o := range in.Delete.Objects {
			s.keys = append(s.keys, aws.ToString(o.Key))
		}
	}
	return s.DeleteAPI.DeleteObjects(ctx, in, optFns...)
}

// afterManifest is a manifest the check after the deletes judges: a final
// one, a version, or a partial one, an interrupted upload's.
type afterManifest struct {
	m       *manifest.Manifest
	partial bool
}

// unjudgedUpload is an upload the check after the deletes couldn't judge,
// with why: its manifest, or one its chain names, couldn't be read. partial
// is whether it is an interrupted upload, with a partial manifest only.
type unjudgedUpload struct {
	id      string
	partial bool
	err     error
}

// neededVersion is a version, or an interrupted upload, new or changed since
// the last check before the deletes, that needs what they may have removed:
// its chain runs through through, a version whose manifest they did, as it
// builds on parent; or its dataset reads reads of the objects they did.
type neededVersion struct {
	id, parent, through string
	reads               int
	interrupted         bool
}

// checked returns failure, how the deletes ended (nil when every one went),
// joined with the errors of a listing of the manifests under the prefix made
// now that S3 has confirmed deleting confirmed: the versions and interrupted
// uploads new or changed since the last check that need what the run may have
// removed (refusal), and the ones it couldn't judge (unjudgedRefusal). The
// run may have removed every key it sent a delete of, and those S3 confirmed:
// prune's sweep of a pruned version's root (sweepPrunedRoots) deletes
// through a client of its own. A run that sent none lists nothing.
//
// It lists final and partial manifests, as the guard does (#1625): an
// interrupted upload's resume finishes it on the version its partial
// manifest records. It doesn't list the manifests a release before v0.44.0
// stored under /PREFIX/uploads/ (#2141), which the v0.58.0 reset stops
// reading (#3111).
func (r removal) checked(ctx context.Context, confirmed []string, failure error) error {
	gone := make(map[string]bool, len(r.sent.keys)+len(confirmed))
	for _, k := range slices.Concat(r.sent.keys, confirmed) {
		gone[k] = true
	}
	if len(gone) == 0 {
		return failure
	}
	finalIDs, interruptedIDs, err := listUploadIDs(ctx, r.s3, r.bucket, r.prefix)
	if err != nil {
		return errors.Join(failure, r.unconfirmed(len(confirmed), fmt.Sprintf("listing the uploads under %s again "+
			"failed: %s", r.at(), termsafe.LineFor(termsafe.Stderr(), err.Error())), r.listAdvice()))
	}
	listed, unjudged := r.changedSince(ctx, finalIDs, interruptedIDs)
	needs, unresolved := judge(ctx, r.prefix, listed, gone, r.fetcher(listed))
	unjudged = append(unjudged, unresolved...)
	return errors.Join(failure, r.refusal(len(confirmed), needs, len(unjudged)),
		r.unjudgedRefusal(len(confirmed), unjudged))
}

// changedSince reads the manifests listed after the deletes, finalIDs and
// interruptedIDs, but the uploads the last check before them was let past,
// and returns those new or changed since that check (before.newOrChanged),
// and those it couldn't read. An interrupted upload whose partial manifest is
// gone by its read may have been resumed to a final one meanwhile, which it
// reads then (promoted).
func (r removal) changedSince(ctx context.Context, finalIDs, interruptedIDs []string) ([]afterManifest,
	[]unjudgedUpload) {
	finalIDs, interruptedIDs = r.before.unpassed(finalIDs), r.before.unpassed(interruptedIDs)
	finals, unreadable, sources := readFinalManifestSources(ctx, r.s3, r.kms, r.bucket, r.prefix, finalIDs)
	partials, unreadablePartials := readPartialManifests(ctx, r.s3, r.kms, r.bucket, r.prefix, interruptedIDs)
	listed := r.before.newOrChanged(finals, sources, partials)
	all := slices.Concat(r.before.manifests, finals, partials)
	promoted, unjudged := r.promoted(ctx, vanished(interruptedIDs, partials, unreadablePartials), all)
	unreadable = dropDataFilesAtManifestKeys(r.bucket, r.prefix, all, append(unreadable, unreadablePartials...))
	for _, u := range unreadable {
		unjudged = append(unjudged, unjudgedUpload{id: u.UploadID, partial: slices.Contains(interruptedIDs, u.UploadID),
			err: u.Err})
	}
	return append(listed, promoted...), unjudged
}

// unpassed returns ids less the uploads the check was let past.
func (b checkedBefore) unpassed(ids []string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return b.passed[id] })
}

// newOrChanged returns, of finals, read from sources, and partials, the
// manifests the check wasn't shown as they are now: a final manifest it
// didn't read from the same key with the same ETag, as one a prune, a balance
// or a stamp stores again has another, or that was a partial one then; and a
// partial manifest it didn't read, or read with other content. A partial
// manifest's read gives no ETag.
func (b checkedBefore) newOrChanged(finals []*manifest.Manifest, sources map[string]manifest.ManifestSource,
	partials []*manifest.Manifest) []afterManifest {
	var out []afterManifest
	for _, m := range finals {
		was, ok := b.finals[m.UploadID]
		now := sources[m.UploadID]
		if !ok || was.Key != now.Key || was.ETag == "" || was.ETag != now.ETag {
			out = append(out, afterManifest{m: m})
		}
	}
	for _, m := range partials {
		if was, ok := b.partials[m.UploadID]; !ok || !sameContent(was, m) {
			out = append(out, afterManifest{m: m, partial: true})
		}
	}
	return out
}

// sameContent reports whether a and b record the same content.
func sameContent(a, b *manifest.Manifest) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// vanished returns the interrupted uploads among ids that neither partials
// nor unreadable hold: those whose partial manifest a read found gone.
func vanished(ids []string, partials []*manifest.Manifest, unreadable []unreadableManifest) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		return slices.ContainsFunc(partials, func(m *manifest.Manifest) bool { return m.UploadID == id }) ||
			slices.ContainsFunc(unreadable, func(u unreadableManifest) bool { return u.UploadID == id })
	})
}

// errPartialGone is why an interrupted upload whose partial manifest is gone,
// with no final one stored, can't be judged.
var errPartialGone = errors.New("its partial manifest is gone, and no final manifest is stored")

// promoted reads the final manifest of each of ids, interrupted uploads whose
// partial manifest was gone once listed, as a resume that finished stores
// its final manifest and then deletes its partial one: one stored is a new
// version. One neither of whose manifests can be read can't be judged, but
// for one of which nothing is left (leftUnjudged), all being the manifests
// under the prefix.
func (r removal) promoted(ctx context.Context, ids []string, all []*manifest.Manifest) ([]afterManifest,
	[]unjudgedUpload) {
	var listed []afterManifest
	var unjudged []unjudgedUpload
	for _, id := range ids {
		m, _, err := manifest.DownloadFromS3WithOptions(ctx, r.s3, r.kms, r.bucket, r.prefix, id, manifest.DownloadOptions{})
		switch {
		case manifest.IsNotFound(err):
			if why := r.leftUnjudged(ctx, id, all); why != nil {
				unjudged = append(unjudged, unjudgedUpload{id: id, partial: true, err: why})
			}
		case err != nil:
			unjudged = append(unjudged, unjudgedUpload{id: id, partial: true, err: err})
		default:
			listed = append(listed, afterManifest{m: m})
		}
	}
	return listed, unjudged
}

// leftUnjudged returns why upload id, whose partial manifest is gone and which
// stores no final one, can't be judged, or nil when nothing of it is left: a
// delete of it removed it, as one of an abandoned interrupted upload does, so
// it restores nothing and needs nothing (#3147 review round 4). What is left
// is what `cargoship delete` of it would remove or abort, under the same role,
// found by the same functions (rounds 6 and 7): an object under its roots, or
// a multipart upload in progress, as a resume still storing a chunk has,
// there or under its rooted roots (listOrphanState, holdsNothing). A listing
// of those that fails leaves it unjudged, but one under a rooted root that
// delete goes on past (rootedOrphanProbe.stop, all being the manifests under
// the prefix): S3 refused it, as to a role whose policy covers only p/*, and
// nothing says a release that stored anything there stored the upload. What
// delete never removes of an upload with no manifest isn't looked at: the
// objects under its rooted roots, and under its root under the prefix as
// path.Join cleaned it, on which delete refuses and names the removal by hand
// (rootedOrphanError, cleanedNotStoredError). Only a release before v0.52.0
// stored them, and no resume by this one writes there, so the advice to
// delete what is left would never clear it.
func (r removal) leftUnjudged(ctx context.Context, id string, all []*manifest.Manifest) error {
	st, err := listOrphanState(ctx, r.s3, r.bucket, r.prefix, id)
	switch {
	case err != nil:
		return fmt.Errorf("%w, and listing what is left of it failed: %w", errPartialGone, err)
	case !st.holdsNothing():
		return fmt.Errorf("%w, and %d object(s) and %d multipart upload(s) in progress of it are left", errPartialGone,
			st.objects, len(st.open.keys))
	}
	if f := (&rootedOrphanProbe{open: st.rootedOpen}).stop(r.bucket, id, all); f != nil {
		return r.unlisted(id, f)
	}
	return nil
}

// unlisted is leftUnjudged's error for upload id when f, a failed listing of
// one of its rooted roots, stops a delete of it (rootedOrphanProbe.stop): it
// says what fixes it, so the delete the advice ends with can go on. S3's
// refusal stops one only when something says a release that stored there
// may have stored the upload, and then delete lists each root notStoredRoots
// returns, so the fix is each permission those listings take: the round-7
// list named the rooted roots only, and missed the cleaned one (round 8).
func (r removal) unlisted(id string, f *rootedStop) error {
	may, fix := "", "fix the listing (permissions, throttling)"
	if f.why != "" {
		may = fmt.Sprintf(", and such a release may have %s, as %s", f.left, f.why)
	}
	if isAccessDenied(f.l.err) {
		roots, cleaned := notStoredRoots(r.prefix, id)
		if cleaned != "" {
			roots = append(roots, cleaned)
		}
		fix = fmt.Sprintf("allow it %s, and s3:ListBucket on each of the prefixes %s, which it lists for what an "+
			"earlier release stored of the upload", f.allow, strings.Join(roots, ", "))
	}
	return fmt.Errorf("%w, and whether %s under s3://%s/%s, where %s, can't be told: the listing there failed (%w)%s. "+
		"`cargoship delete` of it can't tell either, so first %s", errPartialGone, f.what, r.bucket, f.l.root,
		rootedStoredAt(r.bucket, r.prefix, f.l.root), f.l.err, may, fix)
}

// fetcher reads a version a chain names as restore reads it
// (resolveEffectiveManifest): from S3 now, once, apart from the finals of
// read, which it read just now.
func (r removal) fetcher(read []afterManifest) manifest.ChainFetcher {
	byID := map[string]*manifest.Manifest{}
	for _, l := range read {
		if !l.partial {
			byID[l.m.UploadID] = l.m
		}
	}
	return func(ctx context.Context, id string) (*manifest.Manifest, error) {
		if m, ok := byID[id]; ok {
			return m, nil
		}
		m, _, err := manifest.DownloadFromS3WithOptions(ctx, r.s3, r.kms, r.bucket, r.prefix, id,
			manifest.DownloadOptions{RootedLocation: true})
		if err != nil {
			return nil, err
		}
		byID[id] = m
		return m, nil
	}
}

// judge returns, of listed, read from prefix, the ones that need gone, the
// keys a run may have removed, and the ones it couldn't judge, each with why.
// Each is judged as restore reads it, through fetch: its whole chain, and the
// view of its dataset that chain merges to (manifest.MergeChain). It needs
// gone when its chain runs through a version whose manifest is at a key in
// gone, or its view names an object at one, by the rule by which prune keeps
// an object another manifest names (namedObjectsOf), so the check is never
// narrower than what a prune deletes. A version built on one that needs gone
// needs it too: its view holds that one's files that it doesn't replace. One
// whose chain can't be read can't be judged.
func judge(ctx context.Context, prefix string, listed []afterManifest, gone map[string]bool,
	fetch manifest.ChainFetcher) (needs []neededVersion, unjudged []unjudgedUpload) {
	for _, l := range listed {
		v, err := judgeOne(ctx, prefix, l.m, gone, fetch)
		switch {
		case err != nil:
			unjudged = append(unjudged, unjudgedUpload{id: l.m.UploadID, partial: l.partial, err: err})
		case v.through != "" || v.reads > 0:
			v.interrupted = l.partial
			needs = append(needs, v)
		}
	}
	return needs, unjudged
}

// errRemovedLink ends a chain at a version a run may have removed.
var errRemovedLink = errors.New("a version the run may have removed")

// judgeOne is judge's rule for m.
func judgeOne(ctx context.Context, prefix string, m *manifest.Manifest, gone map[string]bool,
	fetch manifest.ChainFetcher) (neededVersion, error) {
	v := neededVersion{id: m.UploadID, parent: m.PreviousManifestID}
	chain, err := manifest.ResolveChain(ctx, m, func(ctx context.Context, id string) (*manifest.Manifest, error) {
		if slices.ContainsFunc(manifest.ManifestObjectKeys(prefix, id), func(k string) bool { return gone[k] }) {
			v.through = id
			return nil, errRemovedLink
		}
		return fetch(ctx, id)
	})
	switch {
	case v.through != "":
		return v, nil
	case err != nil:
		return v, err
	}
	namedObjectsOf(manifest.MergeChain(chain), prefix, func(keys []string) {
		if slices.ContainsFunc(keys, func(k string) bool { return gone[k] }) {
			v.reads++
		}
	})
	return v, nil
}

// at is the run's prefix as a URL, as termsafe.LineFor writes it to stderr.
func (r removal) at() string {
	return termsafe.LineFor(termsafe.Stderr(), prefixURL(r.bucket, r.prefix))
}

// unseenAfter is what the check after the deletes can't see: the limit every
// error of it states, rather than say that what it doesn't name restores.
const unseenAfter = "This check can't see a version or an interrupted upload whose manifest is stored after its " +
	"listing, and may miss one stored while it lists: nothing keeps one from being stored while a delete or a prune " +
	"runs, and the fence that will is planned (#3112)."

// refusal returns the error that names needs, the versions that need what r
// removed, deleted of them, with why, what it judged and can't see, and what
// to do, or nil when there are none. It never says to delete a version: its
// own objects are still stored, and a full version stores the source as it is
// now, not as that version saw it, so it may hold the only copy of some
// files. An interrupted upload restores nothing, so when it names one it says
// how to delete one once a full version holds its files. Each ID and URL is as
// termsafe.LineFor writes it to stderr (#3054). unjudged is how many it
// couldn't judge, which unjudgedRefusal names, so that what it says of the
// others is only of those it could (#3147 review round 4).
func (r removal) refusal(deleted int, needs []neededVersion, unjudged int) error {
	if len(needs) == 0 {
		return nil
	}
	others := "Of the others this check listed, none stored or stored again since its checks before the deletes " +
		"needs it, and those checks judged the rest."
	if unjudged > 0 {
		others = fmt.Sprintf("Of the others this check listed and could judge, none stored or stored again since its "+
			"checks before the deletes needs it, and those checks judged the rest; %d it couldn't judge are named "+
			"below.", unjudged)
	}
	w := termsafe.Stderr()
	var b strings.Builder
	for _, v := range needs {
		_, _ = fmt.Fprintf(&b, "\n  - %s (%s) %s", termsafe.LineFor(w, v.id),
			termsafe.LineFor(w, uploadURL(r.bucket, r.prefix, v.id)), r.why(w, v))
	}
	interrupted := ""
	if slices.ContainsFunc(needs, func(v neededVersion) bool { return v.interrupted }) {
		interrupted = "  4. Don't resume an interrupted upload named here. " + interruptedRemedy() + "\n"
	}
	return fmt.Errorf("%s deleted %d object(s), but %d version(s) or interrupted upload(s) under %s, stored or "+
		"stored again since its checks before the deletes, need what it removed, counting each object it sent a "+
		"delete of, whether or not S3 confirmed it:%s\n"+
		"%s %s What to do:\n"+
		"  1. Now, run `cargoship sync --force` from the dataset's source, with the sync's usual flags (or the "+
		"upload, without --incremental), so later versions don't build on these.\n"+
		"  2. Keep the versions named here. Their own objects are still stored, and a full version holds the source "+
		"as it is now, not as they saw it. `cargoship verify --deep` of one that only reads objects it removed names "+
		"them, and so the files that don't restore from it; restore and verify refuse one built on a version that is "+
		"gone, as its chain can't be read.\n"+
		"  3. Remove one only once the source or a newer version holds what it stored.\n%s%s",
		r.what, deleted, len(needs), r.at(), b.String(), others, unseenAfter, interrupted, rootedUnchecked)
}

// interruptedRemedy is what to do about an interrupted upload the check names
// or couldn't read, which verify can't check, as it reads a final manifest
// only. delete removes one (#1625) once nothing of it has been written for
// interruptedQuietPeriod (uploadManifestState.refusal).
func interruptedRemedy() string {
	return "An interrupted upload has a partial manifest only, so nothing restores from it, and verify can't check " +
		"it. Store its files in full from the machine that ran it (`cargoship sync --force`, or the upload, without " +
		"--incremental), and then `cargoship delete` of its URL removes what it stored, once nothing of it is newer " +
		"than " + waitOf(interruptedQuietPeriod) + "."
}

// goneRemedy is what to do about an interrupted upload whose partial manifest
// is gone, with no final one stored, of which something is left
// (leftUnjudged): delete takes it as an upload that saved no manifest
// (loadOrphanUpload), and removes it once nothing of it has been written for
// orphanQuietPeriod (orphanState.refusal), not interruptedQuietPeriod (#3147
// review round 4).
func goneRemedy() string {
	return "An interrupted upload named here whose partial manifest is gone stores no manifest now, so nothing " +
		"restores from it, and delete takes it as an upload that saved none. Don't resume it. Store its files in " +
		"full from the machine that ran it (`cargoship sync --force`, or the upload, without --incremental), and then " +
		"`cargoship delete` of its URL removes what is left of it, once nothing of it is newer than " +
		waitOf(orphanQuietPeriod) + "."
}

// waitOf is how a remedy names d, a wait of delete's.
func waitOf(d time.Duration) string { return fmt.Sprintf("%d minutes", int(d/time.Minute)) }

// why says how v needs what r removed, each ID as termsafe.LineFor writes it
// to w.
func (r removal) why(w io.Writer, v neededVersion) string {
	var why string
	switch {
	case v.through != "" && v.through == v.parent:
		why = fmt.Sprintf("builds on upload %s, whose manifest %s removed", termsafe.LineFor(w, v.through), r.by)
	case v.through != "":
		why = fmt.Sprintf("builds on upload %s, whose chain runs through upload %s, whose manifest %s removed",
			termsafe.LineFor(w, v.parent), termsafe.LineFor(w, v.through), r.by)
	default:
		why = fmt.Sprintf("reads %d object(s) %s removed", v.reads, r.by)
	}
	if v.interrupted {
		return "is an interrupted upload, with a partial manifest only, that " + why +
			": no resume of it can record a version that restores"
	}
	return why
}

// unjudgedRefusal returns the error that the check after deleted objects
// were deleted couldn't judge unjudged, versions or interrupted uploads new
// or changed since the last check before the deletes, or nil when there are
// none. A manifest a throttle, a KMS failure or a denial keeps from being
// read, or a chain through one, is no version that needs what was removed,
// but it may be one, so the check is incomplete.
func (r removal) unjudgedRefusal(deleted int, unjudged []unjudgedUpload) error {
	if len(unjudged) == 0 {
		return nil
	}
	w := termsafe.Stderr()
	var b strings.Builder
	// #3166 review round 10: each way on from the format floor's refusals
	// once (floor.List, rule F), and the advice to fix the read only for
	// the others (rule H): what another release wrote that release reads.
	errs := make([]error, len(unjudged))
	refused := 0
	var belowPartial, later bool
	for i, u := range unjudged {
		errs[i] = u.err
		if floor.Refused(u.err) {
			refused++
		}
		later = later || errors.Is(u.err, floor.ErrNewer)
		if !u.partial {
			continue
		}
		// Round 11: this message's own step, not to resume an interrupted
		// upload named here, supersedes a partial manifest's way on, to
		// finish the upload with its release: such an item shows its fact
		// alone (floor.Fact). A later release's keeps its way on, to
		// upgrade, which the step doesn't supersede.
		if floor.WayOn(u.err) == floor.PartialManifestWayOn {
			errs[i] = errors.New(floor.Fact(u.err))
		}
		belowPartial = belowPartial || errors.Is(u.err, floor.ErrBelow)
	}
	named, after := floor.List(errs, len(errs))
	then := "Fix what stops each read (s3:GetObject, or kms:Decrypt on its key), then run `cargoship verify --deep` " +
		"on each version named here."
	switch {
	case refused == len(unjudged):
		then = "Then run `cargoship verify --deep` on each version named here, with a release that reads it."
	case refused > 0:
		then = "Fix what stops the read of each one the format floor didn't refuse (s3:GetObject, or kms:Decrypt on its " +
			"key); then run `cargoship verify --deep` on each version named here, with a release that reads it."
	}
	for i, u := range unjudged {
		kind := ""
		if u.partial {
			kind = ", an interrupted upload"
		}
		_, _ = fmt.Fprintf(&b, "\n  - %s (%s)%s: %s", termsafe.LineFor(w, u.id),
			termsafe.LineFor(w, uploadURL(r.bucket, r.prefix, u.id)), kind, termsafe.LineFor(w, named[i]))
	}
	for _, a := range after {
		_, _ = fmt.Fprintf(&b, "\n  %s.", strings.ToUpper(a[:1])+a[1:])
	}
	if slices.ContainsFunc(unjudged, func(u unjudgedUpload) bool {
		return u.partial && !errors.Is(u.err, errPartialGone)
	}) {
		then += " Don't resume an interrupted upload named here: it may need what was removed. " + interruptedRemedy()
		// And what that delete takes here: while a later release's manifest
		// is under the prefix, this release's delete refuses every upload
		// there (laterReleaseRefusal); otherwise, --allow-unreadable, for one
		// whose partial manifest a release before v0.58.0 wrote.
		switch {
		case later:
			then += " Run that delete with the upgraded cargoship: while a manifest a later release wrote is under " +
				"the prefix, this release's delete refuses every upload there."
		case belowPartial:
			then += " That delete takes --allow-unreadable for one a release before " + floor.Release + " wrote, as " +
				"this release can't read its partial manifest."
		}
	}
	if slices.ContainsFunc(unjudged, func(u unjudgedUpload) bool { return errors.Is(u.err, errPartialGone) }) {
		then += " " + goneRemedy()
	}
	return r.unconfirmed(deleted, fmt.Sprintf("%d upload(s) under %s, stored or stored again since its checks before "+
		"the deletes, couldn't be read, or their chains couldn't, so any of them may be a version or an interrupted "+
		"upload that needs it:%s", len(unjudged), r.at(), b.String()), then)
}

// listAdvice is what to do when the listing after the deletes fails: list
// every upload under the prefix, and check each, as the check can't tell
// which were stored since. A version's uploads/<id>/ holds a final manifest
// (isFinalManifestName), and an interrupted upload's a partial one only
// (isPartialManifestName), as listUploadIDs tells them apart.
func (r removal) listAdvice() string {
	w := termsafe.Stderr()
	return fmt.Sprintf("Once S3 lists it, list every upload there, as `aws s3 ls %s/ --recursive` does: each "+
		"uploads/<id>/ that holds %s, %s, %s or %s is a version, and each that holds only %s or %s is an "+
		"interrupted upload. Run `cargoship verify --deep %s` on each version, every fork and older version too, as "+
		"this check can't tell which were stored since. Don't resume an interrupted upload: it may need what was "+
		"removed. %s", termsafe.LineFor(w, prefixURL(r.bucket, r.prefix)), manifest.ManifestFileNameGZ,
		manifest.ManifestFileName, manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName,
		manifest.PartialManifestFileNameGZ, manifest.PartialEncryptedManifestFileNameGZ,
		termsafe.LineFor(w, uploadURL(r.bucket, r.prefix, "<id>")), interruptedRemedy())
}

// unconfirmed is the error of a check after deleted objects were deleted that
// couldn't show that no version needs what r removed: why, and then, what to
// do.
func (r removal) unconfirmed(deleted int, why, then string) error {
	return fmt.Errorf("%s deleted %d object(s), but couldn't confirm that no version needs what it removed: %s\n%s\n"+
		"%s\n%s", r.what, deleted, why, then, unseenAfter, rootedUnchecked)
}

// rootedUnchecked is the limit of the check after the deletes that its errors
// state: the v0.58.0 reset stops reading those manifests (#3111).
const rootedUnchecked = "This check doesn't read the manifests a release before v0.44.0 stored under /PREFIX/uploads/ " +
	"(#2141, #3111)."
