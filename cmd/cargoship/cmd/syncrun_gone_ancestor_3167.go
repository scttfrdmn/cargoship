package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3167: a fleet writer's cycle (runOneSync: sync run and ghostship run) that
// reads its versions from S3 finds the chain of the version it builds on
// broken when an ancestor's manifest can't be fetched. Before #3167 a writer
// with #1561's policy, which may GET its manifests at their keys alone, met
// a deleted ancestor as a denial, of its read at the key before #1012, so
// its manifest cache stood in, found the version gone (readEntryChain), and
// the cycle uploaded a full version, as #2012 means it to. That read is gone,
// and the same writer met it as NoSuchKey, which refused the cycle, every
// cycle, until an operator ran sync --force. One rule holds now, whichever
// way the read failed:
//
//   - gone: the GET failed (NoSuchKey or AccessDenied), and a listing of the
//     ancestor's root, uploads/<id>/, shows no manifest.* object. The cycle
//     uploads a full version that continues the dataset, with the warning a
//     gone version gives (goneAncestorError), as the cache's reading does. A
//     full version builds on nothing, so the missing link costs it nothing.
//   - unknown: the listing fails, or shows a manifest object the GET didn't
//     read. The cycle is refused, with its way on (ancestorUnreadError),
//     never built on the cache: the ancestor may be there.
//
// An interactive `cargoship sync` refuses a chain it can't resolve, as
// before, with --force as its way on: it doesn't use this rule.

// goneAncestorError is resolveSyncPredecessor's error of a chain whose
// ancestor id is gone, by the rule above: the cycle uploads a full version
// that continues head's dataset (resolvePreviousManifest).
type goneAncestorError struct {
	head  *manifest.Manifest
	id    string
	where string // the ancestor's root, as a URL
	err   error  // the failed fetch
}

func (e *goneAncestorError) Error() string {
	return fmt.Sprintf("the chain of upload %s runs through upload %s, whose manifest is no longer in %s: %v",
		e.head.UploadID, e.id, e.where, e.err)
}

// cause is the clause a cycle's warning and refusal say of e
// (cachedParentCheck.cause).
func (e *goneAncestorError) cause() string {
	return fmt.Sprintf("upload %s, the newest version of this source, chains through upload %s, whose manifest is no "+
		"longer in %s (deleted, as `cargoship delete --allow-dependents` deletes a version others build on), so the "+
		"dataset as stored doesn't restore", e.head.UploadID, e.id, e.where)
}

// ancestorUnreadError is a chain whose ancestor's manifest couldn't be read,
// err, and couldn't be found gone, why: the cycle is refused. It doesn't
// unwrap to err, so a denial of the read doesn't let the manifest cache
// stand in (resolvePreviousManifest): the ancestor may be stored.
type ancestorUnreadError struct {
	err error
	why string
}

func (e *ancestorUnreadError) Error() string { return e.err.Error() + "; " + e.why }

// judgeBrokenChain judges err, the error of resolving the chain of head,
// the newest version of the source s lists, by the rule above. It returns
// err when its ancestor's fetch failed in another way, or when head is nil.
func judgeBrokenChain(ctx context.Context, s syncManifestStore, head *manifest.Manifest, err error) error {
	var a *manifest.AncestorFetchError
	if head == nil || !errors.As(err, &a) || !manifest.IsNotFound(a.Err) && !isAccessDenied(a.Err) {
		return err
	}
	root := manifest.UploadsPrefix(s.prefix) + a.UploadID + "/"
	where := manifest.ShownURL(s.bucket, root)
	keys, lerr := firstKeys(ctx, s.s3, s.bucket, root+"manifest.", 1)
	switch {
	case lerr != nil:
		return &ancestorUnreadError{err: err, why: fmt.Sprintf("whether upload %s's manifest is gone couldn't be "+
			"told: %v", a.UploadID, lerr)}
	case len(keys) > 0:
		return &ancestorUnreadError{err: err, why: fmt.Sprintf("a listing finds %s, which the read didn't, so "+
			"upload %s may be stored", manifest.ShownURL(s.bucket, keys[0]), a.UploadID)}
	}
	return &goneAncestorError{head: head, id: a.UploadID, where: where, err: a.Err}
}
