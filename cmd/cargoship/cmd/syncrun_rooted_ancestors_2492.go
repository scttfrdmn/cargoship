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
// (rootedRootOf), versions under prefix in bucket, finds, and held, the ids
// whose root holds any (#2492). A listing S3 denies, as the write-only
// policy, which lists only the writer's own prefix, denies it, is denied,
// and keys and held are nil: what is there can't be told. Any other failure
// is err.
func rootedKeysOf(ctx context.Context, c s3ListObjectsAPI, bucket, prefix string, ids []string) (keys,
	held map[string]bool, denied, err error) {
	keys, held = make(map[string]bool), make(map[string]bool)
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
				keys[aws.ToString(o.Key)], held[id] = true, true
			}
		}
	}
	return keys, held, nil, nil
}

// splitRooted splits ids, versions a cycle on the cache path found nothing
// of under p.prefix (goneUploads, #1643), into those held rooted, which hold
// an object under their rooted root (rootedRootOf), and the rest (#2492).
// Such a version isn't deleted: its objects are intact, and still billed. A
// listing there S3 denies leaves every id in rest, and is denied.
func splitRooted(ctx context.Context, p syncRunParams, ids []string) (rooted, rest []string, denied, err error) {
	_, held, denied, err := rootedKeysOf(ctx, p.s3Client, p.bucket, p.prefix, ids)
	if denied != nil || err != nil {
		return nil, ids, denied, err
	}
	for _, id := range ids {
		if held[id] {
			rooted = append(rooted, id)
		} else {
			rest = append(rest, id)
		}
	}
	return rooted, rest, nil, nil
}

// splitRootedKeys splits keys, data objects under p.prefix that a cycle on
// the cache path found missing there (checkCachedChainData, #2233), into
// those stored at "/"+key, under their version's rooted root (rootedRootOf),
// and the rest (#2492). Such an object isn't lost. rootedIDs are the
// versions of the first, sorted, and ids those of all keys, which a denied
// listing leaves unjudged: every key is in rest, and the listing is denied.
func splitRootedKeys(ctx context.Context, p syncRunParams, keys []string) (rooted, rest, rootedIDs, ids []string,
	denied, err error) {
	uploads := manifest.UploadsPrefix(p.prefix)
	for _, k := range keys {
		if id, _, ok := manifest.UploadIDFromKey(uploads, k); ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		return nil, keys, nil, nil, nil, nil
	}
	stored, _, denied, err := rootedKeysOf(ctx, p.s3Client, p.bucket, p.prefix, ids)
	if denied != nil || err != nil {
		return nil, keys, nil, ids, denied, err
	}
	for _, k := range keys {
		if !strings.HasPrefix(k, uploads) || !stored["/"+k] {
			rest = append(rest, k)
			continue
		}
		rooted = append(rooted, k)
		if id, _, _ := manifest.UploadIDFromKey(uploads, k); !slices.Contains(rootedIDs, id) {
			rootedIDs = append(rootedIDs, id)
		}
	}
	slices.Sort(rootedIDs)
	return rooted, rest, rootedIDs, ids, nil, nil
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
// took them for.
func heldRootedAncestors(p syncRunParams, rooted []string) string {
	its := "its objects are"
	if len(rooted) > 1 {
		its = "their objects are"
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
// reads files from rooted, versions held rooted (#2492), as a chain read
// from S3 with such a version gets one (#2141, option (c)): a version built
// on it wouldn't restore their files. It says so, and not that they were
// deleted or lost.
func fullVersionForRooted(p syncRunParams, cachedID string, rooted []string) *cachedParentCheck {
	it, holds := "it", "it holds"
	if len(rooted) > 1 {
		it, holds = "them", "they hold"
	}
	full := fullVersionInstead(fmt.Sprintf("upload %s, the version this source's manifest cache builds on, reads "+
		"files from %s. A version built on %s wouldn't restore the files %s, as the chain is merged under this "+
		"writer's prefix, where they aren't (#2141)", cachedID, heldRootedAncestors(p, rooted), it, holds))
	full.warning += fullVersionOnce + rootedAncestorsKept(p, rooted)
	return full
}

// rootedUnlisted is what a cause adds when the listing of the rooted roots
// of ids, where a release before v0.44.0 would have stored them, was
// denied (#2492): they may be held rooted there, not deleted or lost.
func rootedUnlisted(p syncRunParams, ids []string, denied error) string {
	return fmt.Sprintf("held rooted under %s, where a release before v0.44.0, or a resume before v0.44.0, stored "+
		"the objects of an upload to s3://%s//%s (#2132), which this writer's role can't list (%v)", rootedWhere(p, ids),
		p.bucket, manifest.NormalizePrefix(p.prefix), denied)
}
