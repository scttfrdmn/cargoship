package cmd

// #3168 D2: a release before v0.58.0 wrote an upload under whichever
// spelling of its prefix it was given, and one before v0.52.0 stored a
// direct upload's files under the prefix as path.Join cleaned it, apart
// from its manifest: an upload root at the canonical spelling that holds no
// manifest may hold the objects of an upload whose manifest is under
// another spelling of the prefix, which S3 keys apart, or in a tree where
// such a release joined the prefix as typed (manifest.PreFloorTrees). A
// destroyer that would take that root's objects for no upload's looks in
// both first, with the one look every such command makes
// (manifest.CheckOldLayouts, judgeOldLayouts), and refuses what it finds as
// the format floor refuses what such a release wrote.

import (
	"context"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// refuseScuttleOldLayouts refuses a scuttle in bucket, before it deletes
// anything, in a dry run too, when an upload root among objects, what it
// listed, holds no final manifest or control object of its upload
// (manifestlessRoots), and the upload's root where a release before v0.58.0
// may have stored its manifest, under another spelling of its prefix or in
// a pre-floor tree, holds an object, or can't be looked in, or its look
// fails (judgeOldLayouts, #3168 D2): the scuttle would delete what the
// manifest there names.
func refuseScuttleOldLayouts(ctx context.Context, c *s3.Client, bucket string,
	objects []types.Object) error {
	keys := make([]string, len(objects))
	for i, o := range objects {
		keys[i] = aws.ToString(o.Key)
	}
	for _, u := range manifestlessRoots(keys) {
		if err := judgeOldLayouts(ctx, io.Discard, c, bucket, u.prefix, u.id, "", false); err != nil {
			return err
		}
	}
	return nil
}

// manifestlessRoots is, sorted, the upload roots keys are objects of, each
// key of the outermost upload it may be an object of (candidatesOfKey)
// whose ID is a path segment (manifest.IsUploadIDSegment), whose final
// manifest or control object isn't among keys (sweptUploads).
func manifestlessRoots(keys []string) []uploadAt {
	held := map[uploadAt]bool{}
	for _, u := range sweptUploads(slices.Values(keys)) {
		held[u] = true
	}
	roots := map[uploadAt]bool{}
	for _, k := range keys {
		for _, c := range candidatesOfKey(k) {
			if manifest.IsUploadIDSegment(c.upload.id) {
				if !held[c.upload] {
					roots[c.upload] = true
				}
				break
			}
		}
	}
	return slices.SortedFunc(maps.Keys(roots), compareUploadAt)
}

// sweptUploads is, sorted, the uploads whose final manifest or control
// object (isUploadControlObject: a partial manifest, as an interrupted
// upload leaves) is among keys, those of everything under a prefix a sweep
// deletes. A key is an object of the outermost of the uploads it may be an
// object of (candidatesOfKey) that is one, as uploadOwners takes it, and
// an upload's ID is a path segment (manifest.IsUploadIDSegment).
//
// #2141 (c) review, I1 (a): a key under an upload's root is that upload's
// object, whatever its name holds below it. A direct upload of a tree that
// holds static/uploads/2024/manifest.json, a web app's, stores it at
// p/uploads/V/files/static/uploads/2024/manifest.json, which is V's file.
// Every candidate of each key was taken, so it was taken for the manifest of
// an upload 2024 at p/uploads/V/files/static: a scuttle of p listed that
// one's roots too, and under a role that denies those, refused,
// naming a manifest that records upload "", not "2024".
func sweptUploads(keys iter.Seq[string]) []uploadAt {
	isManifest := func(c keyCandidate) bool {
		return (isFinalManifestName(c.name) || isUploadControlObject(c.name)) && manifest.IsUploadIDSegment(c.upload.id)
	}
	listed := slices.Collect(keys)
	candidates := map[uploadAt]bool{}
	for _, k := range listed {
		for _, c := range candidatesOfKey(k) {
			if isManifest(c) {
				candidates[c.upload] = true
			}
		}
	}
	uploads := map[uploadAt]bool{}
	for _, k := range listed {
		for _, c := range candidatesOfKey(k) {
			if !candidates[c.upload] {
				continue
			}
			if isManifest(c) {
				uploads[c.upload] = true
			}
			break // the outermost upload k may be an object of: k is that one's
		}
	}
	return slices.SortedFunc(maps.Keys(uploads), compareUploadAt)
}

// judgeOldLayouts is what a destroyer makes of the one look in upload id's
// root, or the uploads/ tree for an id of "", wherever a release before
// v0.58.0 stored an upload of prefix in bucket and no release since reads
// one, in the pre-floor trees and under the other spellings of the prefix
// (manifest.CheckOldLayouts, #3168 D2): it refuses what is found, a look
// that failed, and one S3 denied unless allowed, by allowFlag ("" for
// none); each warning goes to w. A nil client looks nowhere.
func judgeOldLayouts(ctx context.Context, w io.Writer, c *s3.Client, bucket, prefix, id, allowFlag string,
	allowed bool) error {
	if c == nil {
		return nil
	}
	warnings, err := manifest.CheckOldLayouts(ctx, c, bucket, prefix, id).Judge(manifest.PreFloorDestroys,
		allowFlag, allowed)
	for _, line := range warnings {
		_, _ = fmt.Fprintln(w, line)
	}
	return err
}
