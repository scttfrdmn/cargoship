package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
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
// there. One a release before v0.58.0 wrote keeps the flag's way: the
// operator asks for the deletion. Round 12 (CS-07's shape, the unknown never
// authorizes a deletion): one that can't be read for another reason needs
// delete's --allow-unreadable as well, and a look that fails refuses the
// command whatever its flags (nestedLookRetry).

// nestedManifestRead reads the manifest, partial or final, of upload id
// stored under prefix; only its error is used (nestedFloor).
type nestedManifestRead func(ctx context.Context, prefix, id string, partial bool) error

// nestedFloor reads the manifests in the nested roots a command touches, in
// bucket, to judge them (judge).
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

// nestedJudged is what a look read of the manifests in the nested roots a
// command touches (nestedFloor.judge), one item for each root at most: the
// refusals of those a later release wrote (later), and the reads of those
// it couldn't read for another reason (unreadable), which may be a later
// release's too. #3166 review round 12: the unknown never authorizes a
// deletion, so --allow-nested-uploads alone doesn't delete one of these.
type nestedJudged struct {
	later, unreadable []error
}

// judge reads the manifests in t's roots, in t's order, now: a command
// calls it at each look. A root's manifests are those it holds directly
// (nestedUploadMarker), final and partial, the final one read first. One a
// later release wrote makes the root one of later; otherwise one whose read
// fails for a reason other than the format floor (nestedUnjudged) makes it
// one of unreadable. One a release before v0.58.0 wrote, or one gone since
// the listing, is judged: the flag deletes it.
func (f *nestedFloor) judge(ctx context.Context, t nestedTouched) nestedJudged {
	var j nestedJudged
	if f == nil {
		return j
	}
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
		var unread, later error
		for _, m := range []struct {
			key, what string
			partial   bool
		}{{final, "manifest", false}, {partial, "partial manifest", true}} {
			if m.key == "" || later != nil {
				continue
			}
			err := f.read(ctx, prefix, id, m.partial)
			switch {
			case errors.Is(err, floor.ErrNewer):
				later = nestedItem(id, m.what, "s3://"+f.bucket+"/"+m.key, err)
			case unread == nil && nestedUnjudged(err):
				unread = nestedItem(id, m.what, "s3://"+f.bucket+"/"+m.key, err)
			}
		}
		switch {
		case later != nil:
			j.later = append(j.later, later)
		case unread != nil:
			j.unreadable = append(j.unreadable, unread)
		}
	}
	return j
}

// nestedUnjudged reports whether err, the read of a manifest in a nested
// root, leaves it unjudged: the read failed, not as the format floor
// refuses what another release wrote (floor.Refused), and not as the
// manifest is gone since the listing.
func nestedUnjudged(err error) bool {
	return err != nil && !floor.Refused(err) && !manifest.IsNotFound(err)
}

// nestedItem is the item of a list that names upload id's manifest, what
// it is, at url, by err, its read's error: the read's own text when it
// names the object, as a final manifest's does, or with url before it.
func nestedItem(id, what, url string, err error) error {
	if strings.Contains(err.Error(), url) {
		return fmt.Errorf("upload %s: %w", id, err)
	}
	return fmt.Errorf("upload %s, its %s %s: %w", id, what, url, err)
}

// nestedLaterRefusal is the refusal of a command, refusing saying what it
// refuses and that it changed nothing, whose keys touch the nested roots
// whose manifests later, a later release wrote (nestedFloor.judge), or nil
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

// nestedUnreadableRefusal is the refusal of a command, refusing saying what
// it refuses and that it changed nothing, whose keys touch the nested roots
// whose manifests it couldn't read, unreadable (nestedFloor.judge), or nil
// when there are none. --allow-nested-uploads doesn't get past it: any of
// them may be a later release's. way is the command's way past it, after
// the read is put right: delete's --allow-unreadable, with which the
// operator deletes them unjudged; prune has none.
func nestedUnreadableRefusal(refusing string, unreadable []error, way string) error {
	if len(unreadable) == 0 {
		return nil
	}
	return fmt.Errorf("%s: what it would delete is in, or beside, %d upload root(s) inside its own, uploads/<id>/ below "+
		"it, whose manifest it couldn't read, so it can't tell whether a later release stored the upload there, and "+
		"--%s alone doesn't delete one it can't judge:\n%w\nFix what stops each read (s3:GetObject, or kms:Decrypt on "+
		"its key) and retry%s", refusing, len(unreadable), allowNestedUploadsFlag, floor.Join(unreadable...), way)
}

// nestedLookRetry is what a command whose look for an upload root nested in
// its own failed says: no flag gets past it (#3166 review round 12).
const nestedLookRetry = "A root it can't list may hold another upload, one a later release stored too, so no flag " +
	"deletes past it, --" + allowNestedUploadsFlag + " included: retry once S3 lists it"

// warnUnjudgedNested says on w, once a delete with --allow-nested-uploads
// (allow) and --allow-unreadable is past its last check, the nested roots it
// deletes whose manifest it couldn't read, unreadable, unjudged, as the
// operator asked.
func warnUnjudgedNested(w io.Writer, allow bool, unreadable []error) {
	if !allow || len(unreadable) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "⚠️  --allow-unreadable set: deleting %d upload root(s) nested in its own whose manifest "+
		"couldn't be read, unjudged:\n%v\n", len(unreadable), floor.Join(unreadable...))
}
