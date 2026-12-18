package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// checkCachedChainData judges the data objects cached, the dataset as a
// manifest cache entry records it, names under the roots of the versions
// before parent, the version the entry builds on (#2233), as checkChainData
// judges those of a chain read from S3 (#2196). checkData judges the parent's
// own (#1638), and goneUploads only whether each version the dataset reads
// still holds any object (#1643), so a version that kept its manifest but
// lost a data object, as a `cargoship delete --allow-dependents` interrupted
// between them leaves it, or a removal outside CargoShip, was built on: the
// cycle reported no changes, and one with a change recorded the lost files as
// unchanged, so a restore of HEAD failed. The objects are listed as
// chainSkipsStored lists them, one listing of each upload root they are
// under.
//
// A version whose missing objects, and the objects stored in their place, are
// what `cargoship balance --execute` leaves, was rewritten, not lost, and is
// judged as an expired entry's re-validation judges one (rewrittenOrLost): it
// is returned in rewritten, as listed, for checkRewrites to record and warn
// of. Any other missing object is lost data, and full is the check of a cycle
// that uploads a full version of the dataset instead, as for a cached parent
// whose own data is gone: this writer can't read the version before it to
// build on, and a `cargoship sync --force` doesn't move its cycles off the
// entry. The versions other checks judge are left out: those records, what
// the writer recorded of the versions it found rewritten, lists
// (checkRewrites), those emptied judged emptied by a balance (#1861), and
// those found, which re-validation of an expired entry found rewritten.
//
// err is a failure to list. One S3 denies is the caller's to warn of.
func checkCachedChainData(ctx context.Context, p syncRunParams, cached *manifest.Manifest, parent *syncParent,
	records map[string]manifestcache.Rewrite, emptied []string, found []*syncParent) (full *cachedParentCheck,
	rewritten []*syncParent, err error) {
	judged := make(map[string]bool, len(records)+len(emptied)+len(found))
	for id := range records {
		judged[id] = true
	}
	for _, id := range emptied {
		judged[id] = true
	}
	for _, v := range found {
		judged[v.uploadID] = true
	}
	at := manifest.NewObjectKeys(cached, p.prefix)
	lps := manifest.UploadsPrefixes(p.prefix)
	var outside []manifest.FileEntry
	for _, f := range cached.Files {
		if f.S3Key == "" {
			continue // never stored (#902)
		}
		k := at.Key(f.S3Key)
		if parent.owns(k) {
			continue
		}
		if id := uploadOfKey(lps, k); id != "" && judged[id] {
			continue
		}
		outside = append(outside, f)
	}
	if len(outside) == 0 {
		return nil, nil, nil
	}
	err = chainSkipsStored(ctx, p.s3Client, p.bucket, p.prefix,
		&incrementalPlan{effective: cached, fromChain: outside, prevUploadID: cached.UploadID})
	var missing *chainObjectsMissingError
	switch {
	case err == nil:
		return nil, nil, nil
	case !errors.As(err, &missing):
		return nil, nil, err
	}
	var keys []string
	for _, k := range missing.keys {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	lost, _, rewritten, err := rewrittenOrLost(ctx, p, cached, keys, recordedObjects(records))
	if err != nil {
		return nil, nil, err
	}
	if len(lost) == 0 {
		return nil, rewritten, nil
	}
	// #2492: an object stored under its version's rooted root,
	// /p/uploads/<id>/, or /p//uploads/<id>/ (#2545), isn't lost: that
	// version gets #2141's full version, and says so.
	lost, rootedIDs, ids, rootedAt, denied, err := splitRootedKeys(ctx, p, lost)
	switch {
	case err != nil:
		return nil, nil, err
	case len(lost) == 0:
		return fullVersionForRooted(p, cached.UploadID, rootedAt, rootedIDs, true), nil, nil
	}
	// The #2526 review, N2: held rooted, they would restore.
	restore := "don't restore"
	if denied != nil {
		restore = "may not restore"
	}
	var files []string
	for i, k := range missing.keys {
		if slices.Contains(lost, k) && !slices.Contains(files, missing.files[i]) {
			files = append(files, missing.files[i])
		}
	}
	full = fullVersionInstead(fmt.Sprintf("upload %s, the version this source's manifest cache builds on, reads files "+
		"from data objects that the versions before it stored, and %d of those objects are no longer in s3://%s/%s "+
		"(s3://%s/%s among them), so %d file(s) of the dataset as cached %s: %s. A `cargoship delete "+
		"--allow-dependents` interrupted before it removed a version's manifest leaves it so, as does removing a "+
		"version's objects outside CargoShip, by hand or by a lifecycle rule", cached.UploadID, len(lost), p.bucket,
		p.prefix, p.bucket, lost[0], len(files), restore, namedLostPaths(files)))
	switch {
	case denied != nil:
		full.cause += fmt.Sprintf(". Or %s %s %s", uploadList(ids), isAre(len(ids)), rootedUnlisted(p, ids, denied))
		full.warning = fullVersionInstead(full.cause).warning
	case len(rootedIDs) > 0:
		full.cause += ". It also reads files from " + heldRootedAncestors(p, rootedAt, rootedIDs, true)
		full.warning = fullVersionInstead(full.cause).warning + rootedAncestorsKept(p, rootedIDs)
	}
	return full, nil, nil
}

// cachedChainDataDenied is the heartbeat warning of a cycle whose listing of
// the data objects the dataset as cached reads from the versions before
// uploadID, the version it builds on, S3 denied (checkCachedChainData), as
// goneUploads' denied listing warns.
func cachedChainDataDenied(p syncRunParams, uploadID string, err error) string {
	return fmt.Sprintf("can't confirm that the data objects upload %s, the version this cycle builds on, reads files "+
		"from in the versions before it are still in s3://%s/%s: listing them was denied (%v). A loss of one isn't "+
		"seen, and the next version would record its files as stored and not restore. Give this writer's role the "+
		"policy `cargoship ghostship iam-policy --write-only` prints, as `ghostship init --mint` does, which lists its "+
		"own prefix", uploadID, p.bucket, p.prefix, err)
}

// uploadOfKey returns the upload whose root, under one of lps (the uploads/
// prefixes, manifest.UploadsPrefixes), holds k, or "" when none does.
func uploadOfKey(lps []string, k string) string {
	for _, lp := range lps {
		if id, _, ok := manifest.UploadIDFromKey(lp, k); ok {
			return id
		}
	}
	return ""
}
