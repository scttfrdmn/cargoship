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

// unrootedSamples is how many of the objects a manifest names in its
// upload's root under the prefix unrootedUnshown HEADs, as a read samples a
// version's data.
const unrootedSamples = 3

// unrootedUnshown says why m, a plaintext manifest read at key in bucket
// under prefix, which records the prefix as typed and names no key under a
// rooted root, doesn't show that none of the upload it records is under its
// rooted roots, or "" when it does (#2656). Where S3 denies listing those
// roots, `budget reconcile` and a scuttle took its word: a v0.44.0-v0.51.1
// resume of a state a release before v0.44.0 saved for s3://b//p recorded
// "/p", stored its data under /p/uploads/<id>/, and the chunks it made under
// p/uploads/<id>/, and anyone who may PutObject under p could store its
// manifest again to record p and name nothing, or name those chunks. The
// reconcile then booked the data under /p/uploads/<id>/ deleted, and the
// scuttle closed the entry, while it stays billed.
//
// So the manifest shows it only when it is one a read trusts, judged as a
// read judges it by how it and its data are stored (ManifestStorageGuard),
// and names an object stored in the upload's root under the prefix
// (manifest.UploadsPrefixes), or a direct file in its root under the prefix
// as path.Join cleaned it (ObjectKeys.InCleanedPrefix), which the guard
// judges as its own data too: one stored outside the KMS key of the data it
// names, or naming none of it, doesn't. A manifest outside KMS naming an
// object stored outside KMS can't be told from a genuine one (#1505); only the
// bucket's controls close that. It HEADs the manifest, and up to
// unrootedSamples objects it names there, each at the other keys a read looks
// for it at too. err is a HEAD that failed other than for a missing object or
// a refusal.
func unrootedUnshown(ctx context.Context, c manifest.S3ObjectReader, bucket, prefix, key string,
	m *manifest.Manifest) (string, error) {
	id := m.UploadID
	g := manifest.NewManifestStorageGuard(c, bucket, prefix, id).Chain(manifest.NewReadChain(prefix,
		[]*manifest.Manifest{m}, map[string]manifest.ManifestSource{id: {Bucket: bucket, Key: key}}))
	switch err := g.CheckChain(ctx); {
	case errors.Is(err, manifest.ErrManifestDowngrade):
		return fmt.Sprintf("its manifest %q isn't one a read trusts (%v)", "s3://"+bucket+"/"+key, err), nil
	case err != nil:
		return fmt.Sprintf("whether its manifest %q is one a read trusts can't be told (%v)", "s3://"+bucket+"/"+key,
			err), nil
	}
	at := manifest.NewObjectKeys(m, prefix)
	var roots []string
	for _, base := range manifest.UploadsPrefixes(prefix) {
		roots = append(roots, base+id+"/")
	}
	// A direct file a release before #2052 stored under the prefix as
	// path.Join cleaned it, x/y/uploads/<id>/files/... for x//y, is in the
	// upload's root there (InCleanedPrefix); one shaped as a chunk or a
	// manifest there may be another upload's, and a rooted key is never this
	// upload's.
	inRoot := func(k string) bool {
		return slices.ContainsFunc(roots, func(r string) bool { return strings.HasPrefix(k, r) }) ||
			at.InCleanedPrefix(k) && !at.OwnObjectInCleanedPrefix(k) && !strings.HasPrefix(k, "/")
	}
	var named []string
	for _, k := range manifestObjectKeys(m) {
		if k = at.Key(k); len(named) < unrootedSamples && !slices.Contains(named, k) && inRoot(k) {
			named = append(named, k)
		}
	}
	where := "s3://" + bucket + "/" + manifest.NormalizePrefix(prefix)
	var refused error
	for _, k := range named {
		for _, try := range append([]string{k}, at.Alternates(k)...) {
			_, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(try)})
			switch {
			case err == nil:
				return "", nil
			case manifest.IsNotFound(err):
			case isAccessDenied(err):
				refused = err
			default:
				return "", fmt.Errorf("read how s3://%s/%s is stored: %w", bucket, try, err)
			}
		}
	}
	if refused != nil {
		return fmt.Sprintf("S3 refused a HEAD of the objects its manifest %q names in its root under %q (%v), which "+
			"would show that it is the upload's own, not one stored again in its place", "s3://"+bucket+"/"+key, where, refused), nil
	}
	return fmt.Sprintf("its manifest names no object stored in its root under %q, which would show that it is the "+
		"upload's own, not one stored again in its place", where), nil
}

// manifestObjectKeys is the chunk and file keys m records, chunks first, as
// recorded.
func manifestObjectKeys(m *manifest.Manifest) []string {
	keys := make([]string, 0, len(m.Chunks)+len(m.Files))
	for i := range m.Chunks {
		if k := m.Chunks[i].S3Key; k != "" {
			keys = append(keys, k)
		}
	}
	for i := range m.Files {
		if k := m.Files[i].S3Key; k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}
