package cmd

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3166 review round 11, rule A: delete and dataset prune with
// --allow-nested-uploads deleted an upload stored in a root nested in their
// own, its manifests too, without reading them, so one a later release
// wrote went with them. Each manifest, final or partial, in a nested root
// what they delete touches is read first, and one a later release wrote
// refuses the command whatever its flags: an upload that release stores is
// there. One a release before v0.58.0 wrote, or one that can't be read for
// another reason, keeps the flag's way: the operator asks for the deletion.

// nestedManifestRead reads the manifest, partial or final, of upload id
// stored under prefix; only its error is used (nestedFloor).
type nestedManifestRead func(ctx context.Context, prefix, id string, partial bool) error

// nestedFloor reads the manifests in the nested roots a command touches, in
// bucket, for the later release's manifests among them (later).
type nestedFloor struct {
	bucket string
	read   nestedManifestRead
}

// newNestedFloor is the nestedFloor of a command that reads with s3Client
// and kmsClient in bucket, as delete and restore read an upload's manifests.
func newNestedFloor(s3Client *s3.Client, kmsClient *kms.Client, bucket string) *nestedFloor {
	return &nestedFloor{bucket: bucket, read: func(ctx context.Context, prefix, id string, partial bool) error {
		if partial {
			_, err := manifest.DownloadPartialManifestFromS3WithDecryption(ctx, s3Client, kmsClient, bucket, prefix, id)
			return err
		}
		// A copy records another upload ID: its floor is judged all the same.
		_, _, err := manifest.DownloadFromS3WithOptions(ctx, s3Client, kmsClient, bucket, prefix, id,
			manifest.DownloadOptions{AllowRelocated: true})
		return err
	}}
}

// nestedRootUpload returns the prefix and the upload ID of root, a nested
// upload root, <prefix>/uploads/<id>/ (rootsOf), the pre-#1012 spelling,
// <prefix>//uploads/<id>/, read under <prefix> too.
func nestedRootUpload(root string) (prefix, id string) {
	id = path.Base(strings.TrimSuffix(root, "/"))
	return strings.TrimRight(strings.TrimSuffix(root, uploadsSegment+id+"/"), "/"), id
}

// later returns the refusals of the manifests in t's roots a later release
// wrote (floor.ErrNewer), one for each root, in t's order, read now: a
// command calls it for each look. A root's manifests are those it holds
// directly (nestedUploadMarker), final and partial.
func (f *nestedFloor) later(ctx context.Context, t nestedTouched) []error {
	if f == nil {
		return nil
	}
	var later []error
	for _, r := range t.roots {
		var final, partial string // the key of each it holds
		for _, k := range r.objects {
			name := strings.TrimPrefix(k, r.root)
			switch {
			case isFinalManifestName(name) && final == "":
				final = k
			case isPartialManifestName(name) && partial == "":
				partial = k
			}
		}
		prefix, id := nestedRootUpload(r.root)
		if final != "" {
			// Its read names the object it refuses.
			if err := f.read(ctx, prefix, id, false); errors.Is(err, floor.ErrNewer) {
				later = append(later, fmt.Errorf("upload %s: %w", id, err))
				continue
			}
		}
		if partial != "" {
			if err := f.read(ctx, prefix, id, true); errors.Is(err, floor.ErrNewer) {
				later = append(later, fmt.Errorf("upload %s, its partial manifest s3://%s/%s: %w", id, f.bucket, partial, err))
			}
		}
	}
	return later
}

// nestedLaterRefusal is the refusal of a command, refusing saying what it
// refuses and that it changed nothing, whose keys touch the nested roots
// whose manifests later, a later release wrote (nestedFloor.later), or nil
// when there are none. It offers no flag: --allow-nested-uploads doesn't get
// past it. Each manifest's refusal says to upgrade, once (floor.Join).
func nestedLaterRefusal(refusing string, later []error) error {
	if len(later) == 0 {
		return nil
	}
	return fmt.Errorf("%s: what it would delete is in, or beside, %d upload root(s) inside its own, uploads/<id>/ below "+
		"it, whose manifest a later release wrote, so an upload that release stores is there. No flag of this "+
		"release's deletes past it, --%s included:\n%w", refusing, len(later), allowNestedUploadsFlag,
		floor.Join(later...))
}
