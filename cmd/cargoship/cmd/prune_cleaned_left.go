package cmd

import (
	"context"
	"io"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunedCleanedLeft is what a prune leaves in the root under the prefix as
// path.Join cleaned it of each version it removes, x/y/uploads/<id>/ under
// x//y, where a direct upload before v0.52.0 stored its files (cleanedLeft),
// in the plan's order, one for each version that has such a root.
//
// #2783, #2832: prune's record counted there only what the version's
// manifest binds (withCleanedCopies(cleanedFilesOf(...))), and anyone who
// may PutObject under the prefix can replace that manifest. A chunked one
// over a direct version's binds none of its files there, so the record
// didn't list the root; a direct one recording one of its files had it
// count that one alone, and in the v0.31.0 to v0.43.x layout, the files in
// the root itself, outside files/, nothing counted the rest; and an object
// stored there once prune had planned was counted for none. Each closed the
// version's entry whole while what the root holds stays billed, named by no
// manifest once prune deletes the version's, which errs low. As delete does
// since #2782, prune binds each such root whole where the version may have
// stored there (cleanedLeft.bound), and names what it leaves there.
type prunedCleanedLeft []cleanedLeft

// listPrunedCleanedLeft lists the root under the prefix cleaned of each
// version plan prunes, read from prefix in bucket (listCleanedLeft):
// deleting is the keys the prune takes, and cleaned what its record binds of
// the versions' manifests there, which says, with the listing, whether a
// version may have stored there (cleanedLeft.stored). all is every manifest
// read there.
//
// The #2854 review, finding 1: what is listed leaves out each object a kept
// version reads (plan.KeepObjectKeys), the copy a resume kept of one
// (manifest.CleanedCopyKey), which prune keeps with it, and each object
// another manifest of all names (keysNotNamedBy). Prune keeps them for that,
// and they were named as Not deleted, "may be another upload's", which they
// aren't. The record counts them left on the pruned version's entry all the
// same, as before #2783 (#1473; #2110, item 1): the kept version's entry
// counts only what it stored itself, so no other entry counts them.
func listPrunedCleanedLeft(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string,
	plan *manifest.PrunePlan, all []*manifest.Manifest, deleting []string, cleaned map[uploadAt]cleanedFiles) prunedCleanedLeft {
	kept := map[string]bool{}
	for k := range plan.KeepObjectKeys {
		kept[k] = true
		if c, _, ok := manifest.CleanedCopyKey(prefix, k); ok {
			kept[c] = true
		}
	}
	var out prunedCleanedLeft
	for _, m := range plan.Prune {
		if m == nil {
			continue
		}
		l := listCleanedLeft(ctx, client, bucket, prefix, m.UploadID, deleting, cleaned)
		if l.root == "" {
			continue
		}
		l.listed = slices.DeleteFunc(keysNotNamedBy(l.listed, all, plan.Prune, prefix), func(k string) bool { return kept[k] })
		out = append(out, l.leaving(deleting))
	}
	return out
}

// leaving is p, each of its keys those it listed that deleting, the keys the
// prune takes, doesn't hold (cleanedLeft.leaving).
func (p prunedCleanedLeft) leaving(deleting []string) prunedCleanedLeft {
	out := make(prunedCleanedLeft, len(p))
	for i, l := range p {
		out[i] = l.leaving(deleting)
	}
	return out
}

// print says on w what p leaves stored and billed in bucket, for versions
// read from prefix (cleanedLeft.printBy), but the keys of said, which
// another line of the prune's plan names as kept, for a reason of its own
// (cleanedLeft.saidElsewhere): each object is named once.
func (p prunedCleanedLeft) print(w io.Writer, bucket, prefix string, said ...[]string) {
	for _, l := range p {
		l.saidElsewhere(said...).printBy(w, bucket, prefix, "prune")
	}
}

// bound is cleaned with the root of each version of p bound whole where the
// version may have stored there (cleanedLeft.bound), for the prune's record.
func (p prunedCleanedLeft) bound(cleaned map[uploadAt]cleanedFiles, prefix string) map[uploadAt]cleanedFiles {
	for _, l := range p {
		cleaned = l.bound(cleaned, prefix, l.at.id)
	}
	return cleaned
}
