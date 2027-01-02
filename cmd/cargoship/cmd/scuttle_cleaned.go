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
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/dustin/go-humanize"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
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

// pasteableCommand is cmd with args, each quoted for the shell (shellArg), or,
// when one holds a character that doesn't print, such as a terminal escape,
// a note that names that argument quoted, and no command (the #2774 review,
// finding 2): shellArg quotes for the shell, not the terminal, so the escape
// reached it raw, and a command that holds it can't be pasted as printed.
func pasteableCommand(cmd string, args ...string) string {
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
// of the upload's root there (bindKeptCleaned).
type sweptCleaned struct {
	cleaned map[uploadAt]cleanedFiles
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
		// and no command is printed for one that holds what would.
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
				closeBy := pasteableCommand("cargoship budget entry close PROJECT", "--upload", k.upload.id, "--location", location)
				if terminalSafe(k.upload.id) == k.upload.id && terminalSafe(location) == location {
					closeBy += ` --class CLASS --at TIME --note "WHY" --apply`
				}
				p("     This scuttle doesn't delete them, so upload %q's budget entry stays open on them until they are gone. If "+
					"they are a copy of the upload, %s finds it there. Where an open entry of the upload there counts it already, "+
					"as one budget reconcile --adopt opened does, both entries bill it until that run, which closes this one; "+
					"otherwise it names the run with --adopt that closes this one and opens one for the copy, as S3 bills a move. "+
					"Or close this one by hand: %s.\n", k.upload.id,
					pasteableCommand("cargoship budget reconcile", "--location", cleanedAt, "--apply"), closeBy)
			}
			continue
		}
		p("     To delete them, before this scuttle: %s\n", pasteableCommand("cargoship scuttle", "--bucket", bucket, "--prefix", k.root))
		if budget {
			p("     After it: that scuttle, then %s\n", pasteableCommand("cargoship budget reconcile", "--location", location, "--apply"))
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
// or "" when it left nothing there.
func leftStoredLine(kept []keptCleaned) string {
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
	return strings.Join(parts, "; ")
}

// counted is n, then one for n of 1, else many: "1 object", "2 objects".
func counted(n int, one, many string) string {
	return fmt.Sprintf("%d %s", n, plural(n, one, many))
}
