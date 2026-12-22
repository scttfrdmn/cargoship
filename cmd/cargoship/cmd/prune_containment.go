package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prunedObject is a data object a prune would delete, one a pruned version's
// manifest names, that is in none of the pruned versions' own roots (#2662).
type prunedObject struct {
	key string
	by  []string // the pruned versions whose manifests name it
	// root is the ID of the upload whose uploads/<id>/ under the prefix, in
	// either form, holds it, under a name no manifest object has; "" for an
	// object in no such root, or that is another upload's manifest object.
	root string
	// manifestObject is set for another upload's manifest object, which no
	// manifest names as data.
	manifestObject bool
	// live is set once the prune finds a manifest stored in that root
	// (refusePrunedOutside).
	live bool
}

// prunedOutside returns, sorted by key, the data objects of plan
// (manifest.PrunePlan.PrunableObjectKeys), read under prefix, that are in
// none of the pruned versions' roots: uploads/<id>/ in either form
// (uploadRoots), and, for a direct file a release before #2052 stored, its
// version's root under the prefix as path.Join cleaned it
// (manifest.ObjectKeys.InCleanedPrefix), which deletablePriors guards as
// before. A key under the prefix cleaned that is another upload's is read
// under the prefix as typed (#2088 review, H1), so it is in no root here. A manifest's keys are whatever its writer wrote, and one planted
// under the prefix by anyone who may PutObject named other objects of the
// bucket, which the operator's prune deleted (#2662).
func prunedOutside(prefix string, plan *manifest.PrunePlan) []prunedObject {
	var roots []string
	for _, m := range plan.Prune {
		roots = append(roots, uploadRoots(prefix, m.UploadID)...)
	}
	by := map[string][]string{}
	cleaned := map[string]bool{}
	for _, m := range plan.Prune {
		at := manifest.NewObjectKeys(m, m.Prefix)
		for _, k := range manifest.OwnObjectKeys(m, m.Prefix) {
			if !slices.Contains(by[k], m.UploadID) {
				by[k] = append(by[k], m.UploadID)
			}
			if at.InCleanedPrefix(k) {
				cleaned[k] = true
			}
		}
	}
	trees := manifest.UploadsPrefixes(prefix)
	var out []prunedObject
	for _, k := range plan.PrunableObjectKeys() {
		if cleaned[k] || len(underRoots([]string{k}, roots)) > 0 {
			continue
		}
		o := prunedObject{key: k, by: by[k]}
		for _, t := range trees {
			id, name, ok := manifest.UploadIDFromKey(t, k)
			if !ok || !manifest.IsUploadIDSegment(id) {
				continue
			}
			if manifest.IsManifestObjectName(name) {
				o.manifestObject = true
			} else {
				o.root = id
			}
			break
		}
		out = append(out, o)
	}
	return out
}

// refusePrunedOutside refuses the prune of dataset datasetID, read under
// prefix in bucket, when a data object it would delete is outside every root
// a version it removes stores its objects in (prunedOutside), and no other
// manifest of all names it (#2662). One that another manifest names is
// kept: the prune never deletes it (keysNotNamedBy). Of the rest, one in the
// uploads/<id>/ of another upload of the prefix holding no manifest, final or
// partial, under any spelling a LIST of it shows
// (manifest.StoredUploads.Holding), is a pruned ancestor's, which a version
// an earlier prune compacted names (#1022), and is taken. Any other that is
// stored, by a HEAD of it, is refused, whatever the flags: one in no
// upload's root, another upload's manifest object, or one in the root of an
// upload whose manifest is stored there. One that isn't stored refuses
// nothing: the prune deletes nothing there. changed says what the prune
// changed so far, as the refusal says it.
//
// A root that holds no manifest may also be a run's that hasn't saved its
// first one (#1691), whose objects nothing here tells apart from a pruned
// ancestor's. Prune takes them as v0.54.0 did, as it takes the window from
// its checks to its deletes (relistUnchanged).
func refusePrunedOutside(ctx context.Context, client *s3.Client, bucket, prefix, datasetID, changed string,
	plan *manifest.PrunePlan, all []*manifest.Manifest) error {
	outside := prunedOutside(prefix, plan)
	if len(outside) == 0 {
		return nil
	}
	keys := make([]string, len(outside))
	for i, o := range outside {
		keys[i] = o.key
	}
	free := map[string]bool{}
	for _, k := range keysNotNamedBy(keys, all, plan.Prune, prefix) {
		free[k] = true
	}
	unable := func(o prunedObject, what string, err error) error {
		return fmt.Errorf("refusing to prune dataset %s, so %s: unable to tell %s s3://%s/%s, which a version it "+
			"removes names: %w", datasetID, changed, what, bucket, o.key, err)
	}
	stored := manifest.NewStoredUploads(client, bucket)
	var refused []prunedObject
	for _, o := range outside {
		if !free[o.key] {
			continue
		}
		if o.root != "" {
			live, err := rootHoldsManifest(ctx, stored, o)
			if err != nil {
				return unable(o, "whether an upload's manifest is stored in the root of", err)
			}
			if !live {
				continue
			}
			o.live = true
		}
		_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(o.key)})
		switch {
		case manifest.IsNotFound(err):
			continue
		case err != nil:
			return unable(o, "whether S3 stores", err)
		}
		refused = append(refused, o)
	}
	if len(refused) == 0 {
		return nil
	}
	return prunedOutsideRefusal(bucket, prefix, datasetID, changed, refused)
}

// rootHoldsManifest reports whether an upload's manifest, final or partial,
// is stored in a root o is in, o.root's in either form among them
// (manifest.StoredUploads.Holding).
func rootHoldsManifest(ctx context.Context, stored *manifest.StoredUploads, o prunedObject) (bool, error) {
	root, err := stored.Holding(ctx, o.key)
	return root != "", err
}

// prunedOutsideRefusal is the refusal of the prune of dataset datasetID for
// refused, the objects refusePrunedOutside refuses, in bucket under prefix.
// changed says what the prune changed so far.
func prunedOutsideRefusal(bucket, prefix, datasetID, changed string, refused []prunedObject) error {
	var b strings.Builder
	fmt.Fprintf(&b, "refusing to prune dataset %s, so %s: the manifests of the versions it removes name %d data "+
		"object(s) outside the roots those versions store their objects in, which no other manifest here names "+
		"(https://github.com/scttfrdmn/cargoship/issues/2662). CargoShip has stored every upload's objects in its own "+
		"%s<id>/ since v0.31.0, and a version a prune compacted names its pruned ancestors' in theirs, which hold no "+
		"manifest; a manifest planted under the prefix by anyone who may write there can name any object of the "+
		"bucket. Find out who wrote those manifests before you change anything; no flag prunes past this. A direct "+
		"upload before v0.31.0 stored each file at <prefix>/<path>: to remove such a version, write a full version "+
		"of the dataset (sync --force), then delete the versions before it, newest first, with cargoship delete:",
		datasetID, changed, len(refused), manifest.UploadsPrefix(prefix))
	for i, o := range refused {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", len(refused)-10)
			break
		}
		where := "in no upload's root"
		switch {
		case o.live:
			where = fmt.Sprintf("in the uploads/<id>/ of upload %s, whose manifest is stored there", o.root)
		case o.manifestObject:
			where = "another upload's manifest object"
		}
		fmt.Fprintf(&b, "\n  - s3://%s/%s, named by version %s: %s", bucket, o.key, strings.Join(o.by, ", "), where)
	}
	return errors.New(b.String())
}
