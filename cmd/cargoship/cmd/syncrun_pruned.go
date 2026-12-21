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

	"github.com/scttfrdmn/cargoship/internal/s3list"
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
// The versions not recorded pruned yet are looked for every cycle, in one
// listing of the uploads tree from their manifests' names, and of the
// pre-#1012 tree only for those with no final manifest at their current
// root, as a pruned or pre-v0.44.0 version's doesn't (prunedVersions,
// #2378; #2030 review L1). One recorded pruned isn't listed again,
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
// there (#1984), in the order of ids, as isPruned judges each.
//
// #2378: it finds them in a listing of each uploads tree (manifestsListed),
// not of each version's roots, which cost a cycle that diffs against its
// manifest cache a LIST a version at every cycle: 37 a cycle on a chain of
// 30 versions, against 9 on one of 2. The pre-#1012 tree is listed only for
// the versions with no final manifest at their current root, as isPruned
// lists the pre-#1012 root. A version that neither listing found a final
// manifest or any object of is listed root by root (isPruned): its objects
// may all sort before the manifests' names the listings start at, as a
// direct upload's files/ do. So is every version without a manifest found,
// once a tree's listing S3 denies, as for a role that may list an upload's
// root but not its tree.
func prunedVersions(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, ids []string) ([]string, error) {
	kept, held := make(map[string]bool), make(map[string]bool)
	denied := false
	ask := slices.Clone(ids)
	for _, tree := range manifest.UploadsPrefixes(prefix) {
		if ask = slices.DeleteFunc(ask, func(id string) bool { return kept[id] }); len(ask) == 0 {
			break
		}
		err := manifestsListed(ctx, client, bucket, tree, ask, kept, held)
		if isAccessDenied(err) {
			denied = true
			break
		}
		if err != nil {
			return nil, err
		}
	}
	var unsure []string
	for _, id := range ids {
		if !kept[id] && (denied || !held[id]) {
			unsure = append(unsure, id)
		}
	}
	listed, err := eachPruned(ctx, client, bucket, prefix, unsure)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		if pruned, ok := listed[id]; ok && pruned || !ok && !kept[id] && held[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// eachPruned returns whether each of ids is pruned (isPruned), listing up to
// prunedListings of them at once.
func eachPruned(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, ids []string) (map[string]bool, error) {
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
	out := make(map[string]bool, len(ids))
	for i, id := range ids {
		out[id] = pruned[i]
	}
	return out, nil
}

// manifestsListed lists tree, an uploads prefix, for the roots there of ids,
// in one listing that starts at the first root's manifests' names
// (manifestNamesFrom). It records in kept each of ids with a final manifest
// directly under its root, and in held each with an object listed under it.
// Of a root it records no final manifest of, it listed every object from
// those names on.
//
// The listing passes over the objects of the uploads between the roots, and
// of each root, which a listing of each root with a "/" delimiter doesn't.
// So a page that ends before a root it hasn't found a manifest of, in one it
// has, or in one past the last of the manifests' names (manifestNamesThrough),
// as at a chunk, is followed by one that starts at the manifests' names of
// the next root it hasn't found a manifest of, past that root's files: a
// root costs a LIST, as a listing of each root does (#2378), and a chain
// whose objects fit in a page costs one. Only a root with more objects named
// between its manifests' names than a page holds costs more.
func manifestsListed(ctx context.Context, client s3ListObjectsAPI, bucket, tree string, ids []string,
	kept, held map[string]bool) error {
	roots := make([]string, len(ids))
	for i, id := range ids {
		roots[i] = tree + id + "/"
	}
	slices.Sort(roots) // not as ids sort: "a-b/" sorts before "a/"
	idOf := func(root string) string { return strings.TrimSuffix(strings.TrimPrefix(root, tree), "/") }
	from, through := manifestNamesFrom(), manifestNamesThrough()
	in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(tree),
		StartAfter: aws.String(roots[0] + from)}
	for i := 0; ; {
		page, err := s3list.ListObjectsV2(ctx, client, in)
		if err != nil {
			return fmt.Errorf("list s3://%s/%s: %w", bucket, tree, err)
		}
		for _, o := range page.Contents {
			k := aws.ToString(o.Key)
			for i < len(roots) && k > roots[i] && !strings.HasPrefix(k, roots[i]) {
				i++ // past it
			}
			if i == len(roots) {
				return nil
			}
			if name, ok := strings.CutPrefix(k, roots[i]); ok {
				id := idOf(roots[i])
				held[id] = true
				kept[id] = kept[id] || isFinalManifestName(name)
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			return nil
		}
		if n := len(page.Contents); n > 0 {
			// Past the last final manifest's name, as its chunks are, a root
			// has none to find (#2398 review).
			if name, ok := strings.CutPrefix(aws.ToString(page.Contents[n-1].Key), roots[i]); ok && name > through {
				i++
			}
		}
		for i < len(roots) && kept[idOf(roots[i])] {
			i++
		}
		if i == len(roots) {
			return nil
		}
		next := roots[i] + from
		if n := len(page.Contents); n > 0 && aws.ToString(page.Contents[n-1].Key) < next {
			in = &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(tree), StartAfter: aws.String(next)}
			continue
		}
		if page.NextContinuationToken == nil {
			return fmt.Errorf("list s3://%s/%s: a page says more follow, and gives no continuation token", bucket, tree)
		}
		in.ContinuationToken = page.NextContinuationToken
	}
}

// finalManifestNames is the names of an upload's final manifest
// (isFinalManifestName).
func finalManifestNames() []string {
	return []string{manifest.ManifestFileNameGZ, manifest.ManifestFileName,
		manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName}
}

// manifestNamesFrom is a name in an upload's root that sorts before each of
// its final manifest's names, and after as few other names as can be told:
// the least of them, less its last byte. A listing of a root that starts
// after it lists the manifests first.
func manifestNamesFrom() string {
	least := slices.Min(finalManifestNames())
	return least[:len(least)-1]
}

// manifestNamesThrough is the greatest of an upload's final manifest's
// names. A listing of a root that has passed it, as one that has reached
// the root's chunks has, lists no final manifest there.
func manifestNamesThrough() string {
	return slices.Max(finalManifestNames())
}

// isPruned reports whether upload id under prefix holds an object under its
// roots but no final manifest there. Each root is listed with a "/"
// delimiter: what is directly under it, as its manifests are, and the
// prefixes its chunks are under. A final manifest at the current root ends
// it, so the pre-#1012 root is listed only for a version with none there.
func isPruned(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, id string) (bool, error) {
	held := false
	for _, root := range uploadRoots(prefix, id) {
		pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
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
