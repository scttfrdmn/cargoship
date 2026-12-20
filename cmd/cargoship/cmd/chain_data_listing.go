package cmd

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chainObjectsStored returns which of keys, the data objects a check of a
// chain looks for and their alternates (chainSkipsStored), are stored in
// bucket, with their sizes, as existingObjects does, in fewer LISTs (#2298).
// existingObjects lists each upload root a key is in, and each key's
// alternates include its twin in the legacy //uploads/ tree (#1105), so a
// check of a chain of n versions cost 2 LISTs a version on every sync and
// ghostship cycle, with nothing changed too. The keys in the roots of one
// of prefix's uploads trees (manifest.UploadsPrefixes) are found here in one
// listing of that tree instead, from the first root they are in to the last
// (treeObjectsStored). No release since #1012 writes the legacy tree, so its
// listing is one LIST that finds nothing. Any other key, and every key of a
// tree whose listing S3 denies, is found by existingObjects, as before.
//
// Each object is still found by a listing made now: one deleted since an
// earlier check, by a `cargoship delete --allow-dependents` interrupted
// before it removed the manifest or a lifecycle rule, is reported missing
// (#2196), which a record of an earlier listing can't promise.
func chainObjectsStored(ctx context.Context, client s3ListObjectsAPI, bucket, prefix string, keys []string) (existingSet, error) {
	trees := manifest.UploadsPrefixes(prefix)
	inTree := make([]map[string]bool, len(trees)) // the keys of each tree's roots
	var rest []string
	for _, k := range keys {
		i := slices.IndexFunc(trees, func(lp string) bool {
			_, _, ok := manifest.UploadIDFromKey(lp, k)
			return ok
		})
		if i < 0 {
			rest = append(rest, k)
			continue
		}
		if inTree[i] == nil {
			inTree[i] = make(map[string]bool)
		}
		inTree[i][k] = true
	}
	found := make(existingSet)
	for i, want := range inTree {
		if len(want) == 0 {
			continue
		}
		got, err := treeObjectsStored(ctx, client, bucket, prefix, trees[i], want)
		if isAccessDenied(err) {
			// A role that may list an upload's root but not the tree it is
			// in is asked root by root, as before.
			rest = slices.AppendSeq(rest, maps.Keys(want))
			continue
		}
		if err != nil {
			return nil, err
		}
		for k, n := range got {
			found[k] = n
		}
	}
	if len(rest) > 0 {
		got, _, err := existingObjects(ctx, client, bucket, prefix, rest, nil)
		if err != nil {
			return nil, err
		}
		for k, n := range got {
			found[k] = n
		}
	}
	return found, nil
}

// treeObjectsStored returns which of want, keys in the roots of uploads in
// tree (an uploads prefix), are stored, with their sizes. It lists tree once,
// from the first of those roots to the last, which costs a LIST for each
// 1,000 objects there, where a listing of each root costs one LIST a root at
// least. Objects of other uploads between them are listed too: a root the
// chain doesn't read from, or another dataset's under the same prefix. So
// the listing stops once it has made as many LISTs as there are roots, a
// listing of each root's least, and each root it hasn't passed is listed on
// its own, from where it stopped. A check then costs at most one LIST a root
// more than a listing of each root does.
func treeObjectsStored(ctx context.Context, client s3ListObjectsAPI, bucket, prefix, tree string,
	want map[string]bool) (existingSet, error) {
	var roots []string
	for k := range want {
		if root, ok := uploadRootOf(prefix, k); ok && !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}
	slices.Sort(roots)
	found := make(existingSet)
	last := roots[len(roots)-1]
	in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(tree),
		StartAfter: aws.String(strings.TrimSuffix(roots[0], "/"))}
	pages := s3list.NewListObjectsV2Paginator(client, in)
	var at string // the last key listed
	for n := 0; pages.HasMorePages(); n++ {
		if n == len(roots) {
			return found, rootsFrom(ctx, client, bucket, roots, at, want, found)
		}
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", bucket, tree, err)
		}
		for _, o := range page.Contents {
			k := aws.ToString(o.Key)
			if k > last && !strings.HasPrefix(k, last) {
				return found, nil // past the last root
			}
			at = k
			if want[k] {
				found[k] = aws.ToInt64(o.Size)
			}
		}
	}
	return found, nil
}

// rootsFrom lists each of roots, sorted, that the listing of their tree
// didn't pass, at being the last key it listed, into found: the root at is
// in from after at, and each after it whole.
func rootsFrom(ctx context.Context, client s3ListObjectsAPI, bucket string, roots []string, at string,
	want map[string]bool, found existingSet) error {
	for _, root := range roots {
		in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root)}
		switch {
		case strings.HasPrefix(at, root):
			in.StartAfter = aws.String(at)
		case at > root:
			continue // passed
		}
		pages := s3list.NewListObjectsV2Paginator(client, in)
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return fmt.Errorf("list s3://%s/%s: %w", bucket, root, err)
			}
			for _, o := range page.Contents {
				if k := aws.ToString(o.Key); want[k] {
					found[k] = aws.ToInt64(o.Size)
				}
			}
		}
	}
	return nil
}
