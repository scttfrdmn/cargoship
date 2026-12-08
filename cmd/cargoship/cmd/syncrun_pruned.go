package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// prunedListings bounds how many listings recordPruned has in flight at once.
const prunedListings = 8

// recordPruned records, in the manifest cache entry for cached, the versions
// cached, the dataset as the entry records it, reads files from that hold
// objects under their roots but no final manifest, as a `dataset prune`
// leaves a version whose manifest it removed (#1984). emptiedByBalance takes
// a root found empty since for one a balance emptied only when its version
// is one of these: a balance moves a pruned version's objects and never
// removes a manifest, so a version whose manifest was still stored when the
// cycle before listed it was deleted.
//
// It runs at every cycle that checks the cached parent, not only at one that
// saves the entry: a prune and then a balance usually have cycles with no
// changes between them, which leave the entry as it is (#1757). The record
// is an in-place update (manifestcache.Store.RecordPruned) that leaves the
// entry's age alone, and Save keeps it for the version built on the entry.
// Each version not recorded pruned yet is listed every cycle, with a "/"
// delimiter, so its chunks aren't (isPruned): one request at its current
// root, and one more at its pre-#1012 root only when the current one holds
// no final manifest, as a pruned or pre-v0.44.0 version's doesn't (#2030
// review L1). One recorded pruned isn't listed again,
// nor is one the cycle found empty (emptied, which its check took for a
// balance's), the entry's own, or anything in a dry run.
//
// A listing S3 denies records nothing, which takes a root found empty later
// for a delete, the safe way to be wrong; any other failure is the cycle's,
// as goneUploads' is. note is for the heartbeat when the record couldn't be
// saved.
func recordPruned(ctx context.Context, p syncRunParams, cached *manifest.Manifest, rec manifestcache.Recorded,
	emptied []string) (note string, err error) {
	if p.dryRun || p.manifestCache == nil {
		return "", nil
	}
	var ids []string
	for id := range readUploads(cached, p.prefix) {
		if id != cached.UploadID && !slices.Contains(rec.Pruned, id) && !slices.Contains(emptied, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	found, err := prunedVersions(ctx, p.s3Client, p.bucket, p.prefix, ids)
	switch {
	case isAccessDenied(err):
		return "", nil
	case err != nil:
		return "", err
	case len(found) == 0:
		return "", nil
	}
	if err := p.manifestCache.RecordPruned(cacheKeyFor(p), cached.UploadID, append(slices.Clone(rec.Pruned), found...)); err != nil {
		root := "its root"
		if len(found) > 1 {
			root = "their roots"
		}
		return fmt.Sprintf("couldn't record in this writer's manifest cache that %s, which the dataset it builds on reads "+
			"files from, %s no manifest in s3://%s/%s, as a `dataset prune` leaves a version whose manifest it removed (%v). "+
			"If a `cargoship balance --execute` empties %s before a cycle records it, that cycle takes it for a delete, and "+
			"uploads a full version", uploadList(found), hasHave(len(found)), p.bucket, p.prefix, err, root), nil
	}
	return "", nil
}

// prunedVersions returns those of ids, uploads under prefix, that hold an
// object under their roots, current and pre-#1012, but no final manifest
// there (#1984), in the order of ids.
func prunedVersions(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, ids []string) ([]string, error) {
	pruned := make([]bool, len(ids))
	errs := make([]error, len(ids))
	sem := make(chan struct{}, prunedListings)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			pruned[i], errs[i] = isPruned(ctx, client, bucket, prefix, id)
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	var out []string
	for i, id := range ids {
		if pruned[i] {
			out = append(out, id)
		}
	}
	return out, nil
}

// isPruned reports whether upload id under prefix holds an object under its
// roots but no final manifest there. Each root is listed with a "/"
// delimiter: what is directly under it, as its manifests are, and the
// prefixes its chunks are under. A final manifest at the current root ends
// it, so the pre-#1012 root is listed only for a version with none there.
func isPruned(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, id string) (bool, error) {
	held := false
	for _, root := range uploadRoots(prefix, id) {
		pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
			Prefix: aws.String(root), Delimiter: aws.String("/")})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return false, fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range page.Contents {
				if isFinalManifestName(strings.TrimPrefix(aws.ToString(o.Key), root)) {
					return false, nil
				}
			}
			held = held || len(page.Contents) > 0 || len(page.CommonPrefixes) > 0
		}
	}
	return held, nil
}
