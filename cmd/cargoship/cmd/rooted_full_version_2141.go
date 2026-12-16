package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// rootedFullVersion judges the version chain of prev, `upload
// --incremental`'s --prev-manifest, read under prefix in bucket with fetch,
// for a version held rooted (refuseRootedChain), before the plan, so that a
// full version is planned in its place (#2141, option (c)). A version built
// on such a chain wouldn't restore that version's files: the chain is merged
// under the new version's prefix, where they aren't. #2132 refused it once
// the chain was judged. It returns the refusal, nil when no version is held
// rooted, and a fetch that serves the chain it read, so the plan reads none
// of it again. A chain it can't read is left to the judgment after the
// plan, which refuses one held rooted: nil, and fetch as it is.
func rootedFullVersion(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string, prev *manifest.Manifest,
	fetch manifest.ChainFetcher) (manifest.ChainFetcher, *rootedChainError) {
	chain, err := manifest.ResolveChain(ctx, prev, fetch)
	if err != nil {
		return fetch, nil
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
		return read, nil
	}
	return read, rooted
}

// rootedFullWarning is what `upload --incremental` says when it stores a
// full version in place of a chain with a version held rooted, r (#2141,
// option (c)).
func rootedFullWarning(r *rootedChainError) string {
	return r.why() + ". So this upload stores a full version, which builds on nothing, stores every file at the keys " +
		"cargoship writes now, and continues the dataset" + fullVersionOnce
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
