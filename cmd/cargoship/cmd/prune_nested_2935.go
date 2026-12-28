package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunedNested is what a prune found of the upload roots nested in the roots
// of the versions it removes (nestedUploads, #2935): what it deletes touches
// (touched), and how it refuses that.
type prunedNested struct {
	*nestedUploads
	touched           nestedTouched
	bucket, datasetID string
	names             map[string]bool // what the dataset's versions' manifests name
	allow             bool            // --allow-nested-uploads
}

// lookForPrunedNested looks for what deletionKeys, what a prune of dataset
// datasetID under prefix in bucket by plan deletes, touch of the upload roots
// nested in the pruned versions' roots, as nestedUploads.look does: it lists
// each of those roots an object it deletes is in, and their multipart
// uploads. A listing that fails refuses the prune, unless allow
// (--allow-nested-uploads), with which it is said on errW.
func lookForPrunedNested(ctx context.Context, errW io.Writer, client nestedListAPI, bucket, prefix, datasetID string,
	plan *manifest.PrunePlan, deletionKeys []string, allow bool) (*prunedNested, error) {
	p := &prunedNested{nestedUploads: newNestedUploads(prefix, deletionKeys, prunedOwnRoots(prefix, plan)), bucket: bucket,
		datasetID: datasetID, names: map[string]bool{}, allow: allow}
	for _, m := range slices.Concat(plan.Prune, plan.Keep) {
		if m != nil {
			namedKeysOf(m, prefix, func(k string) { p.names[k] = true })
		}
	}
	if err := p.look(ctx, client, bucket, deletionKeys, nil, nestedSeen{}, false); err != nil {
		if !allow {
			return nil, fmt.Errorf("refusing to prune dataset %s, so nothing was changed: unable to look for an upload stored "+
				"inside the roots of the versions it removes (%s): %w (--%s prunes without looking)", datasetID,
				nestedUploadsIssue, err, allowNestedUploadsFlag)
		}
		_, _ = fmt.Fprintf(errW, "⚠️  Unable to look for an upload stored inside the roots of the versions it removes, "+
			"which --%s prunes with them: %v\n", allowNestedUploadsFlag, err)
	}
	p.touched = p.touching(deletionKeys)
	return p, nil
}

// lookAgain looks again, just before the deletes of deletionKeys, in each
// nested root one of them is in, and at the multipart uploads of the roots
// they are in, as nestedUploads.look does with again.
func (p *prunedNested) lookAgain(ctx context.Context, errW io.Writer, client nestedListAPI, deletionKeys []string) error {
	if err := p.look(ctx, client, p.bucket, deletionKeys, nil, nestedSeen{}, true); err != nil {
		if !p.allow {
			return fmt.Errorf("refusing to prune dataset %s, so nothing was deleted (the compacted versions are valid): "+
				"unable to look again for an upload stored inside the roots of the versions it removes (%s): %w (--%s "+
				"prunes without looking)", p.datasetID, nestedUploadsIssue, err, allowNestedUploadsFlag)
		}
		_, _ = fmt.Fprintf(errW, "⚠️  Unable to look again for an upload stored inside the roots of the versions it "+
			"removes, which --%s prunes with them: %v\n", allowNestedUploadsFlag, err)
	}
	p.touched = p.touching(deletionKeys)
	return nil
}

// refusal is the prune's refusal over p.touched, changed saying what it
// left as it was; nil with --allow-nested-uploads, or when it touches none.
func (p *prunedNested) refusal(changed string) error {
	if p.allow {
		return nil
	}
	return p.touched.refusal(p.bucket, fmt.Sprintf("refusing to prune dataset %s, so %s", p.datasetID, changed),
		"dataset "+p.datasetID+"'s", func(k string) bool { return p.names[k] })
}

// prunedOwnRoots returns the roots of the versions plan prunes, read under
// prefix, that prune takes as theirs: each one's upload roots, in both
// spellings, its root under the prefix as path.Join cleaned it, and its
// rooted roots (manifest.RootedUploadRoots).
func prunedOwnRoots(prefix string, plan *manifest.PrunePlan) []string {
	var roots []string
	for _, m := range plan.Prune {
		if m == nil {
			continue
		}
		roots = append(roots, uploadRoots(prefix, m.UploadID)...)
		if c := cleanedUploadRoot(prefix, m.UploadID); c != "" {
			roots = append(roots, c)
		}
		roots = append(roots, manifest.RootedUploadRoots(m)...)
	}
	return roots
}
