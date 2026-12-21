package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rootedRootsOf returns the rooted roots of upload id, in the order the
// readers look there. The first, /prefix/uploads/<id>/, is where a release
// before v0.44.0 stored an upload to s3://b//prefix, manifest and all. A
// v0.44.0–v0.51.1 resume of one, a v0.44.0–v0.44.1 `create upload --prefix
// /prefix`, and a v0.44.0–v0.44.1 `ghostship run SRC s3://b//prefix`, whose
// URL parser kept the leading slash until #1118 (v0.45.0), stored only the
// data there, the manifest going under prefix/uploads/<id>/ (#2132). The
// second, /prefix//uploads/<id>/, is where a sync before v0.44.0 stored the
// manifest and chunks of one to s3://b//prefix/, typed with the trailing
// slash (#2545). A v0.44.0–v0.51.1 resume of one, a v0.44.0–v0.44.1 `create
// upload --prefix /prefix/`, and a v0.44.0–v0.44.1 `ghostship run SRC
// s3://b//prefix/` with no writer id stored only the chunks there. Until
// v0.52.0 a direct file's key was built with path.Join, which put the files
// of any of them under the first.
//
// The #2553 review, N3, rounds 2 and 3: no cycle since v0.45.0 is known to
// load a dataset that reads data under the second. A v0.44.0–v0.44.1
// `ghostship run SRC s3://b//prefix/` did cache such datasets: when S3
// denied the read, as it does a write-only role, its cycle built on the
// cache entry, with no check of legacyChunksError. But it cached them under
// the prefix as typed, and the cache key hashes that prefix, which no cycle
// has computed since #1118 normalized it. From v0.44.0 a cycle's S3 path
// doesn't build on a chunked version that records "/prefix/"
// (legacyChunksError). Such datasets did exist, so the check looks there,
// as the readers do.
func rootedRootsOf(prefix, id string) []string {
	var roots []string
	for _, base := range manifest.RootedUploadsPrefixes(prefix) {
		roots = append(roots, base+id+"/")
	}
	return roots
}

// rootedRoots maps a version to the rooted roots of it (rootedRootsOf) a
// listing found it held rooted, or objects of it, under, in their order.
type rootedRoots map[string][]string

// add records root for id, once.
func (at rootedRoots) add(id, root string) {
	if !slices.Contains(at[id], root) {
		at[id] = append(at[id], root)
	}
}

// rootedKeysOf returns the keys a listing of the rooted roots of ids
// (rootedRootsOf), versions under prefix in bucket, finds, and manifests,
// for each id, those of its roots that hold a final manifest of it
// (isFinalManifestName), as the root of a version held rooted whole does
// (#2492). A listing S3 denies, as the write-only policy, which lists only
// the writer's own prefix, denies it, is denied, and keys and manifests are
// nil: what is there can't be told. Any other failure is err.
func rootedKeysOf(ctx context.Context, c s3ListObjectsAPI, bucket, prefix string, ids []string) (
	keys map[string]bool, manifests rootedRoots, denied, err error) {
	keys, manifests = make(map[string]bool), make(rootedRoots)
	for _, id := range ids {
		for _, root := range rootedRootsOf(prefix, id) {
			pages := s3list.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket),
				Prefix: aws.String(root)})
			for pages.HasMorePages() {
				page, lerr := pages.NextPage(ctx)
				if isAccessDenied(lerr) {
					return nil, nil, fmt.Errorf("list s3://%s/%s: %w", bucket, root, lerr), nil
				}
				if lerr != nil {
					return nil, nil, nil, fmt.Errorf("list s3://%s/%s: %w", bucket, root, lerr)
				}
				for _, o := range page.Contents {
					k := aws.ToString(o.Key)
					keys[k] = true
					if isFinalManifestName(strings.TrimPrefix(k, root)) {
						manifests.add(id, root)
					}
				}
			}
		}
	}
	return keys, manifests, nil, nil
}

// splitRooted splits ids, versions a cycle on the cache path found nothing
// of under p.prefix (goneUploads, #1643), into those held rooted, a rooted
// root of which (rootedRootsOf) holds a final manifest, and the rest
// (#2492). Such a version isn't deleted: its objects are intact, and still
// billed.
//
// The #2526 review, I1: objects there with no manifest aren't one. With no
// manifest of it anywhere, the version doesn't restore, nor does any that
// reads files from it, and #2472's delete takes it for an orphan, not an
// upload. Of rest, strays are those a rooted root of which holds objects
// all the same, which stay billed. at holds the roots each of rooted holds
// a manifest under, and each of strays objects under. A listing there S3
// denies leaves every id in rest, and is denied.
func splitRooted(ctx context.Context, p syncRunParams, ids []string) (rooted, rest, strays []string, at rootedRoots,
	denied, err error) {
	keys, manifests, denied, err := rootedKeysOf(ctx, p.s3Client, p.bucket, p.prefix, ids)
	if denied != nil || err != nil {
		return nil, ids, nil, nil, denied, err
	}
	at = make(rootedRoots)
	for _, id := range ids {
		if roots := manifests[id]; len(roots) > 0 {
			rooted = append(rooted, id)
			at[id] = roots
			continue
		}
		rest = append(rest, id)
		for _, root := range rootedRootsOf(p.prefix, id) {
			for k := range keys {
				if strings.HasPrefix(k, root) {
					at.add(id, root)
					break
				}
			}
		}
		if len(at[id]) > 0 {
			strays = append(strays, id)
		}
	}
	return rooted, rest, strays, at, nil, nil
}

// splitRootedKeys splits keys, data objects under p.prefix that a cycle on
// the cache path found missing there (checkCachedChainData, #2233), into
// those stored under a rooted root of their version (rootedRootsOf), at the
// same key below it, and the rest (#2492): "/"+key under /p/uploads/<id>/,
// and under /p//uploads/<id>/ too (the #2553 review, N3). Such an object
// isn't lost. rootedIDs are the versions held rooted, sorted: those all of
// whose keys are of the first, and at holds the roots they are under. The
// #2526 review, N1: one with a key in rest too is partly lost, and isn't
// one. ids are the versions of all keys, which a denied listing leaves
// unjudged: every key is in rest, and the listing is denied.
func splitRootedKeys(ctx context.Context, p syncRunParams, keys []string) (rest, rootedIDs, ids []string,
	at rootedRoots, denied, err error) {
	uploads := manifest.UploadsPrefix(p.prefix)
	for _, k := range keys {
		if id, _, ok := manifest.UploadIDFromKey(uploads, k); ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		return keys, nil, nil, nil, nil, nil
	}
	stored, _, denied, err := rootedKeysOf(ctx, p.s3Client, p.bucket, p.prefix, ids)
	if denied != nil || err != nil {
		return keys, nil, ids, nil, denied, err
	}
	bases := manifest.RootedUploadsPrefixes(p.prefix)
	at = make(rootedRoots)
	lost := map[string]bool{}
	for _, k := range keys {
		id, _, ok := manifest.UploadIDFromKey(uploads, k)
		i := -1
		if rel, under := strings.CutPrefix(k, uploads); under {
			i = slices.IndexFunc(bases, func(base string) bool { return stored[base+rel] })
		}
		if i < 0 {
			rest = append(rest, k)
			lost[id] = ok
			continue
		}
		at.add(id, bases[i]+id+"/")
		if !slices.Contains(rootedIDs, id) {
			rootedIDs = append(rootedIDs, id)
		}
	}
	rootedIDs = slices.DeleteFunc(rootedIDs, func(id string) bool { return lost[id] })
	slices.Sort(rootedIDs)
	return rest, rootedIDs, ids, at, nil, nil
}

// rootedWhere names, in p's bucket, the roots at holds for each of ids, and
// for one it holds none for, as when a listing was denied, each of its
// rooted roots (rootedRootsOf), any of which it may be under (the #2553
// review, N3).
func rootedWhere(p syncRunParams, at rootedRoots, ids []string) string {
	where := make([]string, len(ids))
	for i, id := range ids {
		roots, join := at[id], " and "
		if len(roots) == 0 {
			roots, join = rootedRootsOf(p.prefix, id), " or "
		}
		urls := make([]string, len(roots))
		for j, root := range roots {
			urls[j] = "s3://" + p.bucket + "/" + root
		}
		where[i] = strings.Join(urls, join)
	}
	return strings.Join(where, ", ")
}

// rootedUploadsTo names what a release before v0.52.0 stored objects of
// under the roots of ids that rootedWhere names for at: an upload to
// s3://b//p under /p/uploads/<id>/ (#2132), and to s3://b//p/, typed with
// the trailing slash, under /p//uploads/<id>/ (#2545). Uploads to both are joined by join: "and" for roots a listing
// found them under, "or" for where they may be.
func rootedUploadsTo(p syncRunParams, at rootedRoots, ids []string, join string) string {
	var under []string
	for _, id := range ids {
		roots := at[id]
		if len(roots) == 0 {
			roots = rootedRootsOf(p.prefix, id)
		}
		for _, root := range roots {
			under = append(under, strings.TrimSuffix(root, id+"/"))
		}
	}
	var to []string
	for _, base := range manifest.RootedUploadsPrefixes(p.prefix) {
		if !slices.Contains(under, base) {
			continue
		}
		recorded, issue := manifest.RootedPrefixStoredUnder(base), "#2132"
		if strings.HasSuffix(recorded, "/") {
			issue = "#2545"
		}
		to = append(to, fmt.Sprintf("s3://%s/%s (%s)", p.bucket, recorded, issue))
	}
	if len(to) > 1 && join == "and" {
		return "uploads to " + strings.Join(to, " and ")
	}
	return "an upload to " + strings.Join(to, " "+join+" ")
}

// heldRootedAncestors says that rooted, versions the dataset a cycle builds
// on reads files from, are held rooted, and where, at (#2492): not deleted
// or lost, as #1643's and #2233's checks, which look only under the prefix,
// took them for. With data, only their data objects are there, as #2233's
// check finds, their manifests being under the prefix (the #2526 review,
// N3).
func heldRootedAncestors(p syncRunParams, at rootedRoots, rooted []string, data bool) string {
	objects := "objects"
	if data {
		objects = "data objects"
	}
	its := "its " + objects + " are"
	if len(rooted) > 1 {
		its = "their " + objects + " are"
	}
	return fmt.Sprintf("%s, which %s held rooted, not deleted or lost: %s under %s, where a release before v0.52.0 "+
		"stored them for %s", uploadList(rooted), isAre(len(rooted)), its, rootedWhere(p, at, rooted),
		rootedUploadsTo(p, at, rooted, "and"))
}

// rootedAncestorsKept is what a cycle's full version leaves of rooted,
// versions held rooted: they stay stored, and billed, until moved to the
// prefix or deleted (#2492).
func rootedAncestorsKept(p syncRunParams, rooted []string) string {
	uploads := "s3://" + p.bucket + "/" + manifest.UploadsPrefix(p.prefix)
	if len(rooted) == 1 {
		return fmt.Sprintf(". Upload %s stays stored, and billed, until it is moved to %s%s/ or deleted", rooted[0],
			uploads, rooted[0])
	}
	return fmt.Sprintf(". Uploads %s stay stored, and billed, until each is moved to %s<id>/ or deleted",
		strings.Join(rooted, ", "), uploads)
}

// fullVersionForRooted is the check of a cycle that uploads a full version
// because the dataset cached, the one its manifest cache entry records,
// reads files from rooted, versions held rooted under at (#2492), their
// data only with data (heldRootedAncestors), as a chain read from S3 with
// such a version gets one (#2141, option (c)): a version built on it
// wouldn't restore their files. It says so, and not that they were deleted
// or lost.
func fullVersionForRooted(p syncRunParams, cachedID string, at rootedRoots, rooted []string,
	data bool) *cachedParentCheck {
	it, holds := "it", "it holds"
	if len(rooted) > 1 {
		it, holds = "them", "they hold"
	}
	full := fullVersionInstead(fmt.Sprintf("upload %s, the version this source's manifest cache builds on, reads "+
		"files from %s. A version built on %s wouldn't restore the files %s, as the chain is merged under this "+
		"writer's prefix, where they aren't (#2141)", cachedID, heldRootedAncestors(p, at, rooted, data), it, holds))
	full.warning += fullVersionOnce + rootedAncestorsKept(p, rooted)
	return full
}

// rootedStrays is what a cause that calls strays deleted adds of them:
// rooted roots of theirs, at, hold objects all the same, with no manifest
// that names them (splitRooted, the #2526 review, I1).
func rootedStrays(p syncRunParams, at rootedRoots, strays []string) string {
	return fmt.Sprintf(". Objects of %s are still under %s, with no manifest that names them: they restore nothing, "+
		"and are billed", uploadList(strays), rootedWhere(p, at, strays))
}

// rootedUnlisted is what a cause adds when the listing of the rooted roots
// of ids, where a release before v0.52.0 would have stored them, was
// denied (#2492): they may be held rooted there, not deleted or lost. It
// names each rooted root, as any may hold them (the #2553 review, N3).
func rootedUnlisted(p syncRunParams, ids []string, denied error) string {
	return fmt.Sprintf("held rooted under %s, where a release before v0.52.0 stored the objects of %s, which this "+
		"writer's role can't list (%v)", rootedWhere(p, nil, ids), rootedUploadsTo(p, nil, ids, "or"), denied)
}
