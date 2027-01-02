package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// preFloorCounts ends the reason an upload is held while the trees where a
// release before v0.58.0 stored its location's uploads hold an object, or
// can't be looked in.
const preFloorCounts = ": reconcile counts none of its data, and closes none of its entries, since a count " +
	"without what is stored there would book it as deleted"

// holdPreFloorRoots holds, of open, the uploads of the entries recorded open
// at prefix in bucket, each that no hold before it holds, when a tree where
// a release before v0.58.0 stored the uploads of prefix, and where no
// release since reads one (manifest.PreFloorTrees), holds an object, or S3
// denied the look in one (#3167). Such a release's entries are open in the
// budget store still, which the format floor doesn't mark, and its upload's
// objects are there, where no listing of the location counts them: a count
// of the rest closed the entry as gone, or booked them as deleted. Nothing
// there is read. An upload held is unmeasured (ListedUpload.Unmeasured), so
// its entries stay open as they are, and the run says why on stderr, once,
// in the floor's terms. The look is one LIST of one key in each tree, made
// only when an upload is open there; one that fails another way is an
// error.
func holdPreFloorRoots(ctx context.Context, c reconcileClient, stderr io.Writer, bucket, prefix string, open []string,
	uploads map[string]cost.ListedUpload) error {
	judged := slices.DeleteFunc(slices.Clone(open), func(id string) bool {
		return uploads[id].Unmeasured != "" || !manifest.IsUploadIDSegment(id)
	})
	if len(judged) == 0 {
		return nil
	}
	r := manifest.CheckPreFloor(ctx, c, bucket, prefix, "")
	if r.Err != nil {
		return r.Err
	}
	held := r.Held()
	if held == "" {
		return nil
	}
	for _, id := range judged {
		u := uploads[id]
		u.Data, u.Rebalance, u.Small, u.Within = nil, nil, nil, nil // #2275: Small counts Data's classes
		u.Unmeasured = held + preFloorCounts
		uploads[id] = u
	}
	if stderr != nil {
		_, _ = fmt.Fprintf(stderr, "warning: %s, so the entries of the %d upload%s open at %q stay open as they "+
			"are, none counted, on this run\n", held, len(judged), plural(len(judged), "", "s"),
			cost.UploadLocation(bucket, prefix))
	}
	return nil
}
