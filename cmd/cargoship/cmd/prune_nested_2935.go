package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/s3"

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
	kept              map[string]bool // what names holds that it doesn't delete (#3166 review round 15)
	allow             bool            // --allow-nested-uploads
	// #3166 review round 11, rule A: the reader of the manifests in the
	// nested roots touched, and what it judged of them (nestedFloor): a
	// later release's refuses the prune whatever the flags, and, round 12,
	// one it can't read refuses it too, as prune has no --allow-unreadable.
	floor  *nestedFloor
	judged nestedJudged
	// #3186: the locks of runs it takes (lock): of the versions whose
	// manifests it removes or stores again, versions, and of the nested
	// uploads it deletes with them.
	errW     io.Writer // the prune's warnings
	dryRun   bool
	versions map[string]string // each such version's ID to what the prune does to it (lockedVersions)
	locks    *deleteLocks
}

// lookForPrunedNested looks for what deletionKeys, what a prune of dataset
// datasetID under prefix in bucket by plan deletes, touch of the upload roots
// nested in the pruned versions' roots, as nestedUploads.lookObjects does:
// it lists each of those roots an object it deletes is in. Not their
// multipart uploads: prune aborts none, and one marks no root that holds an
// object prune deletes of another upload's (lookMultiparts), so prune needs
// no s3:ListBucketMultipartUploads for it. A listing that fails refuses the
// prune whatever its flags (#3166 review round 12: --allow-nested-uploads
// went on past it, and pruned what it couldn't see, a later release's
// too); a dry run (dryRun) says it on errW, as it says a failed listing of
// a pruned version's root, and goes on.
func lookForPrunedNested(ctx context.Context, errW io.Writer, client s3.ListObjectsV2APIClient, read *nestedFloor, bucket,
	prefix, datasetID string, plan *manifest.PrunePlan, deletionKeys []string, allow, dryRun bool) (*prunedNested, error) {
	p := &prunedNested{nestedUploads: newNestedUploads(prefix, deletionKeys, prunedOwnRoots(prefix, plan)), bucket: bucket,
		datasetID: datasetID, names: map[string]bool{}, kept: map[string]bool{}, allow: allow, errW: errW, dryRun: dryRun,
		versions: lockedVersions(plan), floor: read}
	for _, m := range slices.Concat(plan.Prune, plan.Keep) {
		if m != nil {
			namedKeysOf(m, prefix, func(k string) { p.names[k] = true })
		}
	}
	// #3166 review round 15: what a version names that the prune doesn't
	// delete, a version it keeps reads, through its parent's too.
	for k := range p.names {
		p.kept[k] = true
	}
	for _, k := range deletionKeys {
		delete(p.kept, k)
	}
	// #2964: a file under a nested root's files/ that none of the dataset's
	// versions names marks the root. Round 1: whatever names it, unless the
	// root is in a pruned direct version's files/, where its tree is.
	p.named = func(k string) bool { return p.names[k] }
	for _, m := range plan.Prune {
		if m != nil && filesTree(m) {
			p.addTrees(prunedVersionRoots(prefix, m)...)
		}
	}
	if err := p.lookObjects(ctx, client, bucket, deletionKeys, nestedSeen{}, false); err != nil {
		if !dryRun {
			return nil, fmt.Errorf("refusing to prune dataset %s, so nothing was changed: unable to look for an upload stored "+
				"inside the roots of the versions it removes (%s): %w. %s", datasetID, nestedUploadsIssue, err,
				nestedLookWay(true, bucket, err))
		}
		_, _ = fmt.Fprintf(errW, "⚠️  Unable to look for an upload stored inside the roots of the versions it "+
			"removes (%s): %v. The prune refuses unless it can, whatever its flags, --%s included: %s\n",
			nestedUploadsIssue, err, allowNestedUploadsFlag, nestedWayOn(true, bucket, err))
	}
	p.touched = p.touching(deletionKeys)
	p.judged = p.floor.judge(ctx, p.touched)
	return p, nil
}

// lookAgain looks again, just before the deletes of deletionKeys, in each
// nested root one of them is in, as nestedUploads.lookObjects does with
// again.
func (p *prunedNested) lookAgain(ctx context.Context, errW io.Writer, client s3.ListObjectsV2APIClient,
	deletionKeys []string) error {
	if err := p.lookObjects(ctx, client, p.bucket, deletionKeys, nestedSeen{}, true); err != nil {
		return fmt.Errorf("refusing to prune dataset %s, so nothing was deleted (the compacted versions are valid): "+
			"unable to look again for an upload stored inside the roots of the versions it removes (%s): %w. %s",
			p.datasetID, nestedUploadsIssue, err, nestedLookWay(true, p.bucket, err))
	}
	p.touched = p.touching(deletionKeys)
	p.judged = p.floor.judge(ctx, p.touched)
	return nil
}

// refusal is the prune's refusal over p.touched, changed saying what it
// left as it was; nil when it touches none, or with --allow-nested-uploads
// once it judged the manifest of each root it touches.
// #3166 review round 11: a nested root whose manifest a later release wrote
// refuses it whatever the flags (nestedLaterRefusal). Round 12: and, with
// --allow-nested-uploads, one whose manifest it couldn't read, as prune has
// no --allow-unreadable (nestedUnreadableRefusal). Round 13: one read whole
// that isn't a manifest gives the delete that deletes it first, as no grant
// or retry reads it; round 14, once an upgrade, as it may be a later
// release's (nestedNotJudgedWay).
func (p *prunedNested) refusal(changed string) error {
	refusing := fmt.Sprintf("refusing to prune dataset %s, so %s", p.datasetID, changed)
	if err := nestedLaterRefusal(refusing, p.judged.later); err != nil {
		return err
	}
	if !p.allow {
		return p.touched.refusal(p.bucket, refusing, "dataset "+p.datasetID+"'s", p.named)
	}
	return nestedUnreadableRefusal(refusing, true, p.bucket, p.judged.unreadable, p.keeps)
}

// keeps says whether a version names key k that the prune doesn't delete,
// as a version it keeps reads it.
func (p *prunedNested) keeps(k string) bool { return p.kept[k] }

// prunedOwnRoots returns the roots of the versions plan prunes, read under
// prefix, that prune takes as theirs: each one's upload roots, in both
// spellings, its root under the prefix as path.Join cleaned it, and its
// rooted roots (manifest.RootedUploadRoots).
func prunedOwnRoots(prefix string, plan *manifest.PrunePlan) []string {
	var roots []string
	for _, m := range plan.Prune {
		if m != nil {
			roots = append(roots, prunedVersionRoots(prefix, m)...)
		}
	}
	return roots
}

// prunedVersionRoots returns the roots prune takes as m's, a version it
// removes, read under prefix (prunedOwnRoots).
func prunedVersionRoots(prefix string, m *manifest.Manifest) []string {
	roots := uploadRoots(prefix, m.UploadID)
	if c := cleanedUploadRoot(prefix, m.UploadID); c != "" {
		roots = append(roots, c)
	}
	return append(roots, manifest.RootedUploadRoots(m)...)
}
