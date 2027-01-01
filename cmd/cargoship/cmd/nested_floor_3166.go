package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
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
// command whatever its flags. Round 13: each is read at the key listed
// (manifest.ReadListedManifest), and each refusal gives the way on from what
// stopped it (nestedWayOn).

// nestedManifestRead reads the manifest object at key, of upload id, as a
// nested root's listing found it; sealedBeside says whether that root holds
// a sealed final manifest too. Only its error is used (nestedFloor).
type nestedManifestRead func(ctx context.Context, key, id string, sealedBeside bool) error

// nestedFloor reads the manifests in the nested roots a command touches, in
// bucket, to judge them (judge).
type nestedFloor struct {
	bucket string
	read   nestedManifestRead
}

// newNestedFloor is the nestedFloor of a command that reads with s3Client
// and kmsClient in bucket.
func newNestedFloor(s3Client *s3.Client, kmsClient *kms.Client, bucket string) *nestedFloor {
	return &nestedFloor{bucket: bucket, read: func(ctx context.Context, key, id string, sealedBeside bool) error {
		_, err := manifest.ReadListedManifest(ctx, s3Client, kmsClient, bucket, key, id, sealedBeside)
		return err
	}}
}

// nestedRootUpload returns the prefix and the upload ID of root, a nested
// upload root, <prefix>/uploads/<id>/ (rootsOf), the pre-#1012 spelling,
// <prefix>//uploads/<id>/, under <prefix> too: the URL of the upload there,
// for a delete of it, is s3://<bucket>/<prefix>/uploads/<id>.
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
	later      []error
	unreadable []nestedUnread
}

// nestedUnread is a nested root whose manifest at key a look couldn't read,
// and the read's error, naming the upload (nestedItem).
type nestedUnread struct {
	root, key string
	err       error
}

// nestedManifestOrder is the order judge reads a nested root's manifests
// in: the final ones, sealed first, then the partial ones.
var nestedManifestOrder = []string{manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName,
	manifest.ManifestFileNameGZ, manifest.ManifestFileName, manifest.PartialEncryptedManifestFileNameGZ,
	manifest.PartialManifestFileNameGZ}

// judge reads the manifests in t's roots, in t's order, now: a command
// calls it at each look. A root's manifests are the objects listed directly
// in it by a manifest's name (manifest.ListedManifestName), each read at
// the key listed, in nestedManifestOrder. One a later release wrote makes
// the root one of later; otherwise the first whose read fails for a reason
// other than the format floor (nestedUnjudged) makes it one of unreadable.
// One a release before v0.58.0 wrote, or one gone since the listing, is
// judged: the flag deletes it.
func (f *nestedFloor) judge(ctx context.Context, t nestedTouched) nestedJudged {
	var j nestedJudged
	if f == nil {
		return j
	}
	for _, r := range t.roots {
		keys := nestedManifestKeys(r)
		_, id := nestedRootUpload(r.root)
		sealedBeside := slices.ContainsFunc(keys, func(k string) bool {
			name := path.Base(k)
			return name == manifest.EncryptedManifestFileNameGZ || name == manifest.EncryptedManifestFileName
		})
		var later error
		var unread *nestedUnread
		for _, k := range keys {
			err := f.read(ctx, k, id, sealedBeside)
			switch {
			case errors.Is(err, floor.ErrNewer):
				later = nestedItem(id, k, "s3://"+f.bucket+"/"+k, err)
			case unread == nil && nestedUnjudged(err):
				unread = &nestedUnread{root: r.root, key: k, err: nestedItem(id, k, "s3://"+f.bucket+"/"+k, err)}
			}
			if later != nil {
				break
			}
		}
		switch {
		case later != nil:
			j.later = append(j.later, later)
		case unread != nil:
			j.unreadable = append(j.unreadable, *unread)
		}
	}
	return j
}

// nestedManifestKeys returns the keys of the manifests r holds directly,
// as listed, in nestedManifestOrder.
func nestedManifestKeys(r nestedTouch) []string {
	var keys []string
	for _, name := range nestedManifestOrder {
		if slices.Contains(r.objects, r.root+name) {
			keys = append(keys, r.root+name)
		}
	}
	return keys
}

// nestedUnjudged reports whether err, the read of a manifest in a nested
// root at the key listed, leaves it unjudged: the read failed, not as the
// format floor refuses what another release wrote (floor.Refused), and not
// as the manifest is gone since the listing, as its GET and then its HEAD
// answered (manifest.ListedGone). A GET's no such key alone is no answer:
// #3166 review round 13, the read of another key than the one listed
// answered it, and a later release's manifest went unjudged.
func nestedUnjudged(err error) bool {
	var read *manifest.ListedManifestError
	return err != nil && !floor.Refused(err) && (!errors.As(err, &read) || read.Fault != manifest.ListedGone)
}

// nestedItem is the item of a list that names upload id's manifest at key,
// at url, by err, its read's error: the read's own text when it names the
// object, or with url before it.
func nestedItem(id, key, url string, err error) error {
	if strings.Contains(err.Error(), url) {
		return fmt.Errorf("upload %s: %w", id, err)
	}
	what := "manifest"
	if isPartialManifestName(path.Base(key)) {
		what = "partial manifest"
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

// nestedUnreadableRefusal is the refusal of a delete or, prune, a dataset
// prune in bucket, refusing saying what it refuses and that it changed
// nothing, whose keys touch the nested roots whose manifests it couldn't
// read, unreadable (nestedFloor.judge), or nil when there are none.
// --allow-nested-uploads doesn't get past it: any of them may be a later
// release's. Each item gives the way on from what stopped its read
// (nestedWayOn), and each way on is stated once (nestedWays).
func nestedUnreadableRefusal(refusing string, prune bool, bucket string, unreadable []nestedUnread) error {
	if len(unreadable) == 0 {
		return nil
	}
	return fmt.Errorf("%s: what it would delete is in, or beside, %d upload root(s) inside its own, uploads/<id>/ below "+
		"it, whose manifest it couldn't read, so it can't tell whether a later release stored the upload there, and "+
		"--%s alone doesn't delete one it can't judge:\n%s", refusing, len(unreadable), allowNestedUploadsFlag,
		nestedWays(prune, bucket, unreadable))
}

// nestedWays is unreadable listed, one to a line, each with the way on from
// it (nestedWayOn) when no other gives that way, then each way on that more
// than one gives, once, naming their roots: #3166 review round 8, rule F,
// each way on stated once.
func nestedWays(prune bool, bucket string, unreadable []nestedUnread) string {
	ways := make([]string, len(unreadable))
	gives := map[string][]string{}
	var order []string
	for i, u := range unreadable {
		ways[i] = nestedWayOn(prune, bucket, u.err)
		if gives[ways[i]] == nil {
			order = append(order, ways[i])
		}
		gives[ways[i]] = append(gives[ways[i]], "s3://"+bucket+"/"+u.root)
	}
	var lines []string
	for i, u := range unreadable {
		if len(gives[ways[i]]) == 1 {
			lines = append(lines, u.err.Error()+"; "+ways[i])
			continue
		}
		lines = append(lines, u.err.Error())
	}
	for _, w := range order {
		if roots := gives[w]; len(roots) > 1 {
			lines = append(lines, "For each of "+strings.Join(roots, ", ")+": "+w)
		}
	}
	return strings.Join(lines, "\n")
}

// nestedWayOn is the way on from err, what stopped a nested look of a
// delete or, prune, a dataset prune in bucket, by its kind (#3166 review
// round 13: "retry" and "fix the access" were given whatever stopped it,
// where neither is a way on from S3 refusing a policy's listing, or from an
// object read whole that isn't a manifest). A listing S3 refuses names the
// grant on the root it lists (nestedListError); a manifest whose GET S3
// refuses, the grant on its key, and a sealed one whose data key KMS
// doesn't unwrap for the caller, kms:Decrypt on its key
// (manifest.ListedManifestError). One read whole that isn't a manifest
// this release parses is delete's to delete unjudged with
// --allow-unreadable, and, as prune has no such flag, prune's to have
// deleted first (nestedDamagedWay). Anything else may pass: retry.
func nestedWayOn(prune bool, bucket string, err error) string {
	var list *nestedListError
	if errors.As(err, &list) {
		switch {
		case !isAccessDenied(list.err):
			return "retry once S3 lists it"
		case list.multiparts:
			return fmt.Sprintf("allow s3:ListBucketMultipartUploads on bucket %q for the prefix %q, then run it again",
				bucket, list.root)
		}
		return fmt.Sprintf("allow s3:ListBucket on bucket %q for the prefix %q, then run it again", bucket, list.root)
	}
	var read *manifest.ListedManifestError
	if !errors.As(err, &read) {
		return "retry once S3 serves it"
	}
	url := "s3://" + read.Bucket + "/" + termsafe.Line(read.Key)
	switch read.Fault {
	case manifest.ListedGetDenied:
		return "allow s3:GetObject on " + url + ", then run it again"
	case manifest.ListedKMSDenied:
		return "allow kms:Decrypt on the KMS key that sealed " + url + ", then run it again"
	case manifest.ListedDamaged:
		return nestedDamagedWay(prune, read.Bucket, read.Key)
	}
	return "retry once S3 and KMS serve it"
}

// nestedDamagedWay is the way on from the object at key in bucket, a
// manifest in a nested root read whole that isn't a manifest this release
// parses, for a reason other than the format floor: no grant and no retry
// reads it. A delete deletes it unjudged with --allow-unreadable. A prune,
// which has no such flag, has the upload there deleted first: a partial
// manifest's by `cargoship delete --allow-unreadable`, which deletes an
// interrupted upload whose partial manifest it can't read; a final
// manifest's by hand, as no cargoship command deletes an upload whose final
// manifest it can't read.
func nestedDamagedWay(prune bool, bucket, key string) string {
	switch {
	case !prune:
		return "pass --allow-unreadable as well, which deletes it unjudged"
	case isPartialManifestName(path.Base(key)):
		prefix, id := nestedRootUpload(key[:strings.LastIndex(key, "/")+1])
		url := "s3://" + bucket + "/" + prefix + uploadsSegment + id
		if prefix != "" {
			url = "s3://" + bucket + "/" + prefix + "/" + uploadsSegment + id
		}
		run := "`cargoship delete " + shellarg.Quote(url) + " --allow-unreadable`"
		if !lineSafe(url) {
			run = "a `cargoship delete --allow-unreadable` of " + termsafe.Line(url) + escapedKey
		}
		return "delete the upload stored there first, unjudged, with " + run + ", then prune again"
	}
	return "no cargoship command deletes an upload whose final manifest it can't read, so remove that object first, " +
		"unjudged, with " + keyCommand("delete-object", "--key", bucket, key) + ", then prune again"
}

// nestedLookFact is what a command whose look for an upload root nested in
// its own failed says of it, before the way on from what stopped it
// (nestedLookWay): no flag gets past it (#3166 review round 12).
const nestedLookFact = "A root it can't list may hold another upload, one a later release stored too, so no flag " +
	"deletes past it, --" + allowNestedUploadsFlag + " included"

// nestedLookWay is what a delete or, prune, a dataset prune in bucket whose
// look failed with err says after it: nestedLookFact, and the way on from
// err (nestedWayOn).
func nestedLookWay(prune bool, bucket string, err error) string {
	return nestedLookFact + ": " + nestedWayOn(prune, bucket, err)
}

// warnUnjudgedNested says on w, once a delete with --allow-nested-uploads
// (allow) and --allow-unreadable is past its last check, the nested roots it
// deletes whose manifest it couldn't read, unreadable, unjudged, as the
// operator asked.
func warnUnjudgedNested(w io.Writer, allow bool, unreadable []nestedUnread) {
	if !allow || len(unreadable) == 0 {
		return
	}
	items := make([]error, len(unreadable))
	for i, u := range unreadable {
		items[i] = u.err
	}
	_, _ = fmt.Fprintf(w, "⚠️  --allow-unreadable set: deleting %d upload root(s) nested in its own whose manifest "+
		"couldn't be read, unjudged:\n%v\n", len(unreadable), floor.Join(items...))
}
