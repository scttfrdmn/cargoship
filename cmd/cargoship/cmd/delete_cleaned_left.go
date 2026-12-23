package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// cleanedLeft is what a delete of an upload under a prefix path.Join changes
// leaves in the upload's root under the prefix as path.Join cleaned it,
// x/y/uploads/<id>/ under x//y, where a direct upload before v0.52.0 stored
// its files, when the manifest read records none there (#2688). root is that
// root, "" when there is nothing to say; listed is what it holds, sorted;
// keys is those of listed the delete doesn't take (leaving); denied is S3's
// refusal to list it.
type cleanedLeft struct {
	root   string
	listed []string
	keys   []string
	denied error
}

// listCleanedLeft lists the root under the prefix cleaned of upload uploadID,
// read from prefix in bucket, when cleaned, the files the deletion's record
// counts there (withCleanedCopies), counts none of the upload's. That is so
// of a chunked manifest, of whatever upload it was, which a writer replaced
// a direct upload's with, as anyone who may PutObject under the prefix can:
// delete looked only for the files a direct manifest records there
// (uploadCleanedCopies, cleanedFilesOf), took the manifest and the chunk it
// named, and said "Deletion complete!", while the files the direct upload
// stored there stay stored and billed, and no manifest names them. The
// record found nothing of the upload left, and closed its entry whole, which
// errs low. What the root holds is said, and isn't deleted: it is named by
// no manifest delete reads. deleting is the keys the delete takes, left out
// (leaving). A listing S3 denies is said; any other failure is returned.
//
// #2782 review, round 2: no manifest in the root excuses it. Read by name, a
// planted "{}" did; read and judged, a manifest of nothing but the upload's
// ID and the prefix cleaned did, while a genuine one that couldn't be read,
// encrypted or a copy, didn't. So every object there the delete doesn't
// take counts on the upload's entry, whatever manifest is there (bound),
// which errs high where the root is another upload's. The delete lists it
// once the keys it takes are final, after deletablePriors and
// derivedRefusal: listed before, an object at a key it looked at and then
// kept was left out of both.
func listCleanedLeft(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix, uploadID string,
	cleaned map[uploadAt]cleanedFiles, deleting []string) (cleanedLeft, error) {
	root := cleanedUploadRoot(prefix, uploadID)
	if _, bound := cleaned[uploadAt{prefix: manifest.NormalizePrefix(prefix), id: uploadID}]; root == "" || bound {
		return cleanedLeft{}, nil
	}
	objects, err := listObjectsUnder(ctx, client, bucket, []string{root})
	switch {
	case isAccessDenied(err):
		return cleanedLeft{root: root, denied: err}, nil
	case err != nil:
		return cleanedLeft{}, err
	}
	return cleanedLeft{root: root, listed: slices.Sorted(maps.Keys(objects))}.leaving(deleting), nil
}

// leaving is l, its keys those it listed that deleting, the keys a delete
// takes, doesn't hold.
func (l cleanedLeft) leaving(deleting []string) cleanedLeft {
	taken := make(map[string]bool, len(deleting))
	for _, k := range deleting {
		taken[k] = true
	}
	l.keys = slices.DeleteFunc(slices.Clone(l.listed), func(k string) bool { return taken[k] })
	return l
}

// bound is cleaned with the upload's root there bound, when l says anything
// of it: each object l keeps there counted as the upload's, in files/ and
// outside it, where v0.31.0 to v0.43.x stored a direct upload's files
// (#2782 review, 1), whatever manifest the root holds (cleanedFiles.unheld,
// round 2). So the record counts what is left there as the upload's, and
// keeps its entry open on it. No rule of a resume's sweep counts more there
// (cleanedFiles.swept), as it takes a root that holds an object named like
// a manifest for an upload's. With S3 denying the listing of that root, it
// leaves the upload out, its entries open as they are, and says so, though
// S3 lets the record's own listing through (cleanedFiles.denied, round 2):
// what was there can't be told.
func (l cleanedLeft) bound(cleaned map[uploadAt]cleanedFiles, prefix, uploadID string) map[uploadAt]cleanedFiles {
	if l.root == "" || l.denied == nil && len(l.keys) == 0 {
		return cleaned
	}
	out := maps.Clone(cleaned)
	if out == nil {
		out = map[uploadAt]cleanedFiles{}
	}
	files := make(map[string]bool, len(l.keys))
	for _, k := range l.keys {
		files[k] = true
	}
	out[uploadAt{prefix: manifest.NormalizePrefix(prefix), id: uploadID}] = cleanedFiles{root: l.root,
		at:    uploadAt{prefix: manifest.NormalizePrefix(manifest.CleanedPrefix(prefix)), id: uploadID},
		files: files, unheld: true, denied: l.denied}
	return out
}

// print says on w what l leaves stored and billed in bucket, for an upload
// read from prefix. It may be another upload's, so nothing says to remove
// it (#2782 review, round 2).
func (l cleanedLeft) print(w io.Writer, bucket, prefix string) {
	where := fmt.Sprintf("where a direct upload of a release from v0.31.0 to v0.51.1 to s3://%s/%s stored its files",
		bucket, manifest.NormalizePrefix(prefix))
	switch {
	case l.denied != nil:
		_, _ = fmt.Fprintf(w, "   Not looked at:    s3://%s/%s, %s: S3 denied listing it (%v). The manifest read records no file "+
			"there, so delete takes nothing from it, and what is there, which may be another upload's, stays stored and billed. "+
			"With a budget store, this deletion isn't recorded, and this upload's entries stay open as they are\n", bucket,
			l.root, where, l.denied)
	case len(l.keys) > 0:
		_, _ = fmt.Fprintf(w, "   Not deleted:      %d object(s) under s3://%s/%s, %s. The manifest read records none of them, so "+
			"delete doesn't take them, and they stay stored and billed; they may be another upload's. With a budget store, "+
			"this upload's budget entry stays open on them until they are gone:\n", len(l.keys), bucket, l.root, where)
		listObjectURLs(w, bucket, l.keys)
	}
}
