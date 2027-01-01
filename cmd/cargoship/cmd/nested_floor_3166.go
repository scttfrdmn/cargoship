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
// stopped it (nestedWayOn). Round 14, rule I: the look is default-deny. Each
// object in a nested root named as a manifest is (nestedUploadMarker) is
// read, whatever its name; any the look doesn't judge may be a later
// release's, and its way on says to upgrade first. Round 15, rule J: the
// flag alone deletes the root only when each is a manifest this release
// reads whole, the format floor's marker included. One a release before
// v0.58.0 wrote is known by no more than the marker it lacks, which a later
// format may lack too, so it needs --allow-unreadable as well. Round 17,
// rule K: a prune never says to remove an object by hand, and judges no
// set of what it keeps to choose that: each round the set was found
// incomplete, and each gap lost data. Past one it doesn't judge, it names
// the delete of an interrupted upload there, and otherwise says it can't go
// past it (nestedNotJudgedWay).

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
// it didn't read whole for another reason (unreadable), a pre-floor one's
// included, which may be a later release's too. #3166 review round 12: the
// unknown never authorizes a deletion, so --allow-nested-uploads alone
// doesn't delete one of these.
type nestedJudged struct {
	later      []error
	unreadable []nestedUnread
}

// nestedUnread is a nested root whose manifest at key a look couldn't read,
// and the read's error, naming the upload (nestedItem). interrupted says
// that each object the root holds named as a manifest is is a partial
// manifest, as an interrupted upload's root holds (#3166 review round 17).
type nestedUnread struct {
	root, key   string
	err         error
	interrupted bool
}

// nestedManifestOrder is the order judge reads a nested root's manifests
// in, by the name each is read as (manifest.ListedFormat): the final ones,
// sealed first, then the partial ones; any other name after them.
var nestedManifestOrder = []string{manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName,
	manifest.ManifestFileNameGZ, manifest.ManifestFileName, manifest.PartialEncryptedManifestFileNameGZ,
	manifest.PartialManifestFileNameGZ}

// judge reads the manifests in t's roots, in t's order, now: a command
// calls it at each look. A root's manifests are the objects listed directly
// in it named as a manifest is (nestedUploadMarker), whatever the name, each
// read at the key listed (manifest.ReadListedManifest), in
// nestedManifestOrder. One a later release wrote makes the root one of
// later; otherwise the first it doesn't judge (nestedUnjudged), one of
// unreadable. Only one it reads whole, or one gone since the listing, is
// judged: the flag deletes it (rule J).
func (f *nestedFloor) judge(ctx context.Context, t nestedTouched) nestedJudged {
	var j nestedJudged
	if f == nil {
		return j
	}
	for _, r := range t.roots {
		keys := nestedManifestKeys(r)
		_, id := nestedRootUpload(r.root)
		sealedBeside := slices.ContainsFunc(keys, func(k string) bool {
			name := manifest.ListedFormat(path.Base(k))
			return name == manifest.EncryptedManifestFileNameGZ || name == manifest.EncryptedManifestFileName
		})
		interrupted := len(keys) > 0 && !slices.ContainsFunc(keys, func(k string) bool {
			return !isPartialManifestName(manifest.ListedFormat(path.Base(k)))
		})
		var later error
		var unread *nestedUnread
		for _, k := range keys {
			err := f.read(ctx, k, id, sealedBeside)
			switch {
			case errors.Is(err, floor.ErrNewer):
				later = nestedItem(id, k, f.bucket, err)
			case unread == nil && nestedUnjudged(err):
				unread = &nestedUnread{root: r.root, key: k, err: nestedItem(id, k, f.bucket, err),
					interrupted: interrupted}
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

// nestedManifestKeys returns the keys of the objects r holds directly that
// are named as a manifest is (nestedUploadMarker), as listed, in
// nestedManifestOrder by the name each is read as, and by key. #3166 review
// round 14: only six names were read, so a later release's manifest of
// another name was read by nothing, and judged.
func nestedManifestKeys(r nestedTouch) []string {
	rank := func(k string) int {
		if i := slices.Index(nestedManifestOrder, manifest.ListedFormat(path.Base(k))); i >= 0 {
			return i
		}
		return len(nestedManifestOrder)
	}
	var keys []string
	for _, k := range r.objects {
		if rel := strings.TrimPrefix(k, r.root); rel != k && !strings.Contains(rel, "/") && nestedUploadMarker(rel) {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b string) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	return keys
}

// nestedUnjudged reports whether err, the read of a manifest in a nested
// root at the key listed, leaves it unjudged: the read failed, not as the
// format floor refuses what a later release wrote (floor.ErrNewer), and not
// as the manifest is gone since the listing, as its GET and then its HEAD
// answered (manifest.ListedGone). A GET's no such key alone is no answer:
// #3166 review round 13, the read of another key than the one listed
// answered it, and a later release's manifest went unjudged. Round 15, rule
// J: the refusal of one a release before v0.58.0 wrote (floor.ErrBelow)
// leaves it unjudged too.
func nestedUnjudged(err error) bool {
	var read *manifest.ListedManifestError
	return err != nil && !errors.Is(err, floor.ErrNewer) && (!errors.As(err, &read) || read.Fault != manifest.ListedGone)
}

// nestedItem is the item of a list that names upload id's manifest at key
// in bucket by err, its read's error: the read's own text when it names the
// object, or with its URL before it. The key and the ID are shown on one
// line (termsafe.Line), and a key that can't be shown as it is (lineSafe)
// says so (escapedKey): #3166 review round 14, a key with a newline wrote a
// line of its own into the refusal.
func nestedItem(id, key, bucket string, err error) error {
	url := manifest.ShownURL(bucket, key)
	safe := lineSafe(key)
	if strings.Contains(err.Error(), url) {
		if !safe {
			return fmt.Errorf("upload %s, whose key is shown escaped (%s): %w", termsafe.Line(id), unsafeKeyWhy, err)
		}
		return fmt.Errorf("upload %s: %w", termsafe.Line(id), err)
	}
	what := "manifest"
	if isPartialManifestName(path.Base(key)) {
		what = "partial manifest"
	}
	if !safe {
		url += " (" + strings.TrimPrefix(escapedKey, ", ") + ")"
	}
	return fmt.Errorf("upload %s, its %s %s: %w", termsafe.Line(id), what, url, err)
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
// (nestedUnreadWay), and each way on is stated once (nestedWays).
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
// it (nestedUnreadWay) when no other gives that way, then each way on that
// more than one gives, once, naming their roots: #3166 review round 8, rule
// F, each way on stated once.
func nestedWays(prune bool, bucket string, unreadable []nestedUnread) string {
	ways := make([]string, len(unreadable))
	gives := map[string][]string{}
	var order []string
	for i, u := range unreadable {
		ways[i] = nestedUnreadWay(prune, bucket, u)
		if gives[ways[i]] == nil {
			order = append(order, ways[i])
		}
		root := manifest.ShownURL(bucket, u.root)
		if !lineSafe(u.root) {
			root += escapedKey
		}
		gives[ways[i]] = append(gives[ways[i]], root)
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
			lines = append(lines, "For each of "+strings.Join(roots, "; ")+": "+w)
		}
	}
	return strings.Join(lines, "\n")
}

// nestedWayOn is the way on from err, what stopped a nested look of a
// delete or, prune, a dataset prune in bucket, by its kind (#3166 review
// round 13: "retry" and "fix the access" were given whatever stopped it,
// where neither is a way on from S3 refusing a policy's listing, or from an
// object that isn't a manifest). A listing S3 refuses names the grant on
// the root it lists (nestedListError); a manifest whose GET S3 refuses, the
// grant on its key, and a sealed one whose data key KMS doesn't unwrap for
// the caller, kms:Decrypt on its key (manifest.ListedManifestError). A KMS
// key in a state it can't be used in is enabled, its deletion cancelled, or
// waited for, and an archived object restored (#3166 review round 15: each
// said to upgrade, then to delete it unjudged, where it reads once its key
// or its storage class allows). One it doesn't judge may be a later
// release's, so upgrade first, then what gets past it (nestedNotJudgedWay):
// err says nothing of what its root holds, so a prune's is that it can't
// go past it, and nestedUnreadWay gives the way from an interrupted upload's.
// Anything else may pass: retry. No grant or command names a key that can't
// be shown as it is (lineSafe, #3079).
func nestedWayOn(prune bool, bucket string, err error) string {
	var list *nestedListError
	if errors.As(err, &list) {
		grant := "s3:ListBucket"
		if list.multiparts {
			grant = "s3:ListBucketMultipartUploads"
		}
		switch {
		case !isAccessDenied(list.err):
			return "retry once S3 lists it"
		case !lineSafe(list.root):
			return fmt.Sprintf("allow %s on bucket %q for that prefix (%s), then run it again", grant, bucket,
				unsafeKeyWhy)
		}
		return fmt.Sprintf("allow %s on bucket %q for the prefix %q, then run it again", grant, bucket, list.root)
	}
	var read *manifest.ListedManifestError
	if !errors.As(err, &read) {
		return "retry once S3 serves it"
	}
	on := "s3://" + read.Bucket + "/" + read.Key
	if !lineSafe(read.Key) {
		on = "that object (" + unsafeKeyWhy + ")"
	}
	switch read.Fault {
	case manifest.ListedGetDenied:
		return "allow s3:GetObject on " + on + ", then run it again"
	case manifest.ListedKMSDenied:
		return "allow kms:Decrypt on the KMS key that encrypts " + on + ", then run it again"
	case manifest.ListedKeyDisabled:
		return "enable the KMS key that encrypts " + on + ", then run it again"
	case manifest.ListedKeyPendingDeletion:
		return "cancel the deletion of the KMS key that encrypts " + on + ", and enable it, then run it again"
	case manifest.ListedKeyUnavailable:
		return "retry once KMS can use the KMS key that encrypts " + on
	case manifest.ListedArchived:
		return "restore " + on + " from its archive storage class, then run it again once S3 has restored it"
	case manifest.ListedLater:
		return floor.NewerWayOn
	case manifest.ListedNotJudged, manifest.ListedPreFloor:
		return nestedNotJudgedWay(prune, read.Bucket, read.Key, read.Fault == manifest.ListedPreFloor, false)
	}
	return "retry once S3 and KMS serve it"
}

// nestedUnreadWay is the way on from u, a nested root a delete or, prune, a
// dataset prune in bucket couldn't read the manifest of: nestedWayOn's,
// but from one it doesn't judge, nestedNotJudgedWay's for what the root
// holds, an interrupted upload's partial manifests alone or not.
func nestedUnreadWay(prune bool, bucket string, u nestedUnread) string {
	var read *manifest.ListedManifestError
	if errors.As(u.err, &read) && (read.Fault == manifest.ListedNotJudged || read.Fault == manifest.ListedPreFloor) {
		return nestedNotJudgedWay(prune, read.Bucket, read.Key, read.Fault == manifest.ListedPreFloor, u.interrupted)
	}
	return nestedWayOn(prune, bucket, u.err)
}

// nestedNotJudgedUpgrade is how the way on from a manifest in a nested
// root this release doesn't judge begins: it may be a later release's.
const nestedNotJudgedUpgrade = "it may be a later release's, so upgrade cargoship first; if the upgraded release " +
	"can't read it either, "

// nestedPruneCantPass is how the way on from a manifest in a nested root a
// prune doesn't judge ends when the root isn't an interrupted upload's
// (#3166 review round 17, rule K): no cargoship command of this release
// deletes an upload whose final manifest it can't read (#3226), and a prune
// never says to remove an object by hand.
const nestedPruneCantPass = "this release's prune can't go past it"

// nestedBelowDelete is how the way on from a manifest in a nested root
// that reads as one a release before v0.58.0 wrote (ListedPreFloor) names
// the delete of the upload there that release's own delete does, as
// floor.PartialManifestWayOn does.
const nestedBelowDelete = "that release's `cargoship delete`"

// nestedNotJudgedWay is the way on from the object at key in bucket, a
// manifest in a nested root this release doesn't judge (rules I and J): it
// may be a later release's, so upgrade first (nestedNotJudgedUpgrade), and
// then what deletes it unjudged. A delete does with --allow-unreadable, the
// operator's choice. A prune, which has no such flag, names only the delete
// of the upload there when the root is an interrupted upload's, holding
// partial manifests alone (interrupted): `cargoship delete --allow-unreadable`
// deletes an interrupted upload whose partial manifest it can't read. Of any
// other it says it can't go past it (nestedPruneCantPass): #3166 review
// round 17, rule K, it never says to remove an object by hand. For one that
// reads as a release's before v0.58.0 (below), that release's delete deletes
// the upload too (nestedBelowDelete).
func nestedNotJudgedWay(prune bool, bucket, key string, below, interrupted bool) string {
	switch {
	case !prune && below:
		return nestedNotJudgedUpgrade + "pass --allow-unreadable as well, which deletes it unjudged, or delete the " +
			"upload stored there with " + nestedBelowDelete
	case !prune:
		return nestedNotJudgedUpgrade + "pass --allow-unreadable as well, which deletes it unjudged"
	case !interrupted:
		return nestedNotJudgedUpgrade + nestedPruneCantPass
	}
	prefix, id := nestedRootUpload(key[:strings.LastIndex(key, "/")+1])
	url := "s3://" + bucket + "/" + prefix + uploadsSegment + id
	if prefix != "" {
		url = "s3://" + bucket + "/" + prefix + "/" + uploadsSegment + id
	}
	run := "`cargoship delete " + shellarg.Quote(url) + " --allow-unreadable`"
	if !lineSafe(url) {
		run = "a `cargoship delete --allow-unreadable` of " + termsafe.Line(url) + escapedKey
	}
	if below {
		run += ", or with " + nestedBelowDelete
	}
	return nestedNotJudgedUpgrade + "delete the upload stored there first, unjudged, with " + run + ", then prune again"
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
