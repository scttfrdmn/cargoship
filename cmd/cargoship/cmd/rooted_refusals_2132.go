package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// heldRootedClauseAt says why upload id, read from bucket, whose manifest
// records prefix (manifest.IsRootedPrefix) and the bucket recorded, is held
// rooted at root (manifest.HeldRootedAt): objects of it are under root in
// bucket, or listErr is the listing there that failed. root "" is
// /p/uploads/<id>/, where such a release stored it. #2143: when root is the
// one such a release stored a direct upload's files in under the prefix
// path.Join cleaned, /x/y/uploads/<id>/ for "/x//y", it names that root.
// #2141 (c): one under another of the prefix's rooted uploads prefixes, as
// /p//uploads/<id>/ is, is named as it is.
//
// #2779: what it names, read from a manifest or a listing, is written so it
// can't act on the terminal (terminalSafe), as the refusals of delete, sync,
// restore, prune and scuttle print it.
func heldRootedClauseAt(bucket, recorded, prefix, id, root string, listErr error) string {
	return terminalSafe(heldRootedClause(bucket, recorded, prefix, id, root, listErr))
}

// heldRootedClause is heldRootedClauseAt as it is, unescaped.
func heldRootedClause(bucket, recorded, prefix, id, root string, listErr error) string {
	clause := rootedPrefixClause(bucket, recorded, prefix) + ", "
	if listErr != nil {
		// manifest.HeldRooted's error names the listing.
		return clause + fmt.Sprintf("and the listing of where that release stored its objects failed (%v), so they "+
			"may be there", listErr)
	}
	if own := prefix + "/uploads/" + id + "/"; root != "" && root != own {
		if slices.ContainsFunc(manifest.RootedUploadsPrefixes(manifest.NormalizePrefix(prefix)), func(base string) bool {
			return strings.HasPrefix(root, base)
		}) {
			return clause + fmt.Sprintf("and objects of it are under s3://%s/%s", bucket, root)
		}
		return clause + fmt.Sprintf("and objects of it are under s3://%s/%s, where that release stored a direct upload's "+
			"files, under the prefix with its // or . or .. collapsed (#2143)", bucket, root)
	}
	return clause + fmt.Sprintf("and objects of it are under s3://%s/%s/uploads/%s/", bucket, prefix, id)
}

// rootedPrefixClause says where the prefix "/p" (manifest.IsRootedPrefix)
// that an upload read from bucket records comes from (#2132), or "/p/", which
// a sync of such a release saved for s3://b//p/ (#2545). recorded is the
// bucket its manifest records, the one the upload was made to, which a copy
// read from another bucket doesn't share (#2139 review of 413e2134); "" for
// bucket. It is written so it can't act on the terminal (terminalSafe,
// #2779): the prefix and the bucket a manifest records are anyone's who may
// store one under the prefix.
func rootedPrefixClause(bucket, recorded, prefix string) string {
	return terminalSafe(rootedPrefix(bucket, recorded, prefix))
}

// rootedPrefix is rootedPrefixClause as it is, unescaped.
func rootedPrefix(bucket, recorded, prefix string) string {
	if recorded == "" {
		recorded = bucket
	}
	p := manifest.NormalizePrefix(prefix)
	if strings.HasSuffix(prefix, "/") {
		return fmt.Sprintf("records the prefix %q, which a sync before v0.44.0 saved for s3://%s//%s/, and `create "+
			"upload` before v0.45.0 for --prefix /%s/ (#2545)", prefix, recorded, p, p)
	}
	return fmt.Sprintf("records the prefix %q, which a release before v0.44.0 saved for an upload to s3://%s//%s, "+
		"and `create upload` before v0.45.0 for --prefix /%s (#2132)", prefix, recorded, p, p)
}

// rootedChainError is guardedChain's refusal to build on a version chain in
// which a version, uploadID, is held rooted (manifest.HeldRooted, #2132): its
// manifest records the prefix "/p", and its objects are under
// /p/uploads/<id>/, where a release before v0.44.0 stored an upload to
// s3://b//p, or the listing there failed. The readers find them there, but a
// version built on the chain merges it under its own prefix, where they
// aren't, so it wouldn't restore the files that version holds; nor does the
// check of the parent's data (#1638) look under /p/. #2141 tracks building
// on such a chain. latest and role name the version built on. Each caller
// says how to store a full version instead.
//
// It doesn't unwrap listErr: a caller that goes on past a chain S3 refuses to
// read must not go on past this.
type rootedChainError struct {
	bucket, latest, role, uploadID, prefix string
	// recorded is the bucket the version's manifest records
	// (rootedPrefixClause), and root the root it is held rooted at
	// (manifest.HeldRootedAt).
	recorded, root string
	listErr        error
}

func (e *rootedChainError) Error() string {
	return e.why() + ". Nothing was written"
}

// why names the version held rooted, the one built on, and where the first
// one's objects are, and says why a version built on the chain wouldn't
// restore their files: the refusal, and since #2141 (option (c)) the reason
// for the full version a caller stores instead. It is written so it can't
// act on the terminal (terminalSafe, #2779).
func (e *rootedChainError) why() string {
	return terminalSafe(e.unescapedWhy())
}

// unescapedWhy is why as it is, unescaped.
func (e *rootedChainError) unescapedWhy() string {
	which := fmt.Sprintf("upload %s, %s,", e.uploadID, e.role)
	if e.uploadID != e.latest {
		which = fmt.Sprintf("upload %s, which upload %s, %s, chains to,", e.uploadID, e.latest, e.role)
	}
	return fmt.Sprintf("%s %s. A version built on its chain wouldn't restore the files they hold: the chain is merged "+
		"under the new version's prefix, where they aren't (#2141)",
		which, heldRootedClauseAt(e.bucket, e.recorded, e.prefix, e.uploadID, e.root, e.listErr))
}

// refuseRootedChain returns a *rootedChainError for the first version of
// chain, latest's version chain newest first, read from prefix in bucket,
// that is held rooted (manifest.HeldRooted), and nil when none is. A version
// that records "/p" and isn't held rooted was moved to p/uploads/<id>/, and
// is built on as it was before #2132 (#2139 review of 7f3f385a, M1). It
// judges every version, so each one moved is read where it is, after a
// refusal too: a caller may go on past one.
//
// #2483 review, I2: a version with objects there, or whose listing there S3
// refuses, is returned before one whose listing failed otherwise, so a
// caller that stores a full version for the first two (storesFull) does
// when any version of the chain is one.
func refuseRootedChain(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string,
	chain []*manifest.Manifest, latest *manifest.Manifest, role chainRole) error {
	var refusal *rootedChainError
	for _, m := range chain {
		root, err := manifest.HeldRootedAt(ctx, c, bucket, prefix, m)
		if root == "" {
			continue
		}
		e := &rootedChainError{bucket: bucket, latest: latest.UploadID, role: role.name, uploadID: m.UploadID,
			prefix: m.Prefix, recorded: m.Bucket, root: root, listErr: err}
		if refusal == nil || e.storesFull() && !refusal.storesFull() {
			refusal = e
		}
	}
	if refusal == nil {
		return nil
	}
	return refusal
}

// storesFull reports whether a caller that stores a full version in place
// of a chain with a version held rooted (#2141, option (c)) stores one for
// e: objects of the version are under its rooted root, or S3 refused the
// listing there, as it does a role whose policy covers only p/*, which a
// refusal would leave stuck. A full version restores either way. Any other
// failure of that listing, a throttle or an error of S3's, is refused, as
// before #2141, so the run can be retried (#2483 review, I2): a version
// moved to p/uploads/<id>/ is built on once the listing succeeds, and one
// transient failure doesn't cost a whole re-upload.
func (e *rootedChainError) storesFull() bool {
	return e.listErr == nil || isAccessDenied(e.listErr)
}

// hasUnreachableLegacyChunks reports whether a version of chain stored its
// chunks where a sync doesn't build on them (manifest.HasUnreachableLegacyChunks,
// #1012). A chunked version that records "/p" is one.
func hasUnreachableLegacyChunks(chain []*manifest.Manifest) bool {
	for _, m := range chain {
		if manifest.HasUnreachableLegacyChunks(m) {
			return true
		}
	}
	return false
}

// refuseRootedPrune refuses a prune of dataset datasetID, read from prefix in
// bucket, when one of members, its versions, is held rooted
// (manifest.HeldRooted, #2132). #2139 review of 7f3f385a, M2: prune resolved
// such a version's keys under /p/uploads/<id>/ only, and its kept versions'
// under p/uploads/<id>/, so it planned to delete objects a kept version names
// and deleted none of them, and left the version's own objects billed with no
// manifest naming them. It lists and deletes neither root as a delete would
// (#2141). A version that records "/p" and isn't held rooted was moved to
// p/uploads/<id>/, and is pruned as it was before #2132.
//
// #2139 review of 374d890b, prune nit: it names every version held rooted,
// since one kept refuses the prune as one removed does, and the way forward.
// #2139 review of 413e2134, N1: a prune runs once no version is held
// rooted, as when its objects are moved to p/uploads/<id>/. #2594: #2141
// shipped without changing prune, so the way forward is that move, or the
// delete of each such version, which since #2141 removes one held rooted
// whole: newest first, once a full version builds on none of them, which
// the next sync or upload --incremental of the dataset stores in place of
// a version built on them.
func refuseRootedPrune(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix, datasetID string,
	members []*manifest.Manifest) error {
	var held []string
	for _, m := range members {
		if root, err := manifest.HeldRootedAt(ctx, c, bucket, prefix, m); root != "" {
			held = append(held, fmt.Sprintf("version %s %s", m.UploadID,
				heldRootedClauseAt(bucket, m.Bucket, m.Prefix, m.UploadID, root, err)))
		}
	}
	if len(held) == 0 {
		return nil
	}
	// #2779: the dataset and version IDs are a manifest's.
	uploads := "s3://" + bucket + "/" + manifest.UploadsPrefix(prefix)
	return errors.New(terminalSafe(fmt.Sprintf("refusing to prune dataset %s, whichever versions --keep-last keeps: its %s. A prune resolves "+
		"the objects of such a version there, and a kept version built on it under %s, so it would delete objects "+
		"a kept version, or another copy of the version, reads, and leave others billed. Nothing was deleted. Prune "+
		"refuses this dataset while a version of it has objects there, or the listing there fails. To prune it, first "+
		"move the objects of each such version from there to the same keys under %s<id>/, or delete the version, "+
		"which deletes its objects there too: cargoship delete %s<id> --dry-run, then without --dry-run. A delete "+
		"refuses a version that a later one builds on, so once a full version builds on none of them, delete the "+
		"versions before it newest first: the next `cargoship sync`, or `upload --incremental`, of the dataset stores "+
		"one in place of a version built on them. Then prune again",
		datasetID, strings.Join(held, "; its "), uploads, uploads, uploads)))
}
