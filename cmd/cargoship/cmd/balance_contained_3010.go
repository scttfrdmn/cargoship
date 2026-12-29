package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// balanceContainedIssue is the issue a balance's refusal of an object that
// isn't its upload's names.
const balanceContainedIssue = "https://github.com/scttfrdmn/cargoship/issues/3010"

// balanceOwnRoots returns the roots a balance of upload m, read under
// prefix, takes as that upload's own: its upload roots there, in either
// spelling (uploadRoots), and, for one a release before v0.44.0 stored
// rooted, its rooted roots (manifest.RootedUploadRoots). Every chunk an
// upload, a sync or a balance stores is in one of them (#3010).
func balanceOwnRoots(prefix string, m *manifest.Manifest) []string {
	return append(uploadRoots(prefix, m.UploadID), manifest.RootedUploadRoots(m)...)
}

// balanceTakenKeys returns, sorted, each once, the keys of the chunks of m
// that a balance takes as its upload's own (manifest.EntryOwners.Own),
// resolved as the balance resolves them (manifest.ResolveObjectKey): those
// it moves files out of, and deletes once it vacates them. A file is moved
// only out of a chunk whose entry has its key, so a direct upload's files,
// which no chunk holds, are none.
func balanceTakenKeys(m *manifest.Manifest) []string {
	owners := manifest.NewEntryOwners(m)
	seen := map[string]bool{}
	for i := range m.Chunks {
		if k := m.Chunks[i].S3Key; k != "" && owners.Own(k) {
			seen[manifest.ResolveObjectKey(m.Prefix, m.Bucket, k)] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// balanceForeignKey is a chunk a manifest names as its upload's own that a
// balance refuses to move files out of, and why (refuseBalanceForeign).
type balanceForeignKey struct {
	key string
	// held is the root of another upload, whose manifest is stored there,
	// that key is in; "" for a key outside the upload's own roots.
	held string
}

// refuseBalanceForeign returns the refusal of a balance of m, read under
// prefix in bucket from src, when m names as its upload's own a chunk that
// isn't (#3010): one outside the upload's own roots (balanceOwnRoots), as
// placeKey places it, as delete and dataset prune place what they remove
// (#2653, #2662); or one in them that is in the root of another upload whose
// manifest is stored there, nested in this upload's own
// (manifest.StoredUploads.Holding). A balance moved such a chunk's files
// into the upload and deleted it once it was vacated: a manifest planted by
// anyone who may write under the prefix (#1505) had it delete another
// dataset's chunk, silently, exit 0. It is checked before the balance plans
// anything. It returns nil for none, and err when stored can't tell whether
// another upload's manifest is stored in a root a chunk is in.
func refuseBalanceForeign(ctx context.Context, stored *manifest.StoredUploads, bucket, prefix string,
	m *manifest.Manifest, src manifest.ManifestSource) (refusal, err error) {
	own := balanceOwnRoots(prefix, m)
	trees := manifest.UploadsPrefixes(prefix)
	var found []balanceForeignKey
	for _, k := range balanceTakenKeys(m) {
		if !placeKey(own, trees, k).own {
			found = append(found, balanceForeignKey{key: k})
			continue
		}
		held, err := stored.Holding(ctx, k)
		if err != nil {
			return nil, fmt.Errorf("check whether another upload's manifest is stored where s3://%s/%s is: %w", bucket, k, err)
		}
		if held != "" && !slices.Contains(own, held) {
			found = append(found, balanceForeignKey{key: k, held: held})
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	return balanceForeignRefusal(bucket, m.UploadID, own[0], src.Key, found), nil
}

// balanceForeignRefusal is the refusal of the balance of upload id in
// bucket, whose own root is root and whose manifest is the object at
// manifestKey, over found, the chunks its manifest names as its own that
// aren't: each named, the first ten, with where it is, then how to tell
// whether the manifest is genuine, and what to do either way.
func balanceForeignRefusal(bucket, id, root, manifestKey string, found []balanceForeignKey) error {
	var b strings.Builder
	fmt.Fprintf(&b, "refusing to balance upload %s, so nothing was read or written: its manifest names %d chunk(s) as "+
		"this upload's own, which a balance would move files out of and delete once it vacated them, that aren't "+
		"this upload's. CargoShip stores an upload's chunks in its own root, s3://%s/%s, and in no other upload's "+
		"root nested in it, and a manifest rewritten by anyone who may write under the prefix can name another "+
		"dataset's chunks (%s):", id, len(found), bucket, root, balanceContainedIssue)
	var bases []string
	for i, f := range found {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", len(found)-10)
			break
		}
		switch r := uploadRootIn(f.key); {
		case f.held != "":
			fmt.Fprintf(&b, "\n  - s3://%s/%s: in s3://%s/%s, the root of another upload, whose manifest is stored there",
				bucket, f.key, bucket, f.held)
			bases = append(bases, nestedParent(f.held))
		case r != "":
			fmt.Fprintf(&b, "\n  - s3://%s/%s: outside this upload's root, in the upload root s3://%s/%s, which may be "+
				"that of the dataset at s3://%s/%s", bucket, f.key, bucket, r, bucket, strings.TrimSuffix(nestedParent(r), "/"))
			bases = append(bases, nestedParent(r))
		default:
			fmt.Fprintf(&b, "\n  - s3://%s/%s: outside this upload's root, in no upload root", bucket, f.key)
		}
	}
	fmt.Fprintf(&b, "\nTo tell whether the manifest is genuine: aws s3api head-object --bucket %s --key %s shows when it "+
		"was last written, and CloudTrail's PutObject events for that key say who wrote it. No release of CargoShip "+
		"writes a manifest that names such a chunk, so one that does was rewritten by something else.",
		shellarg.Quote(bucket), shellarg.Quote(manifestKey))
	slices.Sort(bases)
	for i, base := range slices.Compact(bases) {
		if i == 3 {
			break
		}
		fmt.Fprintf(&b, " cargoship list %s lists the dataset stored there, which may read them.",
			shellarg.Quote("s3://"+bucket+"/"+strings.TrimSuffix(base, "/")))
	}
	b.WriteString("\nWhat to do: don't balance this upload; no flag makes balance take those chunks, and nothing needs " +
		"a balance, which only evens out how an upload's files are spread over its shards. If the manifest isn't " +
		"genuine, the files it names in those chunks are another upload's, which a restore or verify of this upload " +
		"reads as its own: find out who rewrote it, and put back the manifest this upload's run wrote, from a copy or " +
		"an earlier object version you trust (aws s3api list-object-versions lists those, when the bucket keeps them).")
	return errors.New(b.String())
}

// keepNestedVacated returns keys, the vacated chunks of the upload whose own
// roots are own, read under prefix in bucket, that a balance is to delete,
// less those in, or beside, an upload root nested in its own that holds what
// CargoShip writes in an upload's root (nestedUploads, #2877), and what of
// those roots the kept ones touch (#3010). It lists each of own one of keys
// is in, just before the deletes: an upload whose manifest a balance's
// check before it planned found there (refuseBalanceForeign) is refused,
// but one still storing its first chunks, or whose manifest was stored
// since, isn't. A listing that fails is err, and the caller keeps them all.
func keepNestedVacated(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string, own,
	keys []string) (rest, kept []string, touched nestedTouched, err error) {
	if len(keys) == 0 {
		return keys, nil, nestedTouched{}, nil
	}
	n := newNestedUploads(prefix, keys, own)
	if err := n.lookObjects(ctx, client, bucket, keys, nestedSeen{}, false); err != nil {
		return nil, nil, nestedTouched{}, err
	}
	touched = n.touching(keys)
	if len(touched.roots) == 0 {
		return keys, nil, touched, nil
	}
	for _, k := range keys {
		if len(n.touching([]string{k}).roots) > 0 {
			kept = append(kept, k)
		} else {
			rest = append(rest, k)
		}
	}
	return rest, kept, touched, nil
}

// keepNestedOrSay is keepNestedVacated, which it says on w: the chunks it
// keeps, or, when it couldn't look, that it keeps them all. It returns those
// a balance may delete.
func keepNestedOrSay(ctx context.Context, w io.Writer, client s3.ListObjectsV2APIClient, bucket, prefix string, own,
	keys []string) []string {
	rest, kept, touched, err := keepNestedVacated(ctx, client, bucket, prefix, own, keys)
	if err != nil {
		_, _ = fmt.Fprintf(w, "Warning: unable to look for an upload stored inside this upload's root (%s), which may "+
			"hold some of the %d vacated chunk(s), so each is left in place: %v\n", nestedUploadsIssue, len(keys), err)
		return nil
	}
	printKeptNested(w, bucket, kept, touched)
	return rest
}

// printKeptNested warns on w that a balance left kept, vacated chunks in, or
// beside, the nested upload roots of touched in bucket (keepNestedVacated),
// with those roots, the commands that check what each holds, and when the
// chunks may be removed by hand.
func printKeptNested(w io.Writer, bucket string, kept []string, touched nestedTouched) {
	if len(kept) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Warning: left %d vacated chunk(s) in place, which may be another upload's: each is in, or beside, "+
		"an upload root inside this upload's own, uploads/<id>/ below it, that holds what CargoShip writes in an "+
		"upload's root, %s, and this upload's manifest named it as its own (%s, %s). The root(s):", len(kept),
		nestedMarks(false), balanceContainedIssue, nestedUploadsIssue)
	touched.list(&b, bucket, "\n  - ", "\n  ")
	b.WriteString("\nThe chunk(s) left:")
	for i, k := range kept {
		if i == 10 {
			fmt.Fprintf(&b, "\n  ... and %d more", len(kept)-10)
			break
		}
		fmt.Fprintf(&b, "\n  - s3://%s/%s", bucket, k)
	}
	b.WriteString("\nThe balance's new chunks hold the files it moved out of them, so this upload no longer names them. " +
		"Check each root before you remove anything there. cargoship list lists an upload only once it has saved its " +
		"final manifest, and fails on one still running or interrupted; aws s3 ls --recursive lists every object a " +
		"root holds, and when each was written; aws s3api list-multipart-uploads lists a chunk still being stored " +
		"there; CloudTrail's PutObject events say who wrote them:")
	touched.checks(&b, bucket)
	b.WriteString("\nIf another upload is stored there, or anything there is recent, leave them: they are that " +
		"upload's. Only once you are sure none is may you remove them by hand.")
	_, _ = fmt.Fprintln(w, b.String())
}
