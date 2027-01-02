package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// deleteDrops is what a delete of a version takes out of its dataset
// (#1891): the files the version holds that no other version of the dataset
// does and no version recorded deleted. It is planned as dataset prune plans
// a pruned version (manifest.PrunePlan), with the deleted version the only
// one pruned and every other version of its dataset kept.
type deleteDrops struct {
	dataset  string
	uploadID string
	// files are the paths, sorted (PrunePlan.UnrecordedDrops).
	files []string
	// promised is whether every other version records that its sync doesn't
	// track deletes (PrunePlan.KeepsDeletedFiles): the dataset promises that a
	// file deleted from the source stays in the backup, so the delete is
	// refused unless --allow-dropping-files.
	promised bool
	// keepLast is the --keep-last of a dataset prune that removes this
	// version alone, or 0 when none does.
	keepLast int
	// pinsUnread is why the backups beside the dataset's versions, which
	// say whether that prune keeps this version (#2802), couldn't be read,
	// or nil: then no prune is named, and the refusal says why.
	pinsUnread error
	// unreadable is the upload whose manifest couldn't be read that the
	// version's chain runs through (--allow-unreadable), so what it drops
	// can't be told (#1891 review round 2), or "".
	unreadable string
	// unreadableRefused is whether the format floor refused that manifest
	// (floor.Refused), whose way on is its refusal's, not to fix the
	// access (#3166 review round 10, rule H).
	unreadableRefused bool
	// unreadKept are the kept versions of the dataset whose chains run
	// through a manifest that couldn't be read (--allow-unreadable). Each is
	// counted as holding none of the files, so files it may hold are among
	// them (#1742, the #1988 review).
	unreadKept []unreadKept
}

// unreadKept is a kept version, uploadID, whose chain runs through upload
// through, whose manifest couldn't be read.
type unreadKept struct {
	uploadID, through string
}

// backupPinsOf reads, by upload ID, the versions among g's final manifests
// that a pending backup beside any of from, versions of a dataset, builds
// on (backupChains): those a dataset prune keeps for a compaction that may
// still be undone (#2802).
type backupPinsOf func(ctx context.Context, g *deleteGuard, from []*manifest.Manifest) (map[string]backupPin, error)

// deletePins is the backupPinsOf of a delete under prefix in bucket, or nil
// when allow (--allow-dropping-files): only the refusal that flag lifts
// names a prune (deleteDrops.refusal).
func deletePins(s3Client *s3.Client, bucket, prefix string, allow bool) backupPinsOf {
	if allow {
		return nil
	}
	return func(ctx context.Context, g *deleteGuard, from []*manifest.Manifest) (map[string]backupPin, error) {
		return backupChains(ctx, s3Client, bucket, prefix, from, byUploadID(g.finals), g.sources, nil)
	}
}

// planDeleteDrops plans the delete of m, stored as upload uploadID under
// prefix, which removes the objects at keys, among g's final manifests. A
// version of a dataset of its own, as the only version of one, drops nothing
// a delete didn't always drop, and nor does one whose every file another
// version holds or a version recorded deleted: nil for each. A dataset's
// versions are told as dataset prune tells them (manifest.DatasetIDOf), and
// an interrupted upload's partial manifest is no version. A version whose
// chain doesn't resolve, as one whose parent was deleted with
// --allow-dependents, or one that links into another dataset (#1615), whose
// refusal names delete as the way out, holds no file a restore can read
// (resolveEffectiveManifest): its delete drops none, and as another version
// it keeps none. When its chain runs through a manifest that couldn't be
// read, what it drops can't be told, and the plan says so.
//
// #1891 review round 2: the other versions are resolved without m, so one
// whose chain passes through m keeps no file, as after the delete it holds
// none a restore can read, and an entry that names an object the delete
// removes keeps none (manifest.DroppedPathsByEntries). The plan reads each
// version's entries once.
//
// #2802: the --keep-last its refusal names is of the prune that keeps the
// versions a compaction's backup builds on, as dataset prune does
// (manifest.KeepLastOf). None is named when a backup pins m, which such a
// prune keeps. pinsOf reads them, only for a refusal that names one; nil
// reads none. #2824 review round 1: when they can't be read, as S3 refuses
// a read or a backup is in an archive storage class, none is named either,
// and the refusal, which lists the files as before, says why.
func planDeleteDrops(ctx context.Context, m *manifest.Manifest, uploadID string, g *deleteGuard, prefix string,
	keys []string, pinsOf backupPinsOf) (*deleteDrops, error) {
	fetch := inMemoryFetch(g.finals)
	if _, err := manifest.ResolveChain(ctx, m, fetch); err != nil {
		if id := unreadableAncestor(m, g); id != "" {
			return &deleteDrops{uploadID: uploadID, unreadable: id, unreadableRefused: g.refusedByFloor(id)}, nil
		}
		return nil, nil
	}
	datasetOf := func(v *manifest.Manifest) string {
		id, err := manifest.DatasetIDOf(ctx, v, fetch)
		if err != nil {
			return v.UploadID
		}
		return id
	}
	dataset := datasetOf(m)
	members := []*manifest.Manifest{m} // as dataset prune counts them
	var keep, others []*manifest.Manifest
	for _, v := range g.finals {
		if v.UploadID == uploadID {
			continue
		}
		others = append(others, v)
		if datasetOf(v) == dataset {
			members = append(members, v)
			keep = append(keep, v)
		}
	}
	if len(keep) == 0 {
		return nil, nil
	}
	plan := &manifest.PrunePlan{Keep: keep, Prune: []*manifest.Manifest{m}}
	dropped, err := plan.DroppedPathsByEntries(ctx, inMemoryFetch(others), removedBy(prefix, keys))
	if err != nil {
		return nil, fmt.Errorf("unable to tell which files the delete of upload %s takes out of its dataset %s, so nothing was deleted: %w",
			uploadID, printable(dataset), err)
	}
	files := plan.UnrecordedDrops(dropped)
	if len(files) == 0 {
		return nil, nil
	}
	// #1742 (the #1988 review): a kept version whose chain can't be read
	// keeps none of the files. That errs on the side of naming them, so the
	// plan says which version it couldn't read.
	var unread []unreadKept
	for _, v := range keep {
		if id := unreadableAncestor(v, g); id != "" {
			unread = append(unread, unreadKept{uploadID: v.UploadID, through: id})
		}
	}
	promised := plan.KeepsDeletedFiles()
	keepLast := manifest.KeepLastOf(ctx, members, m, fetch)
	var pinsUnread error
	if keepLast > 0 && promised && pinsOf != nil {
		if pins, err := pinsOf(ctx, g, keep); err != nil {
			keepLast, pinsUnread = 0, err
		} else {
			keepLast = manifest.KeepLastOf(ctx, members, m, fetch, slices.Sorted(maps.Keys(pins))...)
		}
	}
	return &deleteDrops{dataset: dataset, uploadID: uploadID, files: files, promised: promised,
		keepLast: keepLast, pinsUnread: pinsUnread, unreadKept: unread}, nil
}

// refusedByFloor reports whether the format floor refused the manifest of
// upload id, one of g's unreadable ones (floor.Refused).
func (g *deleteGuard) refusedByFloor(id string) bool {
	for _, u := range g.unreadable {
		if u.UploadID == id {
			return floor.Refused(u.Err)
		}
	}
	return false
}

// unreadableAncestor returns the upload among g's unreadable manifests that
// m's chain reaches, through g's final manifests, or "".
func unreadableAncestor(m *manifest.Manifest, g *deleteGuard) string {
	byID := make(map[string]*manifest.Manifest, len(g.finals))
	for _, v := range g.finals {
		byID[v.UploadID] = v
	}
	seen := map[string]bool{}
	for cur := m; cur.PreviousManifestID != "" && !seen[cur.UploadID]; {
		seen[cur.UploadID] = true
		id := cur.PreviousManifestID
		if slices.ContainsFunc(g.unreadable, func(u unreadableManifest) bool { return u.UploadID == id }) {
			return id
		}
		next, ok := byID[id]
		if !ok {
			return ""
		}
		cur = next
	}
	return ""
}

// removedBy returns whether an entry of a manifest read from prefix names an
// object at one of keys, which the delete removes, at its key or one of its
// Alternates, as ReferencingUploads finds a version that names one; nil when
// keys is empty.
func removedBy(prefix string, keys []string) func(*manifest.Manifest, *manifest.FileEntry) bool {
	if len(keys) == 0 {
		return nil
	}
	gone := make(map[string]bool, len(keys))
	for _, k := range keys {
		gone[k] = true
	}
	at := map[*manifest.Manifest]*manifest.ObjectKeys{}
	return func(m *manifest.Manifest, f *manifest.FileEntry) bool {
		k, ok := at[m]
		if !ok {
			k = manifest.NewObjectKeys(m, prefix)
			at[m] = k
		}
		key := k.Key(f.S3Key)
		return gone[key] || slices.ContainsFunc(k.Alternates(key), func(alt string) bool { return gone[alt] })
	}
}

// dropsBeforeThePrompt plans the delete's drops (planDeleteDrops) and says
// on w what they are.
func dropsBeforeThePrompt(ctx context.Context, w io.Writer, m *manifest.Manifest, uploadID string, g *deleteGuard,
	prefix string, keys []string, allow bool, pinsOf backupPinsOf) (*deleteDrops, error) {
	d, err := planDeleteDrops(ctx, m, uploadID, g, prefix, keys, pinsOf)
	if err != nil {
		return nil, err
	}
	d.report(w, allow)
	return d, nil
}

// dropsAfterThePrompt plans the delete's drops again, among g, the uploads
// re-listed just before the delete, as #1025 re-checks the dependents: a
// version written while the prompt waited may leave out what this one
// holds, as a sync --force does. It returns the refusal, which says it was
// found re-checking, and says on w what the delete drops when the plan
// names a file before, the plan made before the prompt, didn't.
func dropsAfterThePrompt(ctx context.Context, w io.Writer, m *manifest.Manifest, uploadID string, g *deleteGuard,
	prefix string, keys []string, before *deleteDrops, pruneURL string, allow bool, pinsOf backupPinsOf) error {
	now, err := planDeleteDrops(ctx, m, uploadID, g, prefix, keys, pinsOf)
	if err != nil {
		return err
	}
	if err := now.refusal(pruneURL, allow); err != nil {
		now.report(w, allow)
		return fmt.Errorf("%w (found re-checking just before the delete: the uploads here changed while it waited for confirmation)", err)
	}
	if now.namesMoreThan(before) {
		_, _ = fmt.Fprintln(w, "\nFound re-checking just before the delete: the uploads here changed while it waited for confirmation.")
		now.report(w, allow)
	}
	return nil
}

// namesMoreThan reports whether d names a file, or a manifest it couldn't
// read, that before doesn't.
func (d *deleteDrops) namesMoreThan(before *deleteDrops) bool {
	switch {
	case d == nil:
		return false
	case before == nil:
		return true
	case d.unreadable != "" && d.unreadable != before.unreadable:
		return true
	}
	return slices.ContainsFunc(d.files, func(f string) bool { return !slices.Contains(before.files, f) })
}

// report says on w what the delete drops, and whether it is refused for it.
func (d *deleteDrops) report(w io.Writer, allow bool) {
	if d == nil {
		return
	}
	if d.unreadable != "" {
		fix := ", or fix access to that manifest and retry"
		if d.unreadableRefused { // #3166 review round 10, rule H: its refusal, in the guard's, gives the way on
			fix = ""
		}
		_, _ = fmt.Fprintf(w, "\n⚠️  Which files deleting upload %s takes out of its dataset can't be told: its version chain "+
			"runs through upload %s, whose manifest couldn't be read (--allow-unreadable). Restore what you need from "+
			"upload %s first%s.\n", d.uploadID, printable(d.unreadable), d.uploadID, fix)
		return
	}
	_, _ = fmt.Fprintf(w, "\n⚠️  Upload %s is the last version of dataset %s that holds %d file(s) no other version holds without it, "+
		"and no version recorded deleted: %s. Deleting it takes them out of the backup.\n",
		d.uploadID, printable(d.dataset), len(d.files), printableList(d.files))
	for _, u := range d.unreadKept {
		_, _ = fmt.Fprintf(w, "   Upload %s, a version of the dataset, is counted as holding none of them: its version chain "+
			"runs through upload %s, whose manifest couldn't be read (--allow-unreadable).\n", printable(u.uploadID),
			printable(u.through))
	}
	switch {
	case !d.promised:
	case allow:
		_, _ = fmt.Fprintln(w, "   --allow-dropping-files set: proceeding anyway, though the dataset's syncs don't track deletes.")
	default:
		_, _ = fmt.Fprintln(w, "   The dataset's other versions record that their syncs don't track deletes, so the delete is "+
			"refused without --allow-dropping-files.")
	}
}

// refusal returns the error that stops the delete, or nil when the dataset
// makes no promise to keep the files, or allow (--allow-dropping-files).
// pruneURL is the prefix's S3 URL, for the dataset prune that removes the
// version alone.
func (d *deleteDrops) refusal(pruneURL string, allow bool) error {
	if d == nil || !d.promised || allow {
		return nil
	}
	prune := ""
	// #2387: a dataset ID made printable is another dataset's, so a command
	// that names one isn't offered. One that is printable is quoted for a
	// shell (#2388 review): a manifest's writer records whatever ID it is
	// given, and one a shell splits names another dataset, or a command.
	if d.keepLast > 0 && printable(d.dataset) == d.dataset {
		prune = fmt.Sprintf(", or prune it as the dataset's oldest version: cargoship dataset prune %s --dataset-id %s "+
			"--keep-last %d --allow-dropping-files", shellArg(pruneURL), shellArg(d.dataset), d.keepLast)
	}
	if d.pinsUnread != nil {
		prune = fmt.Sprintf(" (no dataset prune is named: the backups beside the dataset's versions, which say whether "+
			"one removes this version alone, couldn't be read: %s)", terminalSafe(d.pinsUnread.Error()))
	}
	return fmt.Errorf("refusing to delete %s: every other version of its dataset (dataset ID %s) records that its writer "+
		"doesn't track deletes (an upload, or a sync or ghostship run without --track-deletes), so a file deleted from the "+
		"source stays "+
		"in the backup, and this is the last version that holds %d file(s) no other version holds without it and no version recorded "+
		"deleted: %s%s. Either a later full version left them out, as a full version leaves out the files deleted locally "+
		"(sync --force uploads one, and so do the sync and ghostship cycles that `cargoship dataset prune --help` names), "+
		"or they are new in this version. Restore them from upload %s if they matter; pass --allow-dropping-files to "+
		"delete it anyway%s", d.uploadID, printable(d.dataset), len(d.files), printableList(d.files), d.unreadNote(), d.uploadID,
		prune)
}

// unreadNote names, for the refusal, the kept versions counted as holding
// none of the files because their chains can't be read, or is "".
func (d *deleteDrops) unreadNote() string {
	if len(d.unreadKept) == 0 {
		return ""
	}
	parts := make([]string, len(d.unreadKept))
	for i, u := range d.unreadKept {
		parts[i] = fmt.Sprintf("upload %s, through upload %s", printable(u.uploadID), printable(u.through))
	}
	return " (a kept version whose chain runs through a manifest that couldn't be read is counted as holding none of them: " +
		strings.Join(parts, "; ") + ")"
}

// prefixURL is the S3 URL of prefix in bucket.
func prefixURL(bucket, prefix string) string {
	if p := strings.Trim(prefix, "/"); p != "" {
		return "s3://" + bucket + "/" + p
	}
	return "s3://" + bucket
}
