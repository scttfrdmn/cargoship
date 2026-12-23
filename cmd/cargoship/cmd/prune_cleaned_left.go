package cmd

import (
	"context"
	"io"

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

// listPrunedCleanedLeft lists the root under the prefix cleaned of each of
// prune, the versions a prune removes, read from prefix in bucket
// (listCleanedLeft): deleting is the keys the prune takes, and cleaned what
// its record binds of the versions' manifests there, which says, with the
// listing, whether a version may have stored there (cleanedLeft.stored).
func listPrunedCleanedLeft(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string,
	prune []*manifest.Manifest, deleting []string, cleaned map[uploadAt]cleanedFiles) prunedCleanedLeft {
	var out prunedCleanedLeft
	for _, m := range prune {
		if m == nil {
			continue
		}
		if l := listCleanedLeft(ctx, client, bucket, prefix, m.UploadID, deleting, cleaned); l.root != "" {
			out = append(out, l)
		}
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
