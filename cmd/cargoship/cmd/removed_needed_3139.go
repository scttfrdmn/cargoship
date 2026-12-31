package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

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
// #3139 review round 2: it judges only what the last check before the
// deletes didn't see, by one rule. Every upload that check listed was judged
// by it, and by --allow-dependents or --allow-unreadable, so the check after
// the deletes never names one again.
type removal struct {
	s3             *s3.Client
	kms            *kms.Client
	bucket, prefix string
	// what names the run in its errors: "the delete of upload X", "the prune
	// of dataset D". by names it in a line: "this delete", "this prune".
	what, by string
	// before are the manifests the last check before the deletes read, and
	// seen the ID of every upload it listed: those, the ones it couldn't
	// read, and the run's own.
	before []*manifest.Manifest
	seen   map[string]bool
	// sent is what the run deletes through, which records every key it
	// sends a delete of.
	sent *sentDeletes
}

// deleteRemoval is the removal of delete's upload uploadID under prefix, with
// g, the guard's re-check just before the deletes.
func deleteRemoval(s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string, g *deleteGuard) removal {
	seen := seenOf(g.all, uploadID)
	for _, u := range g.unreadable {
		seen[u.UploadID] = true
	}
	return removal{s3: s3Client, kms: kmsClient, bucket: bucket, prefix: prefix,
		what: "the delete of upload " + termsafe.LineFor(termsafe.Stderr(), uploadID), by: "this delete",
		before: g.all, seen: seen, sent: &sentDeletes{DeleteAPI: s3Client}}
}

// pruneRemoval is the removal of the prune of dataset datasetID under prefix,
// whose last checks before the deletes read the final manifests after and
// listed the interrupted uploads interrupted.
func pruneRemoval(s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, datasetID string,
	after []*manifest.Manifest, interrupted []string) removal {
	return removal{s3: s3Client, kms: kmsClient, bucket: bucket, prefix: prefix,
		what: "the prune of dataset " + termsafe.LineFor(termsafe.Stderr(), datasetID), by: "this prune",
		before: after, seen: seenOf(after, interrupted...), sent: &sentDeletes{DeleteAPI: s3Client}}
}

// seenOf is the set of the upload IDs of ms and of ids.
func seenOf(ms []*manifest.Manifest, ids ...string) map[string]bool {
	seen := make(map[string]bool, len(ms)+len(ids))
	for _, m := range ms {
		seen[m.UploadID] = true
	}
	for _, id := range ids {
		seen[id] = true
	}
	return seen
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

// neededVersion is a version, or an interrupted upload, stored since the
// last check before the deletes, that needs what they may have removed: its
// chain runs through through, a version whose manifest they did, as it
// builds on parent; or its dataset reads reads of the objects they did.
type neededVersion struct {
	id, parent, through string
	reads               int
	interrupted         bool
}

// checked returns failure, how the deletes ended (nil when every one went),
// joined with the errors of a listing of the manifests under the prefix made
// now that S3 has confirmed deleting confirmed: the versions and interrupted
// uploads stored since the last check that need what the run may have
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
		return errors.Join(failure, r.unconfirmed(len(confirmed), fmt.Sprintf("listing the versions under %s again "+
			"failed: %s", r.at(), termsafe.LineFor(termsafe.Stderr(), err.Error())), "Once it lists, run `cargoship "+
			"verify --deep` on the newest version of each dataset there (`cargoship dataset versions` lists them)"))
	}
	finals, unreadable, _ := readFinalManifestSources(ctx, r.s3, r.kms, r.bucket, r.prefix, r.unseen(finalIDs))
	partials, unreadablePartials := readPartialManifests(ctx, r.s3, r.kms, r.bucket, r.prefix, r.unseen(interruptedIDs))
	unreadable = dropDataFilesAtManifestKeys(r.bucket, r.prefix, slices.Concat(r.before, finals),
		append(unreadable, unreadablePartials...))
	needs, unjudged := judge(ctx, r.prefix, finals, partials, gone, r.fetcher(finals))
	return errors.Join(failure, r.refusal(len(confirmed), needs),
		r.unjudgedRefusal(len(confirmed), append(unreadable, unjudged...)))
}

// unseen returns ids less those the last check before the deletes listed.
func (r removal) unseen(ids []string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return r.seen[id] })
}

// fetcher reads a version a chain names as restore reads it
// (resolveEffectiveManifest): from S3 now, once, apart from read, the ones
// read already.
func (r removal) fetcher(read []*manifest.Manifest) manifest.ChainFetcher {
	byID := byUploadID(read)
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

// judge returns, of finals and partials, read from prefix, the ones that need
// gone, the keys a run may have removed, and the ones it couldn't judge, each
// with why. Each is judged as restore reads it, through fetch: its whole
// chain, and the view of its dataset that chain merges to
// (manifest.MergeChain). It needs gone when its chain runs through a version
// whose manifest is at a key in gone, or its view names an object at one, by
// the rule by which prune keeps an object another manifest names
// (namedObjectsOf), so the check is never narrower than what a prune deletes.
// A version built on one that needs gone needs it too: its view holds that
// one's files that it doesn't replace. One whose chain can't be read can't be
// judged.
func judge(ctx context.Context, prefix string, finals, partials []*manifest.Manifest, gone map[string]bool,
	fetch manifest.ChainFetcher) (needs []neededVersion, unjudged []unreadableManifest) {
	for i, m := range slices.Concat(finals, partials) {
		v, err := judgeOne(ctx, prefix, m, gone, fetch)
		switch {
		case err != nil:
			unjudged = append(unjudged, unreadableManifest{UploadID: m.UploadID, Err: err})
		case v.through != "" || v.reads > 0:
			v.interrupted = i >= len(finals)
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

// refusal returns the error that names needs, the versions that need what r
// removed, deleted of them, with why, what still restores and what to do, or
// nil when there are none. It never says to delete one: its own objects are
// still stored, and a full version stores the source as it is now, not as
// that version saw it, so it may hold the only copy of some files. Each ID
// and URL is as termsafe.LineFor writes it to stderr (#3054).
func (r removal) refusal(deleted int, needs []neededVersion) error {
	if len(needs) == 0 {
		return nil
	}
	w := termsafe.Stderr()
	var b strings.Builder
	for _, v := range needs {
		_, _ = fmt.Fprintf(&b, "\n  - %s (%s) %s", termsafe.LineFor(w, v.id),
			termsafe.LineFor(w, uploadURL(r.bucket, r.prefix, v.id)), r.why(w, v))
	}
	return fmt.Errorf("%s deleted %d object(s), but %d version(s) stored under %s since its checks before the "+
		"deletes need what it removed, counting each object it sent a delete of, whether or not S3 confirmed it:%s\n"+
		"Each version those checks saw is as they found it, and every other one stored since restores as before. "+
		"Nothing keeps a version from being stored while a delete or a prune runs (#3139). What to do:\n"+
		"  1. Now, run `cargoship sync --force` from the dataset's source, with the sync's usual flags (or the "+
		"upload, without --incremental), so later versions don't build on these. Don't resume an interrupted upload "+
		"named here.\n"+
		"  2. Keep the versions named here. Their own objects are still stored, and a full version holds the source "+
		"as it is now, not as they saw it. `cargoship verify --deep` of one that only reads objects it removed names "+
		"them, and so the files that don't restore from it; restore and verify refuse one built on a version that is "+
		"gone, as its chain can't be read.\n"+
		"  3. Remove one only once the source or a newer version holds what it stored.\n%s",
		r.what, deleted, len(needs), r.at(), b.String(), rootedUnchecked)
}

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
			": a resume of it would record a version that doesn't restore"
	}
	return why
}

// unjudgedRefusal returns the error that the check after deleted objects
// were deleted couldn't judge unjudged, versions or interrupted uploads
// stored since the last check before the deletes, or nil when there are none.
// A manifest a throttle, a KMS failure or a denial keeps from being read, or
// a chain through one, is no version that needs what was removed, but it may
// be one, so the check is incomplete.
func (r removal) unjudgedRefusal(deleted int, unjudged []unreadableManifest) error {
	if len(unjudged) == 0 {
		return nil
	}
	w := termsafe.Stderr()
	var b strings.Builder
	for _, u := range unjudged {
		_, _ = fmt.Fprintf(&b, "\n  - %s (%s): %s", termsafe.LineFor(w, u.UploadID),
			termsafe.LineFor(w, uploadURL(r.bucket, r.prefix, u.UploadID)), termsafe.LineFor(w, fmt.Sprint(u.Err)))
	}
	return r.unconfirmed(deleted, fmt.Sprintf("%d manifest(s) stored under %s since its checks before the deletes "+
		"couldn't be read, or their chains couldn't, so any of them may be a version or an interrupted upload that "+
		"needs it:%s", len(unjudged), r.at(), b.String()),
		"Fix what stops each read (s3:GetObject, or kms:Decrypt on its key), then run `cargoship verify --deep` on "+
			"each URL, and don't resume one until it can be read")
}

// unconfirmed is the error of a check after deleted objects were deleted that
// couldn't show that no version needs what r removed: why, and then, what to
// do.
func (r removal) unconfirmed(deleted int, why, then string) error {
	return fmt.Errorf("%s deleted %d object(s), but couldn't confirm that no version needs what it removed: %s\n%s.\n%s",
		r.what, deleted, why, then, rootedUnchecked)
}

// rootedUnchecked is the limit of the check after the deletes that its errors
// state: the v0.58.0 reset stops reading those manifests (#3111).
const rootedUnchecked = "This check doesn't read the manifests a release before v0.44.0 stored under /PREFIX/uploads/ " +
	"(#2141, #3111)."
