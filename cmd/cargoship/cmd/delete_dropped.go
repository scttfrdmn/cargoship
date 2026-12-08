package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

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
}

// planDeleteDrops plans the delete of m, stored as upload uploadID, among
// finals, the final manifests under its prefix. A version of a dataset of
// its own, as the only version of one, drops nothing a delete didn't always
// drop, and nor does one whose every file another version holds or a
// version recorded deleted: nil for each. A dataset's versions are told as
// dataset prune tells them (manifest.DatasetIDOf), and an interrupted
// upload's partial manifest is no version. A version whose chain doesn't
// resolve, as one whose parent was deleted with --allow-dependents, or one
// that links into another dataset (#1615), whose refusal names delete as the
// way out, holds no file a restore can read (resolveEffectiveManifest): its
// delete drops none, and as another version it keeps none.
func planDeleteDrops(ctx context.Context, m *manifest.Manifest, uploadID string, finals []*manifest.Manifest) (*deleteDrops, error) {
	fetch := inMemoryFetch(finals)
	if _, err := manifest.ResolveChain(ctx, m, fetch); err != nil {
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
	var keep []*manifest.Manifest
	for _, v := range finals {
		if v.UploadID == uploadID || datasetOf(v) != dataset {
			continue
		}
		members = append(members, v)
		if _, err := manifest.ResolveChain(ctx, v, fetch); err == nil {
			keep = append(keep, v)
		}
	}
	if len(keep) == 0 {
		return nil, nil
	}
	plan := &manifest.PrunePlan{Keep: keep, Prune: []*manifest.Manifest{m}}
	dropped, err := plan.DroppedPaths(ctx, fetch)
	if err != nil {
		return nil, fmt.Errorf("unable to tell which files the delete of upload %s takes out of its dataset %s, so nothing was deleted: %w",
			uploadID, dataset, err)
	}
	files := plan.UnrecordedDrops(dropped)
	if len(files) == 0 {
		return nil, nil
	}
	d := &deleteDrops{dataset: dataset, uploadID: uploadID, files: files, promised: plan.KeepsDeletedFiles()}
	// The --keep-last of every version but one prunes the oldest. A version
	// whose chain doesn't resolve makes the plan an error, so none is named.
	n := len(members) - 1
	if p, err := manifest.PlanKeepLast(ctx, members, n, fetch); err == nil && len(p.Prune) == 1 && p.Prune[0] == m {
		d.keepLast = n
	}
	return d, nil
}

// report says on w what the delete drops, and whether it is refused for it.
func (d *deleteDrops) report(w io.Writer, allow bool) {
	if d == nil {
		return
	}
	_, _ = fmt.Fprintf(w, "\n⚠️  Upload %s is the last version of dataset %s that holds %d file(s) no other version does, "+
		"and no version recorded deleted: %s. Deleting it takes them out of the backup.\n",
		d.uploadID, d.dataset, len(d.files), namedList(d.files))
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
	if d.keepLast > 0 {
		prune = fmt.Sprintf(", or prune it as the dataset's oldest version: cargoship dataset prune %s --dataset-id %s "+
			"--keep-last %d --allow-dropping-files", pruneURL, d.dataset, d.keepLast)
	}
	return fmt.Errorf("refusing to delete %s: every other version of its dataset, %s, records that its sync doesn't track "+
		"deletes (sync, or ghostship run, without --track-deletes), so a file deleted from the source stays in the backup, "+
		"and this is the last version that holds %d file(s) no other version does and no version recorded deleted: %s. "+
		"Either a later full version left them out, as a full version leaves out the files deleted locally (sync --force "+
		"uploads one, and so do the sync and ghostship cycles that `cargoship dataset prune --help` names), or they are new "+
		"in this version. Restore them from upload %s if they matter; pass --allow-dropping-files to delete it anyway%s",
		d.uploadID, d.dataset, len(d.files), namedList(d.files), d.uploadID, prune)
}

// prefixURL is the S3 URL of prefix in bucket.
func prefixURL(bucket, prefix string) string {
	if p := strings.Trim(prefix, "/"); p != "" {
		return "s3://" + bucket + "/" + p
	}
	return "s3://" + bucket
}
