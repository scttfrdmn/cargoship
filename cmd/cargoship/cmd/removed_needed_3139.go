package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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
type removal struct {
	s3             *s3.Client
	kms            *kms.Client
	bucket, prefix string
	// what names the run in its errors: "the delete of upload X", "the prune
	// of dataset D". by names it in a line: "this delete", "this prune".
	what, by string
	// ids are the versions whose objects it deletes.
	ids []string
	// stranded are the versions the run was let strand (delete
	// --allow-dependents), and unread the manifests it was let go past
	// unread (--allow-unreadable). The check names neither again.
	stranded []string
	unread   []unreadableManifest
}

// deleteRemoval is the removal of delete's upload uploadID under prefix, with
// g, the guard's re-check just before the deletes.
func deleteRemoval(s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, uploadID string, g *deleteGuard) removal {
	return removal{s3: s3Client, kms: kmsClient, bucket: bucket, prefix: prefix,
		what: "the delete of upload " + termsafe.LineFor(termsafe.Stderr(), uploadID), by: "this delete",
		ids: []string{uploadID}, stranded: strandedBy(g), unread: g.unreadable}
}

// strandedBy returns the versions g, a re-check just before the deletes, let
// the delete strand: the ones it names (g.dependents), and each it read that
// builds on one of those, however far down. g names an upload that reuses the
// target's objects, but not the versions built on it, which don't restore
// either. A version stored on one of them after g is no such version, and the
// check after the deletes names it.
func strandedBy(g *deleteGuard) []string {
	out := g.dependents() // a new slice (unionIDs)
	for _, v := range builtOn(g.all, nil, out) {
		if !slices.Contains(out, v.id) {
			out = append(out, v.id)
		}
	}
	return out
}

// pruneRemoval is the removal of the versions plan prunes from dataset
// datasetID under prefix.
func pruneRemoval(s3Client *s3.Client, kmsClient *kms.Client, bucket, prefix, datasetID string,
	plan *manifest.PrunePlan) removal {
	return removal{s3: s3Client, kms: kmsClient, bucket: bucket, prefix: prefix,
		what: "the prune of dataset " + termsafe.LineFor(termsafe.Stderr(), datasetID), by: "this prune",
		ids: uploadIDsOf(plan.Prune)}
}

// neededVersion is a version, or an interrupted upload, listed once the
// deletes are done, that needs what they removed: one whose own entries name
// named of the objects they deleted, and one whose chain runs through on, a
// version they removed, one named, or one the run was let strand.
type neededVersion struct {
	id          string
	on          string
	named       int
	interrupted bool
}

// checked returns failure, how the deletes ended (nil when every one went),
// joined with the errors of a listing of the manifests under the prefix made
// now that S3 has confirmed deleting confirmed: the versions that need what
// was removed (refusal), and why the listing couldn't show there are none
// (unconfirmed). A run that deleted nothing lists nothing.
//
// It reads final and partial manifests, as the guard does (#1625): an
// interrupted upload's resume finishes it on the version its partial
// manifest records. It doesn't read the manifests a release before v0.44.0
// stored under /PREFIX/uploads/ (#2141), which the v0.58.0 reset stops
// reading (#3111).
func (r removal) checked(ctx context.Context, confirmed []string, failure error) error {
	if len(confirmed) == 0 {
		return failure
	}
	ids, interrupted, err := listUploadIDs(ctx, r.s3, r.bucket, r.prefix)
	if err != nil {
		return errors.Join(failure, r.unconfirmed(len(confirmed), fmt.Sprintf("listing the versions under %s again "+
			"failed: %s", r.at(), termsafe.LineFor(termsafe.Stderr(), err.Error())), "Once it lists, run `cargoship "+
			"verify --deep` on the newest version of each dataset there (`cargoship dataset versions` lists them)"))
	}
	finals, unreadable, _ := readFinalManifestSources(ctx, r.s3, r.kms, r.bucket, r.prefix, ids)
	partials, unreadablePartials := readPartialManifests(ctx, r.s3, r.kms, r.bucket, r.prefix, interrupted)
	unreadable = dropDataFilesAtManifestKeys(r.bucket, r.prefix, finals, append(unreadable, unreadablePartials...))
	needs := r.needing(finals, partials, confirmed)
	return errors.Join(failure, r.refusal(len(confirmed), needs), r.unreadableRefusal(len(confirmed), unreadable))
}

// needing returns what needs the removed objects, keys, among finals and
// partials, read from r.prefix, in the order found, leaving out the versions
// r removed, stranded and unread: each whose own entries name one of keys, at
// any key a read of it may find one at (namesAny's rule), then each whose
// chain runs through a removed version, one of those, or one r strands, and
// so on until none is added. A version built on one that needs them needs
// them too, whatever made that one need them.
func (r removal) needing(finals, partials []*manifest.Manifest, keys []string) []neededVersion {
	all := slices.Concat(finals, partials)
	removed := make(map[string]bool, len(keys))
	for _, k := range keys {
		removed[k] = true
	}
	var out []neededVersion
	for _, m := range all {
		if n := namedAmong(m, r.prefix, removed); n > 0 {
			out = append(out, neededVersion{id: m.UploadID, named: n})
		}
	}
	out = builtOn(all, out, slices.Concat(r.ids, r.stranded))
	skip := make(map[string]bool, len(r.ids)+len(r.stranded)+len(r.unread))
	for _, id := range slices.Concat(r.ids, r.stranded) {
		skip[id] = true
	}
	for _, u := range r.unread {
		skip[u.UploadID] = true
	}
	isPartial := make(map[string]bool, len(partials))
	for _, m := range partials {
		isPartial[m.UploadID] = true
	}
	kept := out[:0]
	for _, v := range out {
		if !skip[v.id] {
			v.interrupted = isPartial[v.id]
			kept = append(kept, v)
		}
	}
	return kept
}

// builtOn returns found, with each version among all whose chain runs through
// one of from, or one of found, added after them in the order reached, each
// with on, the version its parent link reaches it from. A version in found
// that is also reached so gets its on too.
func builtOn(all []*manifest.Manifest, found []neededVersion, from []string) []neededVersion {
	children := map[string][]string{}
	for _, m := range all {
		if m.PreviousManifestID != "" {
			children[m.PreviousManifestID] = append(children[m.PreviousManifestID], m.UploadID)
		}
	}
	at := make(map[string]int, len(found))
	queue := slices.Clone(from)
	for i, v := range found {
		at[v.id] = i
		queue = append(queue, v.id)
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		for _, c := range children[id] {
			i, ok := at[c]
			if !ok {
				at[c], i = len(found), len(found)
				found = append(found, neededVersion{id: c})
			}
			if found[i].on == "" {
				found[i].on = id
			}
			queue = append(queue, c)
		}
	}
	return found
}

// namedAmong counts the objects m's own entries name, read from prefix, that
// are in keys, at their key or at another a read of m may find one at
// (manifest.ObjectKeys).
func namedAmong(m *manifest.Manifest, prefix string, keys map[string]bool) int {
	at := manifest.NewObjectKeys(m, prefix)
	n := 0
	for _, k := range manifest.OwnObjectKeys(m, prefix) {
		if keys[k] || slices.ContainsFunc(at.Alternates(k), func(a string) bool { return keys[a] }) {
			n++
		}
	}
	return n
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
			termsafe.LineFor(w, uploadURL(r.bucket, r.prefix, v.id)), r.why(v))
	}
	except := ""
	if len(r.stranded) > 0 {
		except = fmt.Sprintf(", but %s, which --allow-dependents let it strand", linesFor(w, r.stranded))
	}
	return fmt.Errorf("%s deleted %d object(s), but %d version(s) under %s that its checks before the deletes didn't "+
		"name need what it removed:%s\nEvery other version there restores as before%s. Nothing keeps a version from "+
		"being stored while a delete or a prune runs (#3139). What to do:\n"+
		"  1. Now, run `cargoship sync --force` from the dataset's source, with the sync's usual flags (or the "+
		"upload, without --incremental), so later versions don't build on these. Don't resume an interrupted upload "+
		"named here.\n"+
		"  2. Keep the versions named here. Their own objects are still stored, and a full version holds the source "+
		"as it is now, not as they saw it. `cargoship verify --deep` of one that only names objects it removed names "+
		"them, and so the files that don't restore from it; restore and verify refuse one built on a version that is "+
		"gone, as its chain can't be read.\n"+
		"  3. Remove one only once the source or a newer version holds what it stored.\n%s",
		r.what, deleted, len(needs), r.at(), b.String(), except, rootedUnchecked)
}

// why says how v needs what r removed.
func (r removal) why(v neededVersion) string {
	w := termsafe.Stderr()
	var parts []string
	if v.on != "" {
		parts = append(parts, fmt.Sprintf("builds on upload %s, %s", termsafe.LineFor(w, v.on), r.whose(v.on)))
	}
	if v.named > 0 {
		parts = append(parts, fmt.Sprintf("names %d object(s) %s removed", v.named, r.by))
	}
	why := strings.Join(parts, ", and ")
	if v.interrupted {
		return "is an interrupted upload, with a partial manifest only, that " + why +
			": a resume of it would record a version that doesn't restore"
	}
	return why
}

// whose says what upload id, one a needed version builds on, is to r.
func (r removal) whose(id string) string {
	switch {
	case slices.Contains(r.ids, id):
		return "whose objects " + r.by + " removed"
	case slices.Contains(r.stranded, id):
		return "which --allow-dependents let " + r.by + " strand"
	}
	return "which is named here"
}

// unreadableRefusal returns the error that the check after deleted objects
// were deleted couldn't read unreadable, manifests listed then, other than
// those r was let go past, or nil when there are none. A manifest a throttle,
// a KMS failure or a denial keeps from being read is no version that needs
// what was removed, but it may be one, so the check is incomplete.
func (r removal) unreadableRefusal(deleted int, unreadable []unreadableManifest) error {
	unreadable = slices.DeleteFunc(slices.Clone(unreadable), func(u unreadableManifest) bool {
		return slices.ContainsFunc(r.unread, func(o unreadableManifest) bool { return o.UploadID == u.UploadID }) ||
			slices.Contains(r.ids, u.UploadID)
	})
	if len(unreadable) == 0 {
		return nil
	}
	w := termsafe.Stderr()
	var b strings.Builder
	for _, u := range unreadable {
		_, _ = fmt.Fprintf(&b, "\n  - %s (%s): %s", termsafe.LineFor(w, u.UploadID),
			termsafe.LineFor(w, uploadURL(r.bucket, r.prefix, u.UploadID)), termsafe.LineFor(w, fmt.Sprint(u.Err)))
	}
	return r.unconfirmed(deleted, fmt.Sprintf("%d manifest(s) under %s couldn't be read, so any of them may be a "+
		"version or an interrupted upload that needs it:%s", len(unreadable), r.at(), b.String()),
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

// uploadIDsOf returns the upload ID of each of ms, in order.
func uploadIDsOf(ms []*manifest.Manifest) []string {
	ids := make([]string, len(ms))
	for i, m := range ms {
		ids[i] = m.UploadID
	}
	return ids
}
