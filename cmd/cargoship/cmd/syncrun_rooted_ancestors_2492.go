package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rootedRootOf is where a release before v0.44.0 stored the objects of
// upload id for an upload to s3://b//prefix (#2132), and a resume before
// v0.44.0 the data it stored: /prefix/uploads/<id>/.
func rootedRootOf(prefix, id string) string {
	return manifest.RootedUploadsPrefix(prefix) + id + "/"
}

// rootedKeysOf returns the keys a listing of the rooted roots of ids
// (rootedRootOf), versions under prefix in bucket, finds, and manifests, the
// ids whose root holds a final manifest of its own (isFinalManifestName),
// as the root of a version held rooted whole does (#2492). A listing S3
// denies, as the write-only policy, which lists only the writer's own
// prefix, denies it, is denied, and keys and manifests are nil: what is
// there can't be told. Any other failure is err.
func rootedKeysOf(ctx context.Context, c s3ListObjectsAPI, bucket, prefix string, ids []string) (keys,
	manifests map[string]bool, denied, err error) {
	keys, manifests = make(map[string]bool), make(map[string]bool)
	for _, id := range ids {
		root := rootedRootOf(prefix, id)
		pages := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)})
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
					manifests[id] = true
				}
			}
		}
	}
	return keys, manifests, nil, nil
}

// splitRooted splits ids, versions a cycle on the cache path found nothing
// of under p.prefix (goneUploads, #1643), into those held rooted, whose
// rooted root (rootedRootOf) holds a final manifest, and the rest (#2492).
// Such a version isn't deleted: its objects are intact, and still billed.
//
// The #2526 review, I1: objects there with no manifest aren't one. With no
// manifest of it anywhere, the version doesn't restore, nor does any that
// reads files from it, and #2472's delete takes it for an orphan, not an
// upload. Of rest, strays are those whose rooted root holds objects all
// the same, which stay billed. A listing there S3 denies leaves every id in
// rest, and is denied.
func splitRooted(ctx context.Context, p syncRunParams, ids []string) (rooted, rest, strays []string, denied,
	err error) {
	keys, manifests, denied, err := rootedKeysOf(ctx, p.s3Client, p.bucket, p.prefix, ids)
	if denied != nil || err != nil {
		return nil, ids, nil, denied, err
	}
	for _, id := range ids {
		if manifests[id] {
			rooted = append(rooted, id)
			continue
		}
		rest = append(rest, id)
		root := rootedRootOf(p.prefix, id)
		for k := range keys {
			if strings.HasPrefix(k, root) {
				strays = append(strays, id)
				break
			}
		}
	}
	return rooted, rest, strays, nil, nil
}

// splitRootedKeys splits keys, data objects under p.prefix that a cycle on
// the cache path found missing there (checkCachedChainData, #2233), into
// those stored at "/"+key, under their version's rooted root (rootedRootOf),
// and the rest (#2492). Such an object isn't lost. rootedIDs are the
// versions held rooted, sorted: those all of whose keys are of the first.
// The #2526 review, N1: one with a key in rest too is partly lost, and
// isn't one. ids are the versions of all keys, which a denied listing
// leaves unjudged: every key is in rest, and the listing is denied.
func splitRootedKeys(ctx context.Context, p syncRunParams, keys []string) (rest, rootedIDs, ids []string,
	denied, err error) {
	uploads := manifest.UploadsPrefix(p.prefix)
	for _, k := range keys {
		if id, _, ok := manifest.UploadIDFromKey(uploads, k); ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		return keys, nil, nil, nil, nil
	}
	stored, _, denied, err := rootedKeysOf(ctx, p.s3Client, p.bucket, p.prefix, ids)
	if denied != nil || err != nil {
		return keys, nil, ids, denied, err
	}
	lost := map[string]bool{}
	for _, k := range keys {
		id, _, ok := manifest.UploadIDFromKey(uploads, k)
		if !strings.HasPrefix(k, uploads) || !stored["/"+k] {
			rest = append(rest, k)
			lost[id] = ok
			continue
		}
		if !slices.Contains(rootedIDs, id) {
			rootedIDs = append(rootedIDs, id)
		}
	}
	rootedIDs = slices.DeleteFunc(rootedIDs, func(id string) bool { return lost[id] })
	slices.Sort(rootedIDs)
	return rest, rootedIDs, ids, nil, nil
}

// rootedWhere names the rooted roots of ids (rootedRootOf) in p's bucket.
func rootedWhere(p syncRunParams, ids []string) string {
	where := make([]string, len(ids))
	for i, id := range ids {
		where[i] = "s3://" + p.bucket + "/" + rootedRootOf(p.prefix, id)
	}
	return strings.Join(where, ", ")
}

// heldRootedAncestors says that rooted, versions the dataset a cycle builds
// on reads files from, are held rooted, and where (#2492): not deleted or
// lost, as #1643's and #2233's checks, which look only under the prefix,
// took them for. With data, only their data objects are there, as #2233's
// check finds, their manifests being under the prefix (the #2526 review,
// N3).
func heldRootedAncestors(p syncRunParams, rooted []string, data bool) string {
	objects := "objects"
	if data {
		objects = "data objects"
	}
	its := "its " + objects + " are"
	if len(rooted) > 1 {
		its = "their " + objects + " are"
	}
	return fmt.Sprintf("%s, which %s held rooted, not deleted or lost: %s under %s, where a release before v0.44.0, "+
		"or a resume before v0.44.0, stored them for an upload to s3://%s//%s (#2132)", uploadList(rooted),
		isAre(len(rooted)), its, rootedWhere(p, rooted), p.bucket, manifest.NormalizePrefix(p.prefix))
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
// reads files from rooted, versions held rooted (#2492), their data only
// with data (heldRootedAncestors), as a chain read from S3 with such a
// version gets one (#2141, option (c)): a version built on it wouldn't
// restore their files. It says so, and not that they were deleted or lost.
func fullVersionForRooted(p syncRunParams, cachedID string, rooted []string, data bool) *cachedParentCheck {
	it, holds := "it", "it holds"
	if len(rooted) > 1 {
		it, holds = "them", "they hold"
	}
	full := fullVersionInstead(fmt.Sprintf("upload %s, the version this source's manifest cache builds on, reads "+
		"files from %s. A version built on %s wouldn't restore the files %s, as the chain is merged under this "+
		"writer's prefix, where they aren't (#2141)", cachedID, heldRootedAncestors(p, rooted, data), it, holds))
	full.warning += fullVersionOnce + rootedAncestorsKept(p, rooted)
	return full
}

// rootedStrays is what a cause that calls strays deleted adds of them:
// their rooted roots (rootedRootOf) hold objects all the same, with no
// manifest that names them (splitRooted, the #2526 review, I1).
func rootedStrays(p syncRunParams, strays []string) string {
	return fmt.Sprintf(". Objects of %s are still under %s, with no manifest that names them: they restore nothing, "+
		"and are billed", uploadList(strays), rootedWhere(p, strays))
}

// rootedUnlisted is what a cause adds when the listing of the rooted roots
// of ids, where a release before v0.44.0 would have stored them, was
// denied (#2492): they may be held rooted there, not deleted or lost.
func rootedUnlisted(p syncRunParams, ids []string, denied error) string {
	return fmt.Sprintf("held rooted under %s, where a release before v0.44.0, or a resume before v0.44.0, stored "+
		"the objects of an upload to s3://%s//%s (#2132), which this writer's role can't list (%v)", rootedWhere(p, ids),
		p.bucket, manifest.NormalizePrefix(p.prefix), denied)
}
