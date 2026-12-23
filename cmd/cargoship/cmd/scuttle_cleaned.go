package cmd

// #2135: a scuttle of a prefix path.Join changes, x//y, deletes every object
// under x//y/, as it says it does. A direct upload before #2052 to s3://b/x//y
// stored its manifest at x//y/uploads/<id>/ and its files under the prefix
// as path.Join cleaned it, at x/y/uploads/<id>/files/…, which aren't under
// x//y/. Scuttle doesn't delete them: the cleaned prefix holds the uploads
// stored there too (#2088 review, H1), and what it deletes is what it shows
// and is confirmed. It says they stay stored and billed now, and how to
// delete them, and the budget store keeps the upload's entry open on them.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/dustin/go-humanize"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// keptCleaned is an upload's root under its prefix as path.Join cleaned it,
// which a sweep of another prefix leaves (cleanedRootsKept), and what it
// holds there; or err, the listing of it failing, when what it holds can't
// be told. named is whether it holds an object named like a final manifest
// or control object of the upload stored at the prefix cleaned, so that what
// it holds may be that upload's (printKeptCleaned).
type keptCleaned struct {
	upload  uploadAt
	root    string
	objects map[string]listedObject
	err     error
	named   bool
}

// bytes is what k's objects hold.
func (k keptCleaned) bytes() int64 {
	var n int64
	for _, o := range k.objects {
		n += o.size
	}
	return n
}

// cleanedRootsKept is, for each upload of keys, those of everything under
// prefix in bucket (sweptUploads), that is stored under a prefix path.Join
// changes, its root under that prefix as path.Join cleaned it, when the
// sweep of prefix doesn't hold it too: x/y's uploads/<id>/ for x//y. A root
// is kept when it holds objects, or when its listing fails. Kept roots are
// sorted by upload.
//
// #2799: whatever is named there. A root that held a final manifest or
// control object of the upload stored at the cleaned prefix was taken for
// that upload's, by the object's name alone (#2088 review H1), and left out,
// so a planted "{}" named manifest.json.gz there let the scuttle close the
// entry of the upload it swept whole, while that upload's files there stay
// billed, which errs low. It is kept now, named (keptCleaned.named), and
// what it holds counts on that entry (bindKeptCleaned), which errs high
// where it is the other upload's.
func cleanedRootsKept(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix string,
	keys iter.Seq[string]) []keptCleaned {
	if prefix == "" {
		return nil // the whole bucket: every root is swept
	}
	var kept []keptCleaned
	for _, u := range sweptUploads(keys) {
		cleaned := manifest.CleanedPrefix(u.prefix)
		if cleaned == "" {
			continue
		}
		root := manifest.UploadKey(cleaned, u.id, "")
		if strings.HasPrefix(root, prefix) {
			continue // swept with the rest
		}
		objects, err := listObjectsUnder(ctx, client, bucket, []string{root})
		if err != nil {
			kept = append(kept, keptCleaned{upload: u, root: root, err: err})
			continue
		}
		if len(objects) == 0 {
			continue
		}
		kept = append(kept, keptCleaned{upload: u, root: root, objects: objects,
			named: holdsOwnManifest(objects, uploadAt{prefix: manifest.NormalizePrefix(cleaned), id: u.id})})
	}
	return kept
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
// one's rooted bases too, and under a role that denies those, refused,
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

// refuseRootedSweep refuses a scuttle of prefix in bucket, before
// anything is deleted, while an upload whose final manifest or control
// object is among keys, everything under prefix, may hold files outside it
// in the root a release before v0.44.0 stored a direct upload's files in for
// s3://b//p, when path.Join changes p (manifest.RootedCleanedRoot, #2143):
// /x/y/uploads/<id>/ for x//y.
//
// #2161 review: a v0.44.0–v0.51.1 resume of a state v0.43.1 saved for
// s3://b//x//y left the manifest under x//y/uploads/<id>/, recording
// "/x//y", and the files under /x/y/uploads/<id>/files/, which neither the
// sweep nor cleanedRootsKept lists. A scuttle of x//y deleted the manifest,
// named nothing it left, closed the upload's budget entry, and exited 0,
// with the files billed and nothing naming them. It refuses such an upload,
// as delete and dataset prune do (#2141), rather than naming the root and
// keeping the entry open as for x/y/uploads/<id>/ (#2135, #2150): `budget
// reconcile` keeps an entry open only on what x/y/uploads/<id>/ holds
// (holdCleanedRoots), so it would close the entry as gone while the files
// there stayed billed. The way forward is to scuttle that root first, or,
// since the #2141 (c) review's N4, to delete an upload whose manifest
// records "/x//y" (rootedSweepWay).
//
// #2141 (c): and the root such a release stored the upload itself in,
// /p/uploads/<id>/ (/p//uploads/<id>/ for its sync of s3://b//p/, and
// /x//y/uploads/<id>/ for x//y), where a v0.44.0–v0.51.1 resume of its state
// stored the data, its manifest under p/uploads/<id>/. A scuttle of p
// deleted that manifest, left the data billed with nothing naming it, closed
// the entry whole, and exited 0. It is refused the same way now, naming the
// root and the objects found there.
//
// The roots are those of each upload with a prefix (rootedOrphanRoots),
// each not under the prefix swept, found by a listing of each base once
// (listRootedSweepBase). One whose manifest can be read and records another
// prefix than "/p" isn't refused when the listing shows what is there is
// another upload's or another tool's (rootedRootUnclaimed, #2656). One whose
// manifest can't be read, or has no final manifest under prefix, is, while a
// root holds objects. A root S3 refuses the listing of is refused whatever
// the manifest records (#2656, maintainer decision D1): nothing tells whose
// they are (rootedSweepHeld).
//
// #2755: kept is, when it doesn't refuse, each rooted root another upload's
// manifest clears, crediting that upload with the objects there
// (rootedKept): the scuttle doesn't delete them, and its record counts them
// on the upload's entries.
func refuseRootedSweep(ctx context.Context, client reconcileClient, read sweepManifests, bucket, prefix string,
	keys iter.Seq[string]) (kept []rootedKept, err error) {
	held, way, kept := rootedSweepHeld(ctx, client, read, bucket, prefix, keys)
	if len(held) == 0 {
		return kept, nil
	}
	return nil, fmt.Errorf("refusing to scuttle s3://%s/%s: %s. Scuttle deletes only what is under the prefix, so it would delete the "+
		"manifest that names them, leave them billed, and close the upload's budget entry (#2141, #2143). Nothing was deleted. %s",
		bucket, prefix, terminalSafe(held), terminalSafe(way.text("this scuttle", "scuttle this prefix again")))
}

// refuseUnlistedCleaned refuses a scuttle of prefix in bucket, in a dry run
// too, when the listing of an upload's root under the prefix cleaned, which
// the scuttle leaves (cleanedRootsKept), failed (#2656, maintainer decision
// D1). A direct upload before #2052 stored its files there, and the scuttle
// would delete its manifest and close its entry while they stay billed.
// v0.54.0 took a chunked upload's manifest that records no file there at its
// word, but anyone who may PutObject under the prefix can store one again
// that records none: no manifest shows what the listing would. It names the
// s3:ListBucket grant that lets the scuttle tell.
func refuseUnlistedCleaned(bucket, prefix string, kept []keptCleaned) error {
	var held, grants []string
	for _, k := range kept {
		if k.err == nil {
			continue
		}
		held = append(held, fmt.Sprintf("upload %s's root under the prefix cleaned, s3://%s/%s (%v)", k.upload.id, bucket,
			k.root, k.err))
		if g := strconv.Quote(strings.TrimSuffix(k.root, k.upload.id+"/")); isAccessDenied(k.err) && !slices.Contains(grants, g) {
			grants = append(grants, g)
		}
	}
	if len(held) == 0 {
		return nil
	}
	// #2779: the upload IDs and roots are a listing's, so the refusal is
	// written so it can't act on the terminal.
	msg := fmt.Sprintf("refusing to scuttle s3://%s/%s: the listing of %s failed, so whether a direct upload before v0.52.0 "+
		"stored files there can't be told, and no manifest shows what that listing would (#2656). Scuttle deletes only what is "+
		"under the prefix, so it would delete the manifest that names them, leave them billed, and close the upload's budget "+
		"entry. Nothing was deleted", bucket, prefix, joinAnd(held))
	if len(grants) > 0 {
		msg += fmt.Sprintf(". Allow s3:ListBucket on bucket %q for %s, then scuttle again", bucket, joinAnd(grants))
	}
	return errors.New(terminalSafe(msg))
}

// refuseRootedPurge is refuseRootedSweep for `ghostship scuttle
// --purge-data`, of keys, everything under prefix, a writer's data prefix.
// #2141 (c): the purge deleted the manifest of an upload stored there whose
// data a rooted root holds, left the data billed with nothing naming it,
// closed the entry whole, and exited 0, as scuttle did. done says what the
// scuttle did before it refused. kept is as refuseRootedSweep's (#2755).
func refuseRootedPurge(ctx context.Context, client reconcileClient, read sweepManifests, bucket, prefix string, keys []string,
	done string) (kept []rootedKept, err error) {
	held, way, kept := rootedSweepHeld(ctx, client, read, bucket, prefix, slices.Values(keys))
	if len(held) == 0 {
		return kept, nil
	}
	return nil, fmt.Errorf("refusing to purge s3://%s/%s: %s. The purge deletes only what is under the writer's data prefix, so it "+
		"would delete the manifest that names them, leave them billed, and close the upload's budget entry (#2141). Nothing was "+
		"deleted, and %s. %s", bucket, prefix, terminalSafe(held), done, terminalSafe(way.text("the purge", "re-run this purge")))
}

// rootedSweepWay is what a refusal of refuseRootedSweep or refuseRootedPurge
// names to run first: the delete of each upload held that deletes what holds
// it (sweptManifest.deletes), and the scuttle of each other root that holds
// it, unless another upload's manifest is in that root (strays).
//
// #2141 (c) review, N4: it named the scuttle of each root alone. That deleted
// the data and recorded nothing, as the upload isn't one of its own roots'
// (uploadAt.owns), so the entry accrued on what was gone until the sweep of
// the prefix closed it, and for good for one who stopped there. The delete
// of an upload whose manifest records "/p" deletes its objects under its
// rooted roots too, and records that in the budget store.
//
// #2713 review: a root another upload's manifest is in may hold that
// upload's copy, which a scuttle of the root deleted with the manifest, and
// a delete of an object the listing shows at another size or ETag than the
// manifest records could delete one of it: a copy, or SSE-KMS, gives an
// object a new ETag over the same bytes. For such a root it names no
// command that deletes anything there. It says to check whose the objects
// held are, and how to go on either way (checks). Round 3: and no prefix to
// move the copy to, since the upload ID a manifest records is anyone's to
// write: the root of the upload it names may hold that upload, which a move
// there overwrites.
type rootedSweepWay struct {
	deletes, scuttles []string
	checks            []rootedCheck
	unknowns          []rootedUnknown
}

// rootedCheck is a rooted root, in bucket, that holds the manifests of other
// uploads (others) and objects none shows its upload's.
type rootedCheck struct {
	bucket, root string
	others       []rootedOther
}

// text says how to go on from c (rootedSweepWay.text): never by a scuttle
// of the root, nor by a delete there that names an object's key, nor by a
// move to a prefix the manifest's upload ID names (#2713 review round 3). A
// manifest that records an upload ID no upload has (resume.ValidateUploadID)
// isn't a genuine upload's, which it says. Each ID is quoted, as anyone may
// write it, and so is each URL (#2696), whose key may hold a control
// sequence.
func (c rootedCheck) text() string {
	root := "s3://" + c.bucket + "/" + c.root
	var named, invalid []string
	for _, o := range c.others {
		if o.invalid {
			invalid = append(invalid, fmt.Sprintf("%q records the upload ID %q, which isn't valid", "s3://"+c.bucket+"/"+o.key, o.upload))
			continue
		}
		named = append(named, fmt.Sprintf("%q, of upload %q,", "s3://"+c.bucket+"/"+o.key, o.upload))
	}
	s := []string{fmt.Sprintf("Check whose the objects held under %q are, and don't scuttle that root: it holds the "+
		"manifest of another upload", root)}
	if n := len(invalid); n > 0 {
		s = append(s, fmt.Sprintf("%s, so %s a genuine upload's manifest: delete %s", joinAnd(invalid),
			plural(n, "it isn't", "they aren't"), plural(n, "it", "them")))
	}
	if n := len(named); n > 0 {
		s = append(s, fmt.Sprintf("If %s %s a genuine upload's manifest, delete %s. If %s, move that upload's copy out of "+
			"%q first, its manifest and every object it names, held or not, to a prefix where no upload is stored: "+
			"list that prefix first, to check that it is empty", joinAnd(named), plural(n, "isn't", "aren't"),
			plural(n, "it", "them"), plural(n, "it is", "one is"), root))
	}
	return strings.Join(s, ". ")
}

// rootedUnknown is a rooted root, in bucket, whose objects held include
// key, which may be another upload's or another tool's (rootedUnknownIn):
// a manifest that can't be read as one of the upload whose root it is
// (manifest), or an object that is neither a chunk nor under files/. err is
// the listing of the root failing, when whether one is there can't be told
// (rootedListFailed), and grant what lets S3 list it, when S3 denied that.
// sealed is the decrypt of key, an encrypted manifest, as one of the upload
// whose root it is, failing (rootedOwnManifest, #2780).
type rootedUnknown struct {
	bucket, root, key string
	manifest          bool
	err               error
	grant             string
	sealed            error
}

// rootedListFailed is the rootedUnknown of root, a rooted root in bucket
// whose listing failed with err: its first page, or a later one.
func rootedListFailed(bucket, root string, err error) rootedUnknown {
	u := rootedUnknown{bucket: bucket, root: root, err: err}
	if isAccessDenied(err) {
		_, id := path.Split(strings.TrimSuffix(root, "/"))
		u.grant = "s3:ListBucket on the prefix " + strings.TrimSuffix(root, id+"/")
	}
	return u
}

// text says how to go on from u (rootedSweepWay.text), sweep being what
// judges the root once it is listed ("this scuttle"): by a way that deletes
// nothing, as rootedCheck's does, never by a scuttle of the root, which
// deletes every object there (the #2774 review, finding 1). #2780: and for
// a root whose listing failed, its first page too, as S3 denies one to a
// policy whose s3:ListBucket is limited to the prefix as typed, the way is
// what lets S3 list it, after which sweep judges each object there. The
// scuttle of the root it named was run after the grant, and deleted every
// object there unjudged.
func (u rootedUnknown) text(sweep string) string {
	root := "s3://" + u.bucket + "/" + u.root
	move := "Move each that isn't the upload's out of that root, to a prefix where no upload is stored, and remove the upload's own"
	if u.err != nil {
		how := fmt.Sprintf("Once S3 lists it, %s judges whose each object there is", sweep)
		if u.grant != "" {
			how = fmt.Sprintf("Allow %s, so that S3 lists it, and %s judges whose each object there is", u.grant, sweep)
		}
		return fmt.Sprintf("Don't scuttle %q, which deletes every object there unjudged: the listing of it failed (%v), so "+
			"whose each object there is can't be told. %s. Where it can't be listed, find out whose each object there is "+
			"before you remove any. %s", root, u.err, how, move)
	}
	what, tell := "which is neither a chunk nor under files/", ""
	switch {
	case u.sealed != nil:
		_, id := path.Split(strings.TrimSuffix(u.root, "/"))
		what = fmt.Sprintf("an encrypted manifest that doesn't decrypt here as one of upload %q (%v)", id, u.sealed)
		if isKMSAccessDenied(u.sealed) {
			tell = fmt.Sprintf("Allow kms:Decrypt on the KMS key it is sealed under, and %s tells whether it is the upload's. ", sweep)
		}
	case u.manifest:
		what = "a manifest that can't be read here"
	}
	return fmt.Sprintf("Find out whose each object under %q is before you remove any, and don't scuttle that root, which "+
		"deletes every object there: %q, %s, may be another upload's or another tool's. %s%s", root,
		"s3://"+u.bucket+"/"+u.key, what, tell, move)
}

// rootedUnknownIn is, of the objects held under root, a rooted root in
// bucket, the first that may be another upload's or another tool's, when
// one may (rootedUnknown): a manifest-named object directly in root
// (manifest.IsManifestObjectName) that can't be read as one that records
// the ID of the upload whose root it is (rootedOwnManifest), or an object
// that is neither a chunk (rootedChunkShaped) nor under files/. #2696 holds a root for any object
// there, so one held may be a manifest of another upload this caller can't
// read, encrypted or partial, beside that upload's files (the #2774 review,
// finding 1). c is what rootedRootUnclaimed found there, whose held is each
// object held when it holds root; otherwise listed is the first page of
// root's listing, and more whether there are more, which it lists. A
// listing of root that failed, its own or rootedRootUnclaimed's
// (rootedClaim.listErr), is one: whether any object there is another's
// can't be told, and a scuttle of the root deletes those never listed too
// (the #2774 review round 2, finding 1).
func rootedUnknownIn(ctx context.Context, client reconcileClient, read sweepManifests, bucket, root string, c rootedClaim,
	listed map[string]rootedListed, more bool) (rootedUnknown, bool) {
	var keys []string
	switch {
	case c.listErr != nil:
		return rootedListFailed(bucket, root, c.listErr), true
	case c.why != "":
		for _, h := range c.held {
			keys = append(keys, h.key)
		}
	case more:
		missing, err := listEveryObject(ctx, client, bucket, root, func(o s3types.Object) {
			keys = append(keys, aws.ToString(o.Key))
		})
		if err == nil && missing {
			err = errors.New("S3 answers that the bucket doesn't exist")
		}
		if err != nil {
			return rootedListFailed(bucket, root, err), true
		}
	default:
		keys = slices.Sorted(maps.Keys(listed))
	}
	_, rootID := path.Split(strings.TrimSuffix(root, "/"))
	for _, k := range keys {
		rel, ok := strings.CutPrefix(k, root)
		switch {
		case !ok || rel == "":
		case manifest.IsManifestObjectName(rel):
			if own, sealed := rootedOwnManifest(ctx, client, read, bucket, k, rootID, c.own); !own {
				return rootedUnknown{bucket: bucket, root: root, key: k, manifest: true, sealed: sealed}, true
			}
		case !rootedChunkShaped(root, k) && !strings.HasPrefix(rel, "files/"):
			return rootedUnknown{bucket: bucket, root: root, key: k}, true
		}
	}
	return rootedUnknown{}, false
}

// rootedOwnManifest reports whether key, a manifest-named object directly
// in a rooted root in bucket, records id, the upload whose root it is: read
// as it is recorded (readListedManifestAsRecorded), a final manifest, a
// partial one or a prune's backup, unless read already (read). One that
// can't be read here, encrypted or not a manifest, isn't. The #2774 review
// round 2, finding 2: only rootedRootUnclaimed read any, and only final
// manifests, so in every other path the upload's own, such as the partial
// manifest an interrupted run before v0.44.0 stored there, which a resume
// finished under p/uploads/<id>/, was taken for one that may be another
// upload's, and no way on was named.
//
// #2780: an encrypted one, final or partial, is decrypted with the caller's
// own KMS access (sweepManifests.sealed), bound to id (CSH-SEC-004), and is
// the upload's when that succeeds; sealed is why it didn't. It is never
// read as plaintext: anyone who may store objects under the prefix can
// store a plaintext manifest at its name.
func rootedOwnManifest(ctx context.Context, client reconcileClient, read sweepManifests, bucket, key, id string,
	judged map[string]bool) (own bool, sealed error) {
	if own, ok := judged[key]; ok {
		return own, nil
	}
	if !isSealedManifestName(path.Base(key)) {
		m, err := readListedManifestAsRecorded(ctx, client, bucket, key)
		return err == nil && m.UploadID == id, nil
	}
	if read.sealed == nil {
		return false, nil
	}
	data, err := readManifestObject(ctx, client, bucket, key)
	if err != nil {
		return false, nil // one that can't be read here
	}
	m, err := read.sealed(ctx, key, data, id)
	switch {
	case err != nil:
		return false, err
	case m.UploadID != id:
		return false, fmt.Errorf("it records upload %q", m.UploadID)
	}
	return true, nil
}

// isSealedManifestName reports whether name is that of an encrypted
// manifest object: a final one, plain or compressed, or a partial one.
func isSealedManifestName(name string) bool {
	return name == manifest.EncryptedManifestFileName || name == manifest.EncryptedManifestFileNameGZ ||
		name == manifest.PartialEncryptedManifestFileNameGZ
}

// readManifestObject is the object at key in bucket, a manifest object,
// read whole, up to manifest.MaxManifestObjectBytes, as
// readListedManifestAsRecorded reads one.
func readManifestObject(ctx context.Context, c reconcileClient, bucket, key string) ([]byte, error) {
	where := "s3://" + bucket + "/" + key
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return nil, fmt.Errorf("read the manifest %q: %w", where, err)
	}
	defer func() { _ = got.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(got.Body, manifest.MaxManifestObjectBytes+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("read the manifest %q: %w", where, err)
	case int64(len(data)) > manifest.MaxManifestObjectBytes:
		return nil, fmt.Errorf("the manifest %q can't be read: it exceeds %d bytes", where, manifest.MaxManifestObjectBytes)
	}
	return data, nil
}

// rootedCommand is cmd with args, each quoted for the shell (shellArg), or,
// when one holds a character that doesn't print, such as a terminal escape,
// a note that names that argument quoted, and no command (the #2774 review,
// finding 2): shellArg quotes for the shell, not the terminal, so the escape
// reached it raw, and a command that holds it can't be pasted as printed.
func rootedCommand(cmd string, args ...string) string {
	quoted := []string{cmd}
	for _, a := range args {
		if terminalSafe(a) != a {
			return fmt.Sprintf("no command is printed for %q, which holds a character a terminal acts on", a)
		}
		quoted = append(quoted, shellArg(a))
	}
	return strings.Join(quoted, " ")
}

// terminalSafe is s with each character that doesn't print but a space,
// such as a terminal escape or a newline, written as Go escapes it
// (strconv.QuoteRune), and each byte no character starts with as %q writes
// it, so a refusal that names a key or an upload ID that anyone who may
// store objects under the prefix wrote can't act on the terminal (the #2774
// review, finding 2). What a refusal quotes is safe already; this is for
// what it names as it is, such as an upload ID.
func terminalSafe(s string) string {
	var b strings.Builder
	changed := false
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1: // a byte no character starts with, as %q writes it
			_, _ = fmt.Fprintf(&b, `\x%02x`, s[i])
			changed = true
		case r == ' ' || unicode.IsPrint(r):
			b.WriteString(s[i : i+n])
		default:
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			changed = true
		}
		i += n
	}
	if !changed {
		return s
	}
	return b.String()
}

// add adds cmd to cmds, once.
func (w *rootedSweepWay) add(cmds *[]string, cmd string) {
	if !slices.Contains(*cmds, cmd) {
		*cmds = append(*cmds, cmd)
	}
}

// text says what w runs first, and then: sweep, what closes an upload's
// entry after a scuttle of its root, and then, what to run after.
func (w rootedSweepWay) text(sweep, then string) string {
	var s []string
	if len(w.deletes) > 0 {
		s = append(s, "Delete each such upload first, which deletes its objects there too and records that in the budget "+
			"store: "+strings.Join(w.deletes, "; "))
	}
	if len(w.scuttles) > 0 {
		which := "each such root"
		if len(w.deletes) > 0 {
			which = "each other such root"
		}
		s = append(s, fmt.Sprintf("Scuttle %s first (which records nothing in the budget store: %s closes the upload's entry "+
			"after it): %s", which, sweep, strings.Join(w.scuttles, "; ")))
	}
	for _, c := range w.checks {
		s = append(s, c.text())
	}
	for _, u := range w.unknowns {
		s = append(s, u.text(sweep))
	}
	return strings.Join(s, ". ") + ". Then " + then
}

// rootedSweepHeld returns, for refuseRootedSweep and refuseRootedPurge,
// what holds a sweep of prefix, everything under which is keys, joined with
// "; ", or "" for none, and what to run first; and kept, each rooted root it
// doesn't hold because another upload's manifest there credits that upload
// with the objects there (rootedKept, #2755), which the sweep leaves and its
// record counts on the upload's entries.
//
// An upload is judged by the manifest restore reads, decrypted with the
// caller's own KMS access, or, for an interrupted upload, by its partial
// manifest (readSweptManifest). #2141 (c) review: under a policy whose
// s3:ListBucket is limited to the prefix as typed, every root is denied, so
// an encrypted or interrupted upload that nothing was read of was refused
// whatever it recorded.
//
// #2141 (c) review, I2: and each root was listed alone under a base S3
// denied, which such a policy denies too: 2N+2 LISTs for N uploads at p,
// before the scuttle's warning and in a dry run too. One root under such a
// base is listed alone now; when S3 denies that too, each other root there
// is taken as denied, with no request (rootedSweepBase.probe).
func rootedSweepHeld(ctx context.Context, client reconcileClient, read sweepManifests, bucket, prefix string,
	keys iter.Seq[string]) (held string, way rootedSweepWay, kept []rootedKept) {
	if prefix == "" {
		return "", way, nil // the whole bucket: every root is swept
	}
	listing := map[string]listedObject{}
	for k := range keys {
		listing[k] = listedObject{}
	}
	var heldBy []string
	bases := map[string]*rootedSweepBase{}
	for _, u := range sweptUploads(maps.Keys(listing)) {
		if u.prefix == "" {
			continue
		}
		rooted := "/" + u.prefix
		type found struct {
			root    string
			objects []string // the first keys listed there
			more    bool     // and more are there
			listErr error
			// listed is what the first page of the listing shows of each
			// object on it (#2713 review).
			listed map[string]rootedListed
		}
		var at []found
		for _, root := range rootedOrphanRoots(u.prefix, u.id) {
			if strings.HasPrefix(root, prefix) {
				continue // swept with the rest
			}
			base := strings.TrimSuffix(root, u.id+"/")
			l, ok := bases[base]
			if !ok {
				l = listRootedSweepBase(ctx, client, bucket, base)
				bases[base] = l
			}
			if l.err == nil && !l.ids[u.id] {
				continue // nothing there
			}
			if l.rootsDenied != nil {
				at = append(at, found{root: root, listErr: l.rootsDenied})
				continue
			}
			out, listErr := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(root),
				MaxKeys: aws.Int32(rootedSweepNamed + 1)})
			l.probe(bucket, base, root, listErr)
			if listErr != nil {
				at = append(at, found{root: root, listErr: fmt.Errorf("list %q: %w", "s3://"+bucket+"/"+root, listErr)})
				continue
			}
			if len(out.Contents) == 0 {
				continue
			}
			f := found{root: root, more: len(out.Contents) > rootedSweepNamed || aws.ToBool(out.IsTruncated),
				listed: map[string]rootedListed{}}
			for i, o := range out.Contents {
				if i < rootedSweepNamed {
					f.objects = append(f.objects, aws.ToString(o.Key))
				}
				f.listed[aws.ToString(o.Key)] = rootedListedOf(o)
			}
			at = append(at, f)
		}
		if len(at) == 0 {
			continue
		}
		sm := readSweptManifest(ctx, client, read, bucket, listing, u)
		var named string                     // a key the manifest names under a rooted root
		var unclaimed map[string]rootedClaim // #2656: by root, why what is there is taken as its own
		if sm.m != nil {
			named = sweptRootedKey(sm.m, bucket, rootedOrphanRoots(u.prefix, u.id))
			if named == "" && !recordsRootedPrefix(sm.m, u.prefix) {
				// Another prefix than "/p", and no key there: what is there
				// is another upload's, or another tool's, when the listing
				// shows it (rootedRootUnclaimed). Anyone who may PutObject
				// under the prefix can store a manifest again that records
				// it, over an upload a v0.44.0-v0.51.1 resume split.
				// #2667 review round 4, finding 9: an encrypted one too,
				// decrypted with the caller's own KMS access. A read trusts
				// it, but what it records says nothing of what is under a
				// root it names nothing in, and budget reconcile holds such
				// an upload's entry open whatever its manifest is
				// (holdRootedRoots), so the scuttle that closes it judges
				// the listing alike.
				// #2713: naming the objects no other upload's manifest
				// there shows are its own.
				unclaimed = map[string]rootedClaim{}
				held := at[:0]
				for _, f := range at {
					c := rootedRootUnclaimed(ctx, client, bucket, f.root, f.objects, f.listed, f.more, f.listErr)
					switch {
					case c.why != "":
						unclaimed[f.root] = c
						f.objects, f.more = c.objects, c.more
						held = append(held, f)
					case len(c.credited) > 0: // #2755
						kept = append(kept, rootedKept{upload: u, root: f.root, objects: c.credited, manifests: c.manifests})
					}
				}
				if at = held; len(at) == 0 {
					continue
				}
			}
		}
		// The #2774 review round 2: each upload ID quoted, as anyone who may
		// store objects under the prefix writes it.
		whose := fmt.Sprintf("upload %q, whose %s%s", u.id, sm.what, sm.copied())
		for _, f := range at {
			var why string
			switch {
			case sm.m == nil && sm.err == nil:
				why = fmt.Sprintf("upload %q, of which no manifest or partial manifest under the prefix can be read to tell "+
					"whether it records the prefix %q, %s", u.id, rooted, unreadRootedFiles(bucket, u.prefix, f.root, f.listErr))
			case sm.err != nil:
				why = fmt.Sprintf("upload %q, whose %s %q can't be read to tell whether it records the prefix %q (%v), %s",
					u.id, sm.what, "s3://"+bucket+"/"+sm.key, rooted, sm.err, unreadRootedFiles(bucket, u.prefix, f.root, f.listErr))
			case recordsRootedPrefix(sm.m, u.prefix):
				why = whose + " " + heldRootedClauseAt(bucket, sm.m.Bucket, sm.m.Prefix, u.id, f.root, f.listErr)
			case unclaimed[f.root].why != "":
				why = fmt.Sprintf("%s records the prefix %q and names nothing under its rooted roots, but %s, %s", whose,
					sm.m.Prefix, unclaimed[f.root].why, unreadRootedFiles(bucket, u.prefix, f.root, f.listErr))
			default:
				why = fmt.Sprintf("%s records the prefix %q but names %q, %s", whose, sm.m.Prefix,
					"s3://"+bucket+"/"+named, unreadRootedFiles(bucket, u.prefix, f.root, f.listErr))
			}
			// A scuttle of the root lists it too, so the way forward is a
			// grant: either tells whose the objects are. #2141 (c) review,
			// N5: kms:Decrypt only when KMS denied the decrypt; S3 denying
			// the GET of the manifest is no want of it.
			var grants []string
			if isAccessDenied(f.listErr) {
				grants = append(grants, "s3:ListBucket on the prefix "+strings.TrimSuffix(f.root, u.id+"/"))
			}
			if sm.sealed && isKMSAccessDenied(sm.err) {
				grants = append(grants, "kms:Decrypt on the KMS key its "+sm.what+" is sealed under")
			}
			if len(grants) > 0 {
				why += " (allow " + strings.Join(grants, ", or ") + ", to tell)"
			}
			switch c := unclaimed[f.root]; {
			case len(c.manifests) > 0:
				// #2713 review: each object held, and why, and no command
				// that deletes anything there.
				heldBy = append(heldBy, why+rootedHeldObjects(bucket, c.held))
				way.checks = append(way.checks, rootedCheck{bucket: bucket, root: f.root, others: c.manifests})
			case sm.deletes(u, f.root, f.listErr):
				heldBy = append(heldBy, why+rootedSweepObjects(bucket, f.objects, f.more))
				way.add(&way.deletes, rootedCommand("cargoship delete", uploadURL(bucket, u.prefix, u.id)))
			default:
				heldBy = append(heldBy, why+rootedSweepObjects(bucket, f.objects, f.more))
				// The #2774 review, finding 1: a scuttle of the root deletes
				// every object there, which may be another upload's. #2780:
				// one S3 didn't list too, which it lists once allowed to.
				if f.listErr != nil {
					way.unknowns = append(way.unknowns, rootedListFailed(bucket, f.root, f.listErr))
					continue
				}
				if n, ok := rootedUnknownIn(ctx, client, read, bucket, f.root, c, f.listed, f.more); ok {
					way.unknowns = append(way.unknowns, n)
					continue
				}
				way.add(&way.scuttles, rootedCommand("cargoship scuttle", "--bucket", bucket, "--prefix", f.root))
			}
		}
	}
	return strings.Join(heldBy, "; "), way, kept
}

// isKMSAccessDenied reports whether err is KMS refusing a request for want
// of permission (AccessDeniedException), as it refuses the Decrypt of a
// manifest's data key to a caller with no kms:Decrypt on its key; not S3
// refusing the GET of the manifest, which isDenial also takes (#2141 (c)
// review, N5).
func isKMSAccessDenied(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "AccessDeniedException"
}

// rootedSweepNamed is how many of the objects under a root
// refuseRootedSweep refuses for it names.
const rootedSweepNamed = 10

// rootedListed is what a listing of a rooted root shows of an object there:
// its size and ETag (#2713 review).
type rootedListed struct {
	size int64
	etag string
}

// rootedListedOf is o as a listing shows it.
func rootedListedOf(o s3types.Object) rootedListed {
	return rootedListed{size: aws.ToInt64(o.Size), etag: aws.ToString(o.ETag)}
}

// rootedVerdict is rootedNamedBy's verdict on an object there: credited to
// the upload whose manifest names it, or, when not, why it is held, as a
// clause that follows the object's URL ("which the manifest of upload A
// records at 9 bytes, where S3 lists 8").
type rootedVerdict struct {
	credited bool
	why      string
}

// rootedHeld is an object of an upload's own shape in a rooted root that no
// other upload's manifest there shows that upload's, and why, as
// rootedVerdict.why says it (#2713 review).
type rootedHeld struct{ key, why string }

// rootedOther is another upload's manifest in a rooted root
// (recordsRootedRoot): its key, the upload it records, and whether that is
// an ID no upload has (resume.ValidateUploadID), which shows the manifest
// isn't a genuine upload's (#2713 review round 3).
type rootedOther struct {
	key, upload string
	invalid     bool
}

// rootedClaim is what rootedRootUnclaimed finds of a rooted root of an
// upload whose manifest records the prefix as typed and names nothing there.
type rootedClaim struct {
	// why says why objects there are taken as the upload's own, "" when the
	// listing shows they aren't.
	why string
	// objects, the first rootedSweepNamed, and more, whether there are
	// more, are the objects to name.
	objects []string
	more    bool
	// manifests is each other upload's manifest there, and held each
	// object of an upload's own shape there that none shows another's, with
	// why (#2713 review).
	manifests []rootedOther
	held      []rootedHeld
	// own is, of each final manifest there read, whether it records the ID
	// of the upload whose root it is (rootedOwnManifest).
	own map[string]bool
	// credited is, where the listing shows every object there of the
	// upload's own shape another's, those objects, at the size it lists
	// (#2755): the sweep doesn't delete them, and its record counts them on
	// the upload's entries (rootedKept).
	credited map[string]int64
	// listErr is the listing of every object there failing, after its first
	// page showed more: whether one is another upload's or another tool's
	// can't be told (rootedUnknownIn; the #2774 review round 2, finding 1).
	listErr error
}

// rootedRootUnclaimed says, in rootedClaim.why, why the objects listed in
// root, a rooted root of an upload whose manifest records the prefix as
// typed and names nothing there, are taken as that upload's own, or "" when
// the listing shows they aren't (#2656): another upload's manifest, directly
// in root, shows each of them another's, or root holds nothing but such
// manifests. #2696: any object there may be the upload's own
// (rootedOwnShaped), not only a chunk or a file under files/, as a direct
// upload from v0.31.0 to v0.43.x stored its files at uploads/<id>/<path>.
// objects are the first keys listed there, listed what the
// listing shows of each, and more is whether more are there, which it lists.
// listErr is S3 failing that listing, which no manifest stands for
// (maintainer decision D1): such a root is held whatever the manifest
// records.
//
// #2667 review round 4, finding 8: another upload's manifest is a final
// one, manifest.json or manifest.json.gz, that can be read, of an upload
// with another ID than root's (round 5, B9), and records the
// rooted prefix whose root root is (recordsRootedRoot): "/p" for
// /p/uploads/<id>/, and "/x/y" for /x/y/uploads/<id>/, the root under x//y
// cleaned, as the release before v0.44.0 that stored an upload to s3://b//p
// wrote it there. Any other name IsManifestObjectName takes, a partial
// manifest or a prune's backup of one, an encrypted one this can't read, or
// one that records another prefix, shows nothing of whose the objects are.
//
// #2713: such a manifest shows another's only the objects it names, read as
// a copy stored there is read (rootedNamedBy), as delete takes only the
// objects its manifest names (#2663). Anyone who may store objects under
// the prefix can store one that names nothing, and a scuttle of the prefix
// took the upload's chunks there for another's, closed its entry and
// deleted its manifest, which left them billed with nothing naming them.
// The review: and one that names them, since an upload names its objects
// predictably (shard-0/chunk-0.tar.zst). So it shows another's only an
// object it names at the size the listing shows, and at the ETag the listing
// shows where it records one: evidence one who may only store objects there
// can't give. Round 2: no object there is read, since a scuttle, a dry run
// too, that read each one such a manifest names would take hours and cost
// transfer over a large copy, and couldn't read one in GLACIER or one it
// may not read. Round 4: anyone who may list the objects, HEAD or GET them
// (either answers an object's size), or who knows their sizes, can give the
// evidence, leaving the ETag out, and so clear the root. #2755: so a root
// such a manifest clears is no trust decision. The sweep deletes none of
// its objects, and they are credited (rootedClaim.credited): the sweep's
// record counts them on the upload's entries, which stay open on them. That
// errs high if they are the other upload's, never low. Before, the record
// closed the entries, which left the upload's objects billed with nothing
// naming them.
func rootedRootUnclaimed(ctx context.Context, client reconcileClient, bucket, root string, objects []string,
	listed map[string]rootedListed, more bool, listErr error) rootedClaim {
	if listErr != nil {
		return rootedClaim{why: "no manifest shows what that listing would: anyone who may store objects under the prefix can " +
			"store one again", objects: objects, more: more}
	}
	if more {
		listed = map[string]rootedListed{}
		missing, err := listEveryObject(ctx, client, bucket, root, func(o s3types.Object) {
			listed[aws.ToString(o.Key)] = rootedListedOf(o)
		})
		if err == nil && missing {
			err = errors.New("S3 answers that the bucket doesn't exist")
		}
		if err != nil {
			return rootedClaim{why: fmt.Sprintf("whose objects are there can't be told: the listing of %q failed (%v)",
				"s3://"+bucket+"/"+root, err), objects: objects, more: more, listErr: err}
		}
		objects = slices.Sorted(maps.Keys(listed))
	}
	// A final manifest directly in root, of another ID than root's, that
	// records the prefix rooted is another upload's, the one stored there;
	// Holding would find this upload's own under the prefix.
	c := rootedClaim{own: map[string]bool{}}
	_, rootID := path.Split(strings.TrimSuffix(root, "/"))
	verdicts := map[string]rootedVerdict{}
	for _, k := range objects {
		rel, ok := strings.CutPrefix(k, root)
		if !ok || rel != manifest.ManifestFileName && rel != manifest.ManifestFileNameGZ {
			continue
		}
		m, err := readListedManifestAsRecorded(ctx, client, bucket, k)
		c.own[k] = err == nil && m.UploadID == rootID
		if err != nil || !recordsRootedRoot(m, root) {
			continue
		}
		// #2713 review round 3: one that records an ID no upload has shows
		// none of them its upload's.
		o := rootedOther{key: k, upload: m.UploadID, invalid: resume.ValidateUploadID(m.UploadID) != nil}
		c.manifests = append(c.manifests, o)
		if !o.invalid {
			rootedNamedBy(m, root, listed, verdicts)
		}
	}
	// #2696: another upload's manifest is that upload's, not held.
	theirs := map[string]bool{}
	for _, o := range c.manifests {
		theirs[o.key] = true
	}
	for _, k := range objects {
		if v := verdicts[k]; rootedOwnShaped(root, k) && !theirs[k] && !v.credited {
			if v.why == "" {
				v.why = "which no other upload's manifest there names"
			}
			c.held = append(c.held, rootedHeld{key: k, why: v.why})
		}
	}
	if len(c.held) == 0 {
		credited := map[string]int64{}
		for _, k := range objects {
			if rootedOwnShaped(root, k) && !theirs[k] {
				credited[k] = listed[k].size
			}
		}
		return rootedClaim{manifests: c.manifests, credited: credited}
	}
	if len(c.manifests) == 0 {
		c.why = "objects are there, and no other upload's manifest that records its rooted prefix is stored " +
			"there, so they are taken as its own: a direct upload from v0.31.0 to v0.43.x stored its files at " +
			"uploads/<id>/<path>, not under files/, so any object there may be one (#2696), and anyone who may store " +
			"objects under the prefix can store its manifest again to record it"
		c.objects, c.more = objects[:min(len(objects), rootedSweepNamed)], len(objects) > rootedSweepNamed
		return c
	}
	c.why = fmt.Sprintf("objects there aren't named by the manifest of another upload stored there "+
		"(%s), at the size the listing shows, and the ETag where it records one, so they are taken as its own: anyone who may "+
		"store objects under the prefix can store such a manifest, naming objects by the names an upload gives them",
		rootedOthersOf(bucket, c.manifests))
	for _, h := range c.held[:min(len(c.held), rootedSweepNamed)] {
		c.objects = append(c.objects, h.key)
	}
	c.more = len(c.held) > rootedSweepNamed
	return c
}

// rootedOthersOf names manifests, other uploads' manifests in a rooted root
// (rootedRootUnclaimed), each quoted, with the upload ID it records, quoted,
// as anyone may write it (#2713 review round 3), joined with "; ".
func rootedOthersOf(bucket string, manifests []rootedOther) string {
	var others []string
	for _, o := range manifests {
		if o.invalid {
			others = append(others, fmt.Sprintf("%q, which records the upload ID %q, which isn't valid", "s3://"+bucket+"/"+o.key,
				o.upload))
			continue
		}
		others = append(others, fmt.Sprintf("%q, of upload %q", "s3://"+bucket+"/"+o.key, o.upload))
	}
	return strings.Join(others, "; ")
}

// rootedKept is a rooted root of upload that a sweep of a prefix leaves
// (rootedSweepHeld, #2755): another upload's manifest there, of manifests,
// names each object there of the upload's own shape at the size the listing
// shows, objects, by key, at that size. Anyone who may list the root and
// store objects under the prefix can store such a manifest, so the sweep
// makes no trust decision on it: it deletes none of them, refuses nothing,
// and its record counts them on the upload's entries (heldRootedOf), which
// stay open on them until they are gone. That errs high if they are the
// other upload's, never low.
type rootedKept struct {
	upload    uploadAt
	root      string
	objects   map[string]int64
	manifests []rootedOther
}

// bytes is what k's objects hold.
func (k rootedKept) bytes() int64 {
	var n int64
	for _, size := range k.objects {
		n += size
	}
	return n
}

// heldRootedOf is, by upload, the roots of kept and the objects there, as
// the record of a sweep counts them (sweptCleaned.rooted): what is under
// such a root after the sweep is the upload's, a data object unless it is a
// final manifest or a control object, each of objects one (heldRooted.owns).
// nil is none.
func heldRootedOf(kept []rootedKept) map[uploadAt]heldRooted {
	if len(kept) == 0 {
		return nil
	}
	out := map[uploadAt]heldRooted{}
	for _, k := range kept {
		h := out[k.upload]
		h.roots = append(h.roots, k.root)
		if h.files == nil {
			h.files = map[string]bool{}
		}
		for key := range k.objects {
			h.files[key] = true
		}
		out[k.upload] = h
	}
	return out
}

// printKeptRooted says on w what a sweep leaves of kept (#2755): each root,
// whose manifest there names its objects, and each object, quoted, the first
// rootedSweepNamed, with no command that deletes anything there, since they
// may be that upload's. With a budget store, it says the upload's entry
// stays open on them until they are gone.
func printKeptRooted(w io.Writer, bucket string, kept []rootedKept, budget bool) {
	if len(kept) == 0 {
		return
	}
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("⚠️  Not deleted, outside the prefix: another upload's manifest in each of these roots names the objects there at the\n")
	p("   size the listing shows. Anyone who may list a root and store objects under the prefix can store such a manifest, so\n")
	p("   whose they are can't be told, and none is deleted. Each is billed still:\n")
	for _, k := range kept {
		p("   - upload %q (%q): %s (%s) under %q, which %s names:\n", k.upload.id, cost.UploadLocation(bucket, k.upload.prefix),
			counted(len(k.objects), "object", "objects"), humanize.Bytes(uint64(k.bytes())), "s3://"+bucket+"/"+k.root,
			rootedOthersOf(bucket, k.manifests))
		keys := slices.Sorted(maps.Keys(k.objects))
		for _, key := range keys[:min(len(keys), rootedSweepNamed)] {
			p("     %q\n", "s3://"+bucket+"/"+key)
		}
		if n := len(keys) - rootedSweepNamed; n > 0 {
			p("     and %d more\n", n)
		}
		if budget {
			p("     Not deleted, so upload %q's budget entry stays open on them until they are gone.\n", k.upload.id)
		}
	}
	p("   Check whose they are before you remove any: the other upload's manifest there may be genuine.\n\n")
}

// rootedHeldObjects names held, as rootedSweepObjects names objects, each
// quoted, with why it is held (#2713 review): the first rootedSweepNamed,
// then how many more.
func rootedHeldObjects(bucket string, held []rootedHeld) string {
	var named []string
	for _, h := range held[:min(len(held), rootedSweepNamed)] {
		named = append(named, fmt.Sprintf("%q, %s", "s3://"+bucket+"/"+h.key, h.why))
	}
	if n := len(held) - rootedSweepNamed; n > 0 {
		named = append(named, fmt.Sprintf("and %d more", n))
	}
	return " (" + strings.Join(named, "; ") + ")"
}

// rootedNamedBy judges, in verdicts, each object of an upload's own shape
// listed in root (listed) that m, another upload's manifest stored directly
// there (recordsRootedRoot), names, read as a copy stored there is read:
// re-keyed to root's upload ID (manifest.RelocateUploadID, as a restore of
// the root with --allow-relocated reads it), each key resolved under the
// rooted prefix it records, and at every other key a read may find it at
// (manifest.ObjectKeys.Alternates). An object another entry, or another
// such manifest, proves better keeps that verdict. m is changed (#2713).
//
// The review: a key alone shows nothing, since an upload names its objects
// predictably. Round 2: an object is judged by the listing alone, and none
// is read. A chunk is judged by its entry (ChunkEntry): the size its writer
// recorded it wrote (manifest.StoredChunkSize, its CompressedSize) against
// the size listed. Round 4: one whose entry doesn't show its writer wrote
// it (no checksum and no frame index, or a format before 2.1) by the
// CompressedSize it records all the same; one that records none is held. A direct upload's file is judged by its entry (FileEntry): its
// Size and, where it records one, its ObjectETag against the listing. A
// chunked file's key names its chunk, which the chunk's entry judges; one
// that names a chunk the manifest doesn't list shows nothing (round 4).
func rootedNamedBy(m *manifest.Manifest, root string, listed map[string]rootedListed, verdicts map[string]rootedVerdict) {
	by := m.UploadID
	_, id := path.Split(strings.TrimSuffix(root, "/"))
	manifest.RelocateUploadID(m, id)
	at := manifest.NewObjectKeys(m, m.Prefix)
	// keysOf is each key a read may find the object at s3Key at that the
	// listing shows there, of an upload's own shape.
	keysOf := func(s3Key string) []string {
		if s3Key == "" {
			return nil
		}
		k := at.Key(s3Key)
		var found []string
		for _, c := range append([]string{k}, at.Alternates(k)...) {
			if _, ok := listed[c]; ok && rootedOwnShaped(root, c) && !slices.Contains(found, c) {
				found = append(found, c)
			}
		}
		return found
	}
	judge := func(k string, v rootedVerdict) {
		if cur, ok := verdicts[k]; !ok || !cur.credited && v.credited {
			verdicts[k] = v
		}
	}
	// of is the manifest that names an object, in a held one's why, with the
	// ID it records quoted, as anyone may write it (#2713 review round 3).
	of := fmt.Sprintf("the manifest of upload %q", by)
	chunks := map[string]bool{}
	for i := range m.Chunks {
		c := &m.Chunks[i]
		for _, k := range keysOf(c.S3Key) {
			chunks[k] = true
			// Round 4: one whose entry doesn't show its writer wrote the size
			// it records, as a copy of an upload before format 2.1 records it,
			// is judged by that size, which shows no less than the residual
			// one who knows the sizes can give; held only when it records none.
			n := manifest.StoredChunkSize(c, m.Version)
			if n == 0 {
				n = c.CompressedSize
			}
			switch o := listed[k]; {
			case n <= 0:
				judge(k, rootedVerdict{why: "which " + of + " records no size of"})
			case n != o.size:
				judge(k, rootedVerdict{why: fmt.Sprintf("which %s records at %d bytes, where S3 lists %d", of, n, o.size)})
			default:
				judge(k, rootedVerdict{credited: true})
			}
		}
	}
	for i := range m.Files {
		f := &m.Files[i]
		for _, k := range keysOf(f.S3Key) {
			if chunks[k] {
				continue
			}
			// Round 4: an entry of a chunk's member, by its ChunkID or a key
			// of a chunk's shape, shows nothing of the object as a direct
			// file, whose size it doesn't record: one its manifest doesn't
			// list as a chunk is held.
			if f.ChunkID != 0 || rootedChunkShaped(root, k) {
				judge(k, rootedVerdict{why: "which " + of + " names only as a chunk it doesn't list"})
				continue
			}
			o := listed[k]
			if f.Size != o.size {
				judge(k, rootedVerdict{why: fmt.Sprintf("which %s records at %d bytes, where S3 lists %d", of, f.Size, o.size)})
				continue
			}
			if want, got := strings.Trim(f.ObjectETag, "\""), strings.Trim(o.etag, "\""); want != "" && want != got {
				listed := "none"
				if got != "" {
					listed = strconv.Quote(got)
				}
				judge(k, rootedVerdict{why: fmt.Sprintf("which %s records at the ETag %q, where S3 lists %s", of, want, listed)})
				continue
			}
			judge(k, rootedVerdict{credited: true})
		}
	}
}

// recordsRootedRoot reports whether m, a manifest stored directly in root,
// an upload root that starts with "/", is another upload's that records the
// rooted prefix root is the root of an upload under (rootedRootsOf, by
// root's upload ID): the prefix a release before v0.44.0 was given for an
// upload it stored there. #2667 review round 5, B9: a manifest of the upload
// whose root it is, by its ID, shows the objects there that upload's own,
// not another's.
func recordsRootedRoot(m *manifest.Manifest, root string) bool {
	_, id := path.Split(strings.TrimSuffix(root, "/"))
	return m.UploadID != id && manifest.IsRootedPrefix(m.Prefix) &&
		slices.Contains(rootedRootsOf(manifest.NormalizePrefix(m.Prefix), id), root)
}

// rootedOwnShaped reports whether key, under root, may be an object of the
// upload's own there: any object in root. #2696: it took only a chunk, under
// a shard-... directory or a balance's chunk-..., and a direct upload's
// file, under files/, for one. But from v0.31.0 to v0.43.x a direct upload
// stored its files at uploads/<id>/<path>, not under files/, so a file of
// one such as /p/uploads/V/a.txt was taken for another tool's object, the
// root for unclaimed, and a scuttle of p deleted V's manifest and closed
// its entry while the file stayed billed. Another upload's final manifest
// directly in root, read as one (rootedRootUnclaimed), and what it names,
// are that upload's.
func rootedOwnShaped(root, key string) bool {
	return strings.HasPrefix(key, root) && key != root
}

// rootedChunkShaped reports whether key, under root, has the shape of a
// chunk there: under a shard-... directory, or a balance's chunk-... (#2713
// review round 4), not of a direct upload's file, under files/ or, from
// v0.31.0 to v0.43.x, anywhere else in root (#2696).
func rootedChunkShaped(root, key string) bool {
	rel, ok := strings.CutPrefix(key, root)
	if !ok {
		return false
	}
	if dir, _, nested := strings.Cut(rel, "/"); nested {
		return strings.HasPrefix(dir, "shard-")
	}
	return strings.HasPrefix(rel, "chunk-")
}

// sweepManifests reads, for rootedSweepHeld, what a plaintext final
// manifest in the listing doesn't tell of an upload. final reads its final
// manifest as restore reads it, an encrypted one decrypted, a copy's too
// (manifest.DownloadOptions.AllowRelocated), re-keyed to u, and returns the
// upload ID it records when that is another. partial reads an interrupted
// upload's partial manifest, decrypted when it is encrypted, as delete reads
// one, whatever upload ID it records: a partial manifest isn't re-keyed
// (#2514). sealed decrypts data, the encrypted manifest object stored at
// key, final or partial, as one of upload id, with the caller's own KMS
// access, bound to id (CSH-SEC-004), for a manifest found in a rooted root
// by its key (rootedOwnManifest, #2780). A nil one reads nothing.
type sweepManifests struct {
	final   func(ctx context.Context, bucket string, u uploadAt) (*manifest.Manifest, string, error)
	partial func(ctx context.Context, bucket string, u uploadAt) (*manifest.Manifest, error)
	sealed  func(ctx context.Context, key string, data []byte, id string) (*manifest.Manifest, error)
}

// s3SweepManifests is sweepManifests through client and kmsClient: the
// final manifest by manifest.DownloadFromS3WithOptions, as restore reads it
// (readUploadManifest), and the partial one as delete does
// (readPartialManifests).
func s3SweepManifests(client *s3.Client, kmsClient *kms.Client) sweepManifests {
	return sweepManifests{
		final: func(ctx context.Context, bucket string, u uploadAt) (*manifest.Manifest, string, error) {
			m, src, err := manifest.DownloadFromS3WithOptions(ctx, client, kmsClient, bucket, u.prefix, u.id,
				manifest.DownloadOptions{AllowRelocated: true})
			return m, src.RelocatedFrom, err
		},
		partial: func(ctx context.Context, bucket string, u uploadAt) (*manifest.Manifest, error) {
			return manifest.DownloadPartialManifestFromS3WithDecryption(ctx, client, kmsClient, bucket, u.prefix, u.id)
		},
		sealed: func(ctx context.Context, key string, data []byte, id string) (*manifest.Manifest, error) {
			if path.Base(key) == manifest.PartialEncryptedManifestFileNameGZ {
				return manifest.DecryptPartialManifest(ctx, kmsClient, data, id)
			}
			return manifest.DecryptManifestObject(ctx, kmsClient, data, strings.HasSuffix(key, ".gz"), id)
		},
	}
}

// sweptManifest is what readSweptManifest read of an upload: m, from key,
// its final manifest or its partial one (what), sealed when it is
// encrypted, or err, the read of it that failed. m and err are both nil
// when the listing holds neither. from is the upload ID m records when
// that is another: it was copied or moved here.
type sweptManifest struct {
	m      *manifest.Manifest
	what   string
	key    string
	sealed bool
	from   string
	err    error
}

// copied says, after "whose manifest", that sm's was copied or moved from
// another upload, or is "".
func (sm sweptManifest) copied() string {
	if sm.from == "" {
		return ""
	}
	return fmt.Sprintf(" (copied or moved from upload %q)", sm.from)
}

// deletes reports whether `cargoship delete` of upload u, whose manifest sm
// is, deletes what root, one of its rooted roots, holds, listErr being the
// listing of root: sm records "/p" (it is held rooted, and delete lists and
// deletes its rooted roots), records u's own ID, and root is one of the
// roots delete deletes (manifest.RootedUploadRoots), but the one path.Join
// cleans "/x/.." to, /uploads/<id>/, which it refuses for (planRootedDelete).
// One S3 couldn't list is refused by delete too. #2141 (c) review, N4.
func (sm sweptManifest) deletes(u uploadAt, root string, listErr error) bool {
	if sm.m == nil || sm.from != "" || listErr != nil || !recordsRootedPrefix(sm.m, u.prefix) {
		return false
	}
	roots := manifest.RootedUploadRoots(sm.m)
	if manifest.RootedCleanedAtBucketRoot(sm.m.Prefix) {
		roots = roots[:1]
	}
	return slices.Contains(roots, root)
}

// readSweptManifest reads, for rootedSweepHeld, the manifest upload u is
// judged by: an encrypted final manifest in listing first, as restore reads
// one, then a plaintext one, then, for an interrupted upload, its partial
// manifest.
//
// #2141 (c) review, I1 (b): one that records another upload ID was copied or
// moved here, as `delete --allow-relocated` deletes one. It is judged by its
// own prefix and keys, as delete judges one: a final manifest re-keyed to u,
// as restore reads one (manifest.RelocateUploadID), and a partial one as it
// is, which records "/p" when its keys name the original's objects under
// /p/uploads/<original>/, and is held then, as delete refuses it (#2514).
// It was refused as one that can't be read, under a role that can't list
// the rooted roots.
func readSweptManifest(ctx context.Context, client reconcileClient, read sweepManifests, bucket string,
	listing map[string]listedObject, u uploadAt) sweptManifest {
	recorded := func(sm sweptManifest) sweptManifest {
		switch {
		case sm.err != nil || sm.m == nil || sm.m.UploadID == u.id:
		case !manifest.IsUploadIDSegment(sm.m.UploadID):
			sm.m, sm.err = nil, fmt.Errorf("the %s %q records upload %q, not %q", sm.what, "s3://"+bucket+"/"+sm.key, sm.m.UploadID, u.id)
		default:
			sm.from = sm.m.UploadID
		}
		return sm
	}
	if key, ok := manifestIn(listing, u, manifest.EncryptedManifestFileNameGZ, manifest.EncryptedManifestFileName); ok {
		sm := sweptManifest{what: "manifest", key: key, sealed: true, err: errors.New("no reader of it")}
		if read.final != nil {
			sm.m, sm.from, sm.err = read.final(ctx, bucket, u)
		}
		return sm
	}
	if key, ok := plaintextManifestIn(listing, u); ok {
		m, err := readListedManifestAsRecorded(ctx, client, bucket, key)
		sm := recorded(sweptManifest{m: m, what: "manifest", key: key, err: err})
		if sm.from != "" {
			manifest.RelocateUploadID(sm.m, u.id)
		}
		return sm
	}
	readPartial := func(sm sweptManifest) sweptManifest {
		if read.partial == nil {
			sm.err = errors.New("no reader of it")
			return sm
		}
		sm.m, sm.err = read.partial(ctx, bucket, u)
		return recorded(sm)
	}
	if key, ok := manifestIn(listing, u, manifest.PartialEncryptedManifestFileNameGZ); ok {
		return readPartial(sweptManifest{what: "partial manifest", key: key, sealed: true})
	}
	if key, ok := manifestIn(listing, u, manifest.PartialManifestFileNameGZ); ok {
		return readPartial(sweptManifest{what: "partial manifest", key: key})
	}
	return sweptManifest{}
}

// manifestIn returns the key of the first of names listing holds in upload
// u's root, under each of its uploads prefixes in turn.
func manifestIn(listing map[string]listedObject, u uploadAt, names ...string) (string, bool) {
	for _, lp := range manifest.UploadsPrefixes(u.prefix) {
		for _, name := range names {
			if k := lp + u.id + "/" + name; hasKey(listing, k) {
				return k, true
			}
		}
	}
	return "", false
}

// recordsRootedPrefix reports whether m records "/p" for prefix p: one a
// release before v0.44.0 stored under a rooted root.
func recordsRootedPrefix(m *manifest.Manifest, prefix string) bool {
	return manifest.IsRootedPrefix(m.Prefix) && manifest.NormalizePrefix(m.Prefix) == prefix
}

// sweptRootedKey returns the first key m names under one of roots, in
// bucket, or "". A manifest that names one there is held by what is there,
// whatever prefix it records, as budget reconcile judges one (#2141).
func sweptRootedKey(m *manifest.Manifest, bucket string, roots []string) string {
	var keys []string
	for i := range m.Chunks {
		keys = append(keys, m.Chunks[i].S3Key)
	}
	for i := range m.Files {
		keys = append(keys, m.Files[i].S3Key)
	}
	for i := range m.Shards {
		keys = append(keys, m.Shards[i].ChunkKeys...)
	}
	for _, k := range keys {
		k = strings.TrimPrefix(k, "s3://"+bucket+"/")
		if slices.ContainsFunc(roots, func(root string) bool { return strings.HasPrefix(k, root) }) {
			return k
		}
	}
	return ""
}

// rootedSweepBase is what a listing of one of the bases refuseRootedSweep
// lists, /p/uploads/ or /p//uploads/, or the base path.Join cleans
// "/p/uploads" to, found: the upload IDs with objects there, or err.
//
// probed is, for a base S3 denies listing, a root under it having been
// listed alone, and rootsDenied, when S3 denied that one too, what each
// other root there is taken as, with no request (probe).
type rootedSweepBase struct {
	ids         map[string]bool
	err         error
	probed      bool
	rootsDenied error
}

// probe takes listErr, the listing of root under base alone, as the probe
// of l, when S3 denies listing base and no root under it was listed alone
// yet. #2141 (c) review, I2: under a policy whose s3:ListBucket has the
// condition s3:prefix p/*, as the role of a cleanup of p has, every root is
// denied as its base is, and each upload's was listed: 2N+2 denied LISTs for
// N uploads at p. One that S3 denies too makes l take each other root under
// base as denied, unlisted; one it lists makes l list each root alone, so a
// policy that grants the roots and not their base gets a precise answer. A
// failure of another kind tells neither, so the next root is the probe.
func (l *rootedSweepBase) probe(bucket, base, root string, listErr error) {
	if l.probed || !isAccessDenied(l.err) || listErr != nil && !isAccessDenied(listErr) {
		return
	}
	l.probed = true
	if listErr != nil {
		l.rootsDenied = &unlistedRootError{bucket: bucket, base: base, probe: root, err: listErr}
	}
}

// unlistedRootError is why rootedSweepHeld takes a root under base as one
// S3 denies listing, with no request (rootedSweepBase.probe): S3 denied
// listing base, and probe, the first root under it listed alone (err).
type unlistedRootError struct {
	bucket, base, probe string
	err                 error
}

func (e *unlistedRootError) Error() string {
	return fmt.Sprintf("not listed: S3 denied listing %q, and %q under it (%v), so each other root there is taken as denied",
		"s3://"+e.bucket+"/"+e.base, "s3://"+e.bucket+"/"+e.probe, e.err)
}

func (e *unlistedRootError) Unwrap() error { return e.err }

// listRootedSweepBase lists base in bucket for refuseRootedSweep, by upload
// ID. #2141 (c): it lists each base once, for every upload at the prefix it
// is of, rather than each root of each upload, which nearly always holds
// nothing: a sweep of a prefix with N uploads made 2N LISTs more. Only an
// upload found there has its root listed, to name its objects and to confirm
// them: S3 can answer a prefix that holds only delete markers, as the
// emulator does. A base it can't list, as under a policy whose s3:ListBucket
// has an s3:prefix condition, has its roots listed alone
// (rootedSweepBase.probe).
//
// #2141 (c) review, N3: a page truncated with no token to go on, or with one
// it was already asked for, or not marked truncated with one, fails the
// listing (checkPageToken), as listEveryObject's does. The paginator ended
// the listing there, so an upload whose ID was on a later page had its root
// never listed, and the scuttle went on though that root held its data.
func listRootedSweepBase(ctx context.Context, client reconcileClient, bucket, base string) *rootedSweepBase {
	l := &rootedSweepBase{ids: map[string]bool{}}
	where := "s3://" + bucket + "/" + base
	pages := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(base),
		Delimiter: aws.String("/")})
	sent := map[string]bool{}
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return &rootedSweepBase{err: fmt.Errorf("list %s: %w", where, err)}
		}
		if err := checkPageToken(where, page, sent); err != nil {
			return &rootedSweepBase{err: err}
		}
		for _, cp := range page.CommonPrefixes {
			l.ids[strings.TrimSuffix(strings.TrimPrefix(aws.ToString(cp.Prefix), base), "/")] = true
		}
		for _, o := range page.Contents {
			if id, _, ok := strings.Cut(strings.TrimPrefix(aws.ToString(o.Key), base), "/"); ok {
				l.ids[id] = true
			}
		}
	}
	return l
}

// rootedSweepObjects names, for refuseRootedSweep, objects, the first keys
// listed under a root it refuses for, and says when more are there.
func rootedSweepObjects(bucket string, objects []string, more bool) string {
	if len(objects) == 0 {
		return ""
	}
	named := make([]string, len(objects))
	for i, k := range objects {
		// #2713 review round 4: quoted, as the listing gives them, which
		// anyone who may store objects there writes.
		named[i] = strconv.Quote("s3://" + bucket + "/" + k)
	}
	s := " (" + strings.Join(named, ", ")
	if more {
		s += ", and more"
	}
	return s + ")"
}

// unreadRootedFiles says, for refuseRootedSweep, of an upload at prefix
// whose manifest can't tell whether it records the prefix "/p", what root,
// one of its rooted roots (rootedOrphanRoots), holds: objects, or listErr,
// the listing of it that failed. #2141 (c): and where that root is, where a
// release before v0.44.0 stored an upload to s3://b//p (rootedStoredAt), or
// a direct upload's files for s3://b//x//y, under the prefix with its // or
// . or .. collapsed (#2143).
func unreadRootedFiles(bucket, prefix, root string, listErr error) string {
	where := fmt.Sprintf("a release before v0.44.0 stored a direct upload's files for s3://%s//%s, under the prefix with its "+
		"// or . or .. collapsed (#2143)", bucket, prefix)
	for _, base := range manifest.RootedUploadsPrefixes(prefix) {
		if strings.HasPrefix(root, base) {
			where = rootedStoredAt(bucket, prefix, root)
		}
	}
	if listErr != nil {
		return fmt.Sprintf("and the listing of %q, where %s, failed (%v), so they may be there", "s3://"+bucket+"/"+root, where,
			listErr)
	}
	return fmt.Sprintf("and objects are under %q, where %s", "s3://"+bucket+"/"+root, where)
}

// holdsOwnManifest reports whether objects hold a final manifest or control
// object of upload at, directly in its root.
func holdsOwnManifest(objects map[string]listedObject, at uploadAt) bool {
	for k := range objects {
		for _, c := range candidatesOfKey(k) {
			if c.upload == at && (isFinalManifestName(c.name) || isUploadControlObject(c.name)) {
				return true
			}
		}
	}
	return false
}

// sweptCleaned is what a sweep's budget record counts of what is kept under
// the prefix cleaned (listBeforeSweep): cleaned is, by upload, every object
// of the upload's root there (bindKeptCleaned). rooted is, by upload, the
// rooted roots the sweep leaves that another upload's manifest there names
// the objects of (heldRootedOf, #2755): the record lists them after the
// sweep, and counts what is there as the upload's, so its entries stay open
// on it.
type sweptCleaned struct {
	cleaned map[uploadAt]cleanedFiles
	rooted  map[uploadAt]heldRooted
}

// bindKeptCleaned binds, for each root of kept (cleanedRootsKept), every
// object in it to its upload, so that the sweep's record counts each left
// there as the upload's (cleanedFiles.unheld), in files/ and outside it,
// whatever manifest the root holds or the upload's under the prefix records.
// They are what the record's own listing of the root after the sweep finds
// there (cleanedFiles.whole), not what kept found before the scuttle asked
// to confirm: an object stored there since is counted too (the #2804
// review, round 1, finding 1). The record leaves the upload out when that
// listing fails (listCleaned). A root S3 denied listing refuses the scuttle before it
// deletes anything (refuseUnlistedCleaned).
//
// #2799: it read the upload's manifest under the prefix, and bound only the
// files it records there, with the copies of them a resume kept (#2165), and
// what of its files/ root there the sweep's rule keeps and books
// (cleanedFiles.swept, #2163). An upload whose manifest couldn't be read, or
// recorded a key it couldn't count, was left out of the record, its entry
// open as it was. But the sweep's rule takes a root that holds an object
// named like a manifest for an upload's, by its name, and counts files/
// alone, so a planted "{}" there, over a chunked manifest that records no
// file there (#2656), or the files a direct upload of v0.31.0 to v0.43.x
// stored in the root itself, outside files/, counted as nothing left, and
// the record closed the entry whole while they stay billed, which errs low.
// So no name decides here: what is left in the root counts on the entry,
// which errs high where it is another upload's, never low, as a delete
// counts what is left in such a root (#2782).
func bindKeptCleaned(kept []keptCleaned) sweptCleaned {
	var s sweptCleaned
	for _, k := range kept {
		if s.cleaned == nil {
			s.cleaned = map[uploadAt]cleanedFiles{}
		}
		s.cleaned[k.upload] = cleanedFiles{root: k.root,
			at:     uploadAt{prefix: manifest.NormalizePrefix(manifest.CleanedPrefix(k.upload.prefix)), id: k.upload.id},
			unheld: true, whole: true}
	}
	return s
}

// plaintextManifestIn is the key of upload u's plaintext final manifest that
// listing holds, in the order the readers look for one (plaintextManifestRank).
func plaintextManifestIn(listing map[string]listedObject, u uploadAt) (string, bool) {
	for _, lp := range manifest.UploadsPrefixes(u.prefix) {
		for _, name := range []string{manifest.ManifestFileNameGZ, manifest.ManifestFileName} {
			if k := lp + u.id + "/" + name; hasKey(listing, k) {
				return k, true
			}
		}
	}
	return "", false
}

// hasKey reports whether listing holds key.
func hasKey(listing map[string]listedObject, key string) bool {
	_, ok := listing[key]
	return ok
}

// printKeptCleaned says on w what a scuttle of a prefix leaves stored of
// kept, its uploads' roots under the prefix cleaned, and the scuttle of each
// root that deletes it, to run first. #2150 review, M1: the upload's
// manifest under the prefix is what names its files there. Once the scuttle
// deletes it, nothing does. A scuttle of the root first leaves the manifest,
// and the scuttle of the prefix then closes the entry itself. One after it
// records its deletion under the prefix cleaned, which closes no entry
// recorded at the upload's location (cost.AccrualDeletion.Location), so,
// with a budget store, it names the reconcile at that location that closes
// the entry then. Until then `budget reconcile --apply` keeps the entry
// open, unmeasured, while the root holds objects (holdCleanedRoots, #2136),
// where it closed the entry as gone while they stayed billed. #2150 review,
// N2: each argument is quoted as a shell takes it (shellArg).
//
// #2799: a root that holds an object named like a final manifest or control
// object of the upload stored at the prefix cleaned (keptCleaned.named) may
// hold that upload's objects, so no scuttle of it is named: it says what is
// there, that it may be that upload's, and, with a budget store, that the
// entry of the upload the scuttle sweeps stays open on it, as the record
// counts it (bindKeptCleaned), until it is gone. The #2804 review, round 3,
// finding 6: where it is a copy of the upload, a reconcile that lists the
// prefix cleaned finds the upload there, moved or a replica, keeps the entry
// open, and names the run with --adopt (and --moved-at, for a replica) that
// closes it and opens one for the copy, so the notice names that reconcile.
// Round 1 said such a reconcile closes the entry itself, which it doesn't.
// Round 5: where an open entry of the upload at the prefix cleaned counts
// the copy already, as one --adopt opened there does, the record counts it
// on this entry too (bindKeptCleaned), and both bill it until that
// reconcile, which closes this one as gone, so the notice says so, and how
// to close it by hand.
func printKeptCleaned(w io.Writer, bucket string, kept []keptCleaned, budget bool) {
	if len(kept) == 0 {
		return
	}
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("⚠️  Stored outside the prefix, so scuttle doesn't delete them: a direct upload before v0.52.0 to a prefix with an\n")
	p("   interior // or a . or .. segment stored its files under the prefix with those collapsed. Each is billed still:\n")
	commands := false
	for _, k := range kept {
		// #2779: the root and the error name a listed key, and the prefix may
		// be a manifest's, so each is written so it can't act on the terminal,
		// and no command is printed for one that holds what would
		// (rootedCommand).
		location := cost.UploadLocation(bucket, k.upload.prefix)
		if k.err != nil {
			p("   - upload %q (%s): its root %s can't be listed: %s\n", k.upload.id, terminalSafe(location),
				terminalSafe("s3://"+bucket+"/"+k.root), terminalSafe(k.err.Error()))
			continue
		}
		p("   - upload %q (%s): %s (%s) under %s\n", k.upload.id, terminalSafe(location),
			counted(len(k.objects), "object", "objects"), humanize.Bytes(uint64(k.bytes())), terminalSafe("s3://"+bucket+"/"+k.root))
		if k.named {
			cleanedAt := cost.UploadLocation(bucket, manifest.CleanedPrefix(k.upload.prefix))
			p("     It holds an object named like a manifest of upload %q stored at %s, so they may be that upload's: nothing "+
				"here says to delete them.\n", k.upload.id, terminalSafe(cleanedAt))
			if budget {
				closeBy := rootedCommand("cargoship budget entry close PROJECT", "--upload", k.upload.id, "--location", location)
				if terminalSafe(k.upload.id) == k.upload.id && terminalSafe(location) == location {
					closeBy += ` --class CLASS --at TIME --note "WHY" --apply`
				}
				p("     This scuttle doesn't delete them, so upload %q's budget entry stays open on them until they are gone. If "+
					"they are a copy of the upload, %s finds it there. Where an open entry of the upload there counts it already, "+
					"as one budget reconcile --adopt opened does, both entries bill it until that run, which closes this one; "+
					"otherwise it names the run with --adopt that closes this one and opens one for the copy, as S3 bills a move. "+
					"Or close this one by hand: %s.\n", k.upload.id,
					rootedCommand("cargoship budget reconcile", "--location", cleanedAt, "--apply"), closeBy)
			}
			continue
		}
		p("     To delete them, before this scuttle: %s\n", rootedCommand("cargoship scuttle", "--bucket", bucket, "--prefix", k.root))
		if budget {
			p("     After it: that scuttle, then %s\n", rootedCommand("cargoship budget reconcile", "--location", location, "--apply"))
		}
		commands = true
	}
	if commands {
		p("   Scuttle each root first: once this scuttle deletes an upload's manifest, nothing names its files there.\n")
		if budget {
			p("   This scuttle then closes each upload's budget entry. After it, `cargoship budget reconcile --apply` keeps an\n")
			p("   upload's entry open while its root there holds objects, and closes it once that root's scuttle deletes them.\n")
		}
	}
	p("\n")
}

// leftStoredLine is what a scuttle's summary says it left stored of kept,
// and of rooted, the rooted roots another upload's manifest names the
// objects of (#2755), or "" when it left nothing there.
func leftStoredLine(kept []keptCleaned, rooted ...rootedKept) string {
	var objects, uploads, unlisted int
	var size int64
	for _, k := range kept {
		if k.err != nil {
			unlisted++
			continue
		}
		objects += len(k.objects)
		size += k.bytes()
		uploads++
	}
	var parts []string
	if uploads > 0 {
		parts = append(parts, fmt.Sprintf("%s (%s) of %s, under the prefix with its // or . or .. collapsed (see above)",
			counted(objects, "object", "objects"), humanize.Bytes(uint64(size)), counted(uploads, "upload", "uploads")))
	}
	if unlisted > 0 {
		more := ""
		if uploads > 0 {
			more = " more"
		}
		parts = append(parts, fmt.Sprintf("%d%s %s root there can't be listed", unlisted, more, plural(unlisted, "upload's", "uploads'")))
	}
	if len(rooted) > 0 {
		objects, size = 0, 0
		ups := map[uploadAt]bool{}
		for _, k := range rooted {
			objects += len(k.objects)
			size += k.bytes()
			ups[k.upload] = true
		}
		parts = append(parts, fmt.Sprintf("%s (%s) of %s, in rooted roots another upload's manifest names them in (see above)",
			counted(objects, "object", "objects"), humanize.Bytes(uint64(size)), counted(len(ups), "upload", "uploads")))
	}
	return strings.Join(parts, "; ")
}

// counted is n, then one for n of 1, else many: "1 object", "2 objects".
func counted(n int, one, many string) string {
	return fmt.Sprintf("%d %s", n, plural(n, one, many))
}
