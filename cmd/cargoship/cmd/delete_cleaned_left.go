package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// cleanedLeft is what a delete of an upload under a prefix path.Join changes
// leaves in the upload's root under the prefix as path.Join cleaned it,
// x/y/uploads/<id>/ under x//y, where a direct upload before v0.52.0 stored
// its files, when the manifest read records none there (#2688). root is that
// root, "" when there is nothing to say; keys is what it holds that the
// delete doesn't take, sorted; denied is S3's refusal to list it.
type cleanedLeft struct {
	root   string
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
// no manifest delete reads. One that holds a final manifest or control
// object of the upload at the prefix cleaned is that upload's, as the record
// takes it (uploadOwners.withCleaned), and is none of this delete's.
// deleting is the keys the delete takes, left out. A listing S3 denies is
// said; any other failure is returned.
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
	if holdsOwnManifest(objects, uploadAt{prefix: manifest.NormalizePrefix(manifest.CleanedPrefix(prefix)), id: uploadID}) {
		return cleanedLeft{}, nil
	}
	for _, k := range deleting {
		delete(objects, k)
	}
	if len(objects) == 0 {
		return cleanedLeft{}, nil
	}
	return cleanedLeft{root: root, keys: slices.Sorted(maps.Keys(objects))}, nil
}

// bound is cleaned with the upload's root there bound, when l says anything
// of it: no file of it recorded, and its files/ root swept by the rule a
// resume's sweep keeps and books objects by (deletionRecord.sweptKept), as a
// scuttle's record binds an upload whose manifest records none there
// (bindKeptCleaned, #2656). So the record counts what is left there as the
// upload's, and keeps its entry open on it; and, with S3 denying the listing
// of that root, it leaves the upload out, its entries open as they are, and
// says so (deletionRecord.listCleaned), as what is left of it can't be told.
func (l cleanedLeft) bound(cleaned map[uploadAt]cleanedFiles, prefix, uploadID string) map[uploadAt]cleanedFiles {
	if l.root == "" {
		return cleaned
	}
	out := maps.Clone(cleaned)
	if out == nil {
		out = map[uploadAt]cleanedFiles{}
	}
	out[uploadAt{prefix: manifest.NormalizePrefix(prefix), id: uploadID}] = cleanedFiles{root: l.root,
		at:    uploadAt{prefix: manifest.NormalizePrefix(manifest.CleanedPrefix(prefix)), id: uploadID},
		files: map[string]bool{}, swept: manifest.CleanedFilesRoot(prefix, uploadID)}
	return out
}

// print says on w what l leaves stored and billed in bucket, for an upload
// read from prefix, and how to remove it: once the delete removes the
// manifest, nothing names it.
func (l cleanedLeft) print(w io.Writer, bucket, prefix string) {
	where := fmt.Sprintf("where a direct upload of a release from v0.31.0 to v0.51.1 to s3://%s/%s stored its files",
		bucket, manifest.NormalizePrefix(prefix))
	switch {
	case l.denied != nil:
		_, _ = fmt.Fprintf(w, "   Not looked at:    s3://%s/%s, %s: S3 denied listing it (%v). The manifest read records no file "+
			"there, so delete takes nothing from it, and what is there stays stored and billed, named by no manifest once this "+
			"one is deleted. If it holds this upload's files, remove them by hand (%s)\n", bucket, l.root, where, l.denied,
			pipeline.StrayPrefixRemovalGuide)
	case len(l.keys) > 0:
		_, _ = fmt.Fprintf(w, "   Not deleted:      %d object(s) under s3://%s/%s, %s. The manifest read records none of them, so "+
			"delete doesn't take them, and they stay stored and billed, named by no manifest once this one is deleted. If they "+
			"are this upload's files, remove them by hand (%s):\n", len(l.keys), bucket, l.root, where,
			pipeline.StrayPrefixRemovalGuide)
		listObjectURLs(w, bucket, l.keys)
	}
}
