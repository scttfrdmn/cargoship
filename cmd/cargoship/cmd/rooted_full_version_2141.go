package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// rootedFull is what rootedFullVersion found of the chain of `upload
// --incremental`'s --prev-manifest: why stores a full version in its place
// (#2141, option (c)), and dataset is the dataset as of --prev-manifest, its
// chain merged, which the full version's guard counts what it leaves out of
// (guardRootedFull, #2483 review, I1).
type rootedFull struct {
	why     *rootedChainError
	dataset *manifest.Manifest
}

// rootedFullVersion judges the version chain of prev, `upload
// --incremental`'s --prev-manifest, read under prefix in bucket with fetch,
// for a version held rooted (refuseRootedChain), before the plan, so that a
// full version is planned in its place (#2141, option (c)). A version built
// on such a chain wouldn't restore that version's files: the chain is merged
// under the new version's prefix, where they aren't. #2132 refused it once
// the chain was judged. It returns what it found, nil when no version is held
// rooted, and a fetch that serves the chain it read, so the plan reads none
// of it again. A chain it can't read is left to the judgment after the
// plan, which refuses one held rooted: nil, and fetch as it is.
//
// #2483 review, I2: a chain whose version held rooted is one whose listing
// failed for any reason but S3's refusal (rootedChainError.storesFull) is
// refused, as before #2141, so the upload can be retried; rootedFullNow says
// how past it now.
func rootedFullVersion(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string, prev *manifest.Manifest,
	fetch manifest.ChainFetcher) (manifest.ChainFetcher, *rootedFull, error) {
	chain, err := manifest.ResolveChain(ctx, prev, fetch)
	if err != nil {
		return fetch, nil, nil
	}
	known := inMemoryFetch(chain)
	read := func(fctx context.Context, id string) (*manifest.Manifest, error) {
		if m, err := known(fctx, id); err == nil {
			return m, nil
		}
		return fetch(fctx, id)
	}
	var rooted *rootedChainError
	if err := refuseRootedChain(ctx, c, bucket, prefix, chain, prev, incrementalRole); !errors.As(err, &rooted) {
		return read, nil, nil
	}
	if !rooted.storesFull() {
		return nil, nil, fmt.Errorf("upload refused: %w. Run the upload again once that listing succeeds; to back up "+
			"this source now, %s", rooted, rootedFullNow)
	}
	return read, &rootedFull{why: rooted, dataset: mergedDataset(chain)}, nil
}

// rootedFullNow is the way on from upload's refusal of a chain whose rooted
// listing failed otherwise than by S3's refusal (#2483 review, I2): a full
// version of the dataset now, which `sync --force` of the same source to the
// same destination stores, also of a dataset `upload --incremental` wrote
// (findLatestManifestForSource). Round 2, nit 4: an upload without
// --incremental starts a dataset of its own, so it is no full version of
// this one, and the refusal says so.
const rootedFullNow = "run `cargoship sync --force` of it to the same destination, which stores every file as a full " +
	"version of the dataset that builds on nothing; an upload without --incremental stores every file too, but " +
	"starts a dataset of its own"

// rootedVersionsKept is what a full version in place of a chain with a
// version held rooted leaves as it is (#2483 review, nit 2): the chain's
// versions, and prune's refusal of the dataset (refuseRootedPrune).
const rootedVersionsKept = ". The dataset's versions before it stay stored, and billed, and `cargoship dataset prune` " +
	"refuses the dataset until each version held rooted is moved to the prefix or deleted"

// rootedFullWarning is what `upload --incremental` says when it stores a
// full version in place of a chain with a version held rooted, r (#2141,
// option (c)).
func rootedFullWarning(r *rootedChainError) string {
	return r.why() + ". So this upload stores a full version, which builds on nothing, stores every file at the keys " +
		"cargoship writes now, and continues the dataset" + fullVersionOnce + rootedVersionsKept
}

// guardRootedFull refuses the full version plan of the tree at absPath,
// which upload --incremental stores in place of a chain with a version held
// rooted (r, #2141), when it leaves out more of the dataset's files than
// maxPercent of them, as a sync's full version is refused (#1639,
// manifest.DeletionGuard.CheckFull): it builds on nothing, so a file it
// leaves out drops out of the dataset from it on, where a version built on
// the chain keeps it (#2483 review, I1). Only the files of the dataset's own
// source root count (ownRootOfReplaced); warning names the others, for the
// caller to print once the guard passes.
func guardRootedFull(absPath string, plan *incrementalPlan, r *rootedFull, maxPercent int) (warning string, err error) {
	own, warning := ownRootOfReplacedBy("upload", r.dataset, false)
	local := make([]manifest.FileInfo, len(plan.files))
	for i, f := range plan.files {
		local[i] = manifest.FileInfo{Path: f}
	}
	guard := manifest.DeletionGuard{MaxDeletePercent: maxPercent}
	if err := guard.CheckFull(absPath, local, own); err != nil {
		// #2815: the ID comes from a manifest, so it is quoted (%q), which
		// escapes what it holds and shows where it ends.
		return "", fmt.Errorf("%w. This upload stores a full version in place of one built on upload %q, as %s",
			err, plan.prev.UploadID, r.why.why())
	}
	return warning, nil
}

// planFullVersion is the plan of a full version of the tree at absPath in
// place of a version built on prev (#2141, option (c)): every file, compared
// with nothing, in prev's dataset, numbered after prev, as versionFromHead
// then numbers it after the dataset's newest version. located judges prev
// first, as planIncrementalFrom's does: it is still the version the dataset
// continues from, so the full version is held to its encryption.
func planFullVersion(ctx context.Context, prev *manifest.Manifest, absPath string, fetch manifest.ChainFetcher,
	located func(context.Context, *manifest.Manifest) error) (*incrementalPlan, error) {
	if err := located(ctx, prev); err != nil {
		return nil, err
	}
	sc, err := pipeline.NewIncrementalScanner(&manifest.Manifest{}, "")
	if err != nil {
		return nil, fmt.Errorf("create scanner: %w", err)
	}
	plan, err := planWith(ctx, sc, prev, absPath, nil, fetch, false)
	if err != nil {
		return nil, err
	}
	plan.full = true
	return plan, nil
}
