package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"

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
type prunedCleanedLeft []prunedLeft

// prunedLeft is the cleanedLeft of a version a prune removes, its listing
// without what named holds, the objects there that another manifest names or
// a kept version reads, which prune keeps (listPrunedCleanedLeft): each with
// the uploads that name it, in order.
type prunedLeft struct {
	cleanedLeft
	named map[string][]string
}

// listPrunedCleanedLeft lists the root under the prefix cleaned of each
// version plan prunes, read from prefix in bucket (listCleanedLeft):
// deleting is the keys the prune takes, and cleaned what its record binds of
// the versions' manifests there, which says, with the listing, whether a
// version may have stored there (cleanedLeft.stored). all is every manifest
// read there.
//
// The #2854 review, finding 1: what is listed as Not deleted leaves out each
// object a kept version reads (plan.KeepObjectKeys), the copy a resume kept
// of one (manifest.CleanedCopyKey), which prune keeps with it, and each
// object another manifest of all names (keysNotNamedBy). Prune keeps them
// for that, and they were named as Not deleted, "may be another upload's",
// which they aren't. The record counts them left on the pruned version's
// entry, as it counts every object in the root (cleanedLeft.bound). Of
// them, what the version's manifest records was counted so before #2783 too
// (#1473; #2110, item 1): the kept version's entry counts only what it
// stored itself, so no other entry counts them. Round 2: so they are said,
// by the uploads that name them (named, printNamedElsewhere). Left out, a
// manifest anyone may write under the prefix, over a kept version's, hid
// what keeps the entry open.
func listPrunedCleanedLeft(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string,
	plan *manifest.PrunePlan, all []*manifest.Manifest, deleting []string, cleaned map[uploadAt]cleanedFiles) prunedCleanedLeft {
	var out prunedCleanedLeft
	for _, m := range plan.Prune {
		if m == nil {
			continue
		}
		l := listCleanedLeft(ctx, client, bucket, prefix, m.UploadID, deleting, cleaned)
		if l.root == "" {
			continue
		}
		named := namedByOthers(l.listed, plan, all, prefix)
		l.listed = slices.DeleteFunc(l.listed, func(k string) bool { return named[k] != nil })
		out = append(out, prunedLeft{cleanedLeft: l.leaving(deleting), named: named})
	}
	return out
}

// namedByOthers is, of keys, each that a version plan keeps reads
// (plan.KeptBy), with the copy a resume kept of such a file
// (manifest.CleanedCopyKey), or that a manifest of all names that plan
// doesn't prune (namedKeysOf), with the uploads that do, sorted.
func namedByOthers(keys []string, plan *manifest.PrunePlan, all []*manifest.Manifest, prefix string) map[string][]string {
	want := make(map[string]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	by := map[string][]string{}
	add := func(k, id string) {
		if want[k] && !slices.Contains(by[k], id) {
			by[k] = append(by[k], id)
		}
	}
	for k := range plan.KeepObjectKeys {
		for _, id := range plan.KeptBy(k) {
			add(k, id)
			if c, _, ok := manifest.CleanedCopyKey(prefix, k); ok {
				add(c, id)
			}
		}
	}
	pruned := make(map[string]bool, len(plan.Prune))
	for _, m := range plan.Prune {
		if m != nil {
			pruned[m.UploadID] = true
		}
	}
	for _, m := range all {
		if m != nil && !pruned[m.UploadID] {
			namedKeysOf(m, prefix, func(k string) { add(k, m.UploadID) })
		}
	}
	for _, ids := range by {
		slices.Sort(ids)
	}
	return by
}

// leaving is p, each of its keys those it listed that deleting, the keys the
// prune takes, doesn't hold (cleanedLeft.leaving).
func (p prunedCleanedLeft) leaving(deleting []string) prunedCleanedLeft {
	out := make(prunedCleanedLeft, len(p))
	for i, l := range p {
		out[i] = prunedLeft{cleanedLeft: l.leaving(deleting), named: l.named}
	}
	return out
}

// print says on w what p leaves stored and billed in bucket, for versions
// read from prefix (cleanedLeft.printBy), but the keys of said, which
// another line of the prune's plan names as kept, for a reason of its own
// (cleanedLeft.saidElsewhere): each object is named once. And what another
// manifest names there (printNamedElsewhere).
func (p prunedCleanedLeft) print(w io.Writer, bucket, prefix string, said ...[]string) {
	drop := map[string]bool{}
	for _, ks := range said {
		for _, k := range ks {
			drop[k] = true
		}
	}
	for _, l := range p {
		l.saidElsewhere(said...).printBy(w, bucket, prefix, "prune")
		l.printNamedElsewhere(w, bucket, drop)
	}
}

// printNamedElsewhere says on w how many objects, and what size, l's root in
// bucket holds that another manifest names or a kept version reads (named),
// which prune keeps, but those of said, which another line names, and by
// which uploads, at most three of them by ID: the budget store's record
// counts them on the pruned version's entry while they stay (#2854 review,
// round 2). The root and the IDs are what anyone who may PutObject under the
// prefix chose, so each is written as terminalSafe writes it.
func (l prunedLeft) printNamedElsewhere(w io.Writer, bucket string, said map[string]bool) {
	n, size, by := 0, int64(0), []string{}
	for k, ids := range l.named {
		if said[k] {
			continue
		}
		n, size = n+1, size+l.objects[k].size
		for _, id := range ids {
			if !slices.Contains(by, id) {
				by = append(by, id)
			}
		}
	}
	if n == 0 {
		return
	}
	slices.Sort(by)
	names := make([]string, 0, min(len(by), 3))
	for _, id := range by[:min(len(by), 3)] {
		names = append(names, terminalSafe(id))
	}
	who := "upload " + names[0]
	if len(by) > 1 {
		who = "uploads " + strings.Join(names, ", ")
	}
	if more := len(by) - len(names); more > 0 {
		who += fmt.Sprintf(", +%d more", more)
	}
	_, _ = fmt.Fprintf(w, "   Still named:      %d object(s) (%s) in s3://%s/%s stay, named by %s; with a budget store, they "+
		"count on upload %s's entry while they stay\n", n, humanize.Bytes(uint64(size)), terminalSafe(bucket), terminalSafe(l.root),
		who, terminalSafe(l.at.id))
}

// bound is cleaned with the root of each version of p bound whole where the
// version may have stored there (cleanedLeft.bound), for the prune's record.
func (p prunedCleanedLeft) bound(cleaned map[uploadAt]cleanedFiles, prefix string) map[uploadAt]cleanedFiles {
	for _, l := range p {
		cleaned = l.bound(cleaned, prefix, l.at.id)
	}
	return cleaned
}
