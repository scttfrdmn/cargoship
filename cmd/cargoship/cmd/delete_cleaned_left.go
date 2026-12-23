package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// cleanedLeft is what a delete of an upload under a prefix path.Join changes
// leaves in the upload's root under the prefix as path.Join cleaned it,
// x/y/uploads/<id>/ under x//y, where a direct upload before v0.52.0 stored
// its files (#2688). root is that root, "" when there is none; at is the
// upload at the prefix cleaned whose root that is too; listed is what it
// holds, sorted; keys is those of listed the delete doesn't take
// (leaving); failed is why it couldn't be listed.
//
// #2782 review, round 4: stored is whether the upload may have stored
// objects there: the manifest read records files of it there, or copies a
// resume kept of them (cleanedFilesOf, withCleanedCopies), or the listing
// found objects there. Only then is the root bound whole (bound), and a
// listing that failed said. Round 5, 1: or the listing failed other than
// by S3's denial, as on a 503, a throttle or a timeout, which says nothing
// of what is there: the residual of round 4, a root left unbound and
// unsaid, is a denial's alone. named is whether keys hold an object named
// like a manifest or control object of at (holdsOwnManifest), which may
// make them that upload's. objects is what the listing found, by key, with
// each object's size.
type cleanedLeft struct {
	root    string
	at      uploadAt
	listed  []string
	keys    []string
	failed  error
	stored  bool
	named   bool
	objects map[string]listedObject
}

// listCleanedLeft lists the root under the prefix cleaned of upload uploadID,
// read from prefix in bucket, for the delete to say what it leaves there
// (print). A chunked manifest, of whatever upload it was, which a writer
// replaced a direct upload's with, as anyone who may PutObject under the
// prefix can, records none of the upload's files there: delete looked only
// for those a direct manifest records (uploadCleanedCopies, cleanedFilesOf),
// took the manifest and the chunk it named, and said "Deletion complete!",
// while the files the direct upload stored there stay stored and billed,
// and no manifest names them. What the root holds is said, and isn't
// deleted: it is named by no manifest delete reads. deleting is the keys
// the delete takes, left out (leaving).
//
// #2782 review, round 2: listed once the keys the delete takes are final,
// after deletablePriors and derivedRefusal: listed before, an object at a
// key it looked at and then kept was left out. Round 3: on every path, a
// direct manifest's, an interrupted upload's and one with no manifest, as
// a planted direct manifest records one file there and leaves the rest
// unsaid, and a partial manifest naming a chunk records none. It is only
// said: the budget store's record lists the root itself, before the
// deletion and after it, and counts all of it as the upload's
// (wholeCleanedRoot), so a listing that fails here is said, and refuses
// nothing.
//
// Round 4: cleaned is what the record binds of the manifest read there
// (withCleanedCopies), which says, with the listing, whether the upload may
// have stored there (cleanedLeft.stored).
func listCleanedLeft(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix, uploadID string,
	deleting []string, cleaned map[uploadAt]cleanedFiles) cleanedLeft {
	root := cleanedUploadRoot(prefix, uploadID)
	if root == "" {
		return cleanedLeft{}
	}
	l := cleanedLeft{root: root, at: uploadAt{prefix: manifest.NormalizePrefix(manifest.CleanedPrefix(prefix)), id: uploadID}}
	for _, c := range cleaned {
		l.stored = l.stored || c.root == root
	}
	objects, err := listObjectsUnder(ctx, client, bucket, []string{root})
	if err != nil {
		l.failed, l.stored = err, l.stored || !isAccessDenied(err)
		return l
	}
	l.listed, l.objects = slices.Sorted(maps.Keys(objects)), objects
	l.stored = l.stored || len(l.listed) > 0
	return l.leaving(deleting)
}

// leaving is l, its keys those it listed that deleting, the keys a delete
// takes, doesn't hold.
func (l cleanedLeft) leaving(deleting []string) cleanedLeft {
	taken := make(map[string]bool, len(deleting))
	for _, k := range deleting {
		taken[k] = true
	}
	l.keys = slices.DeleteFunc(slices.Clone(l.listed), func(k string) bool { return taken[k] })
	return l.withNamed()
}

// saidElsewhere is l, its keys without those of said, which another line of
// the delete's summary names as kept, for a reason of its own: a copy of a
// file the upload's root below it may hold (printKeptUnderCleanedRoots,
// printCleanedCopies), an object another upload names (printKept,
// printKeptAt), or one in another upload's root (printDeleteKeptRooted).
// The #2782 review, round 5, 2: they were listed again as Not deleted, with
// another reason, and counted there twice. Round 6, 2: before the prompt,
// an object an upload held rooted keeps in its root path.Join cleaned
// (printKeptUnderCleanedRoot) too. That root, /x/y/uploads/<id>/, starts
// with the slash path.Join keeps, and l's, x/y/uploads/<id>/, never does,
// so none is l's today; the summary after the deletion doesn't name them,
// so it doesn't pass them.
func (l cleanedLeft) saidElsewhere(said ...[]string) cleanedLeft {
	drop := map[string]bool{}
	for _, ks := range said {
		for _, k := range ks {
			drop[k] = true
		}
	}
	l.keys = slices.DeleteFunc(slices.Clone(l.keys), func(k string) bool { return drop[k] })
	return l.withNamed()
}

// withNamed is l, its named set by its keys.
func (l cleanedLeft) withNamed() cleanedLeft {
	left := make(map[string]listedObject, len(l.keys))
	for _, k := range l.keys {
		left[k] = listedObject{}
	}
	l.named = holdsOwnManifest(left, l.at)
	return l
}

// bound is cleaned with the upload's root there bound whole
// (wholeCleanedRoot) where the upload may have stored there (l.stored), and
// cleaned as it is otherwise, as v0.54.0 recorded the delete (#2782 review,
// round 4). Bound on every path, the record listed that root for every
// delete under such a prefix, so a role whose s3:ListBucket covers the
// prefix alone, x//y/*, left each unrecorded, a chunked upload's of today
// too, which never stored there.
func (l cleanedLeft) bound(cleaned map[uploadAt]cleanedFiles, prefix, uploadID string) map[uploadAt]cleanedFiles {
	if !l.stored {
		return cleaned
	}
	return wholeCleanedRoot(cleaned, prefix, uploadID)
}

// wholeCleanedRoot is cleaned with the root of upload uploadID, read from
// prefix, under the prefix as path.Join cleaned it (cleanedUploadRoot)
// bound whole (cleanedFiles.whole), for the budget store's record of its
// delete: each object the record's listings find there, before the
// deletion and after it, is the upload's, by the root it is under, in
// files/ and outside it, where v0.31.0 to v0.43.x stored a direct upload's
// files (#2782 review, 1), whatever manifest the root holds (round 2). It
// replaces what cleaned binds of the upload there.
//
// #2782 review, round 3: bound so on every path, and by the record's own
// listings. A bound direct manifest recording one of the upload's files
// there had the record count that one alone, so a planted one hid the
// rest; an interrupted upload whose partial manifest names a chunk had
// none counted; and the keys a listing before the prompt found left out
// an object stored there since. Each closed the upload's entry whole while
// what the root holds stays billed. That errs high where the root holds
// another upload's objects, which the record counts as the upload's.
// Round 4: on every path where the upload may have stored there
// (cleanedLeft.bound).
func wholeCleanedRoot(cleaned map[uploadAt]cleanedFiles, prefix, uploadID string) map[uploadAt]cleanedFiles {
	root := cleanedUploadRoot(prefix, uploadID)
	if root == "" {
		return cleaned
	}
	out := maps.Clone(cleaned)
	if out == nil {
		out = map[uploadAt]cleanedFiles{}
	}
	out[uploadAt{prefix: manifest.NormalizePrefix(prefix), id: uploadID}] = cleanedFiles{root: root,
		at: uploadAt{prefix: manifest.NormalizePrefix(manifest.CleanedPrefix(prefix)), id: uploadID}, unheld: true, whole: true}
	return out
}

// print is printBy for delete.
func (l cleanedLeft) print(w io.Writer, bucket, prefix string) {
	l.printBy(w, bucket, prefix, "delete")
}

// printBy says on w what l leaves stored and billed in bucket, for an upload
// read from prefix, by the command by, which deletes the upload: delete, or
// dataset prune, which deletes a version it prunes (#2783). It may be
// another upload's, so nothing says to remove it (#2782 review, round 2).
// Round 4: a listing that failed is said only where the upload may have
// stored there (l.stored); and where what is left
// holds an object named like a manifest of the upload at the prefix
// cleaned (l.named), it names, with a budget store, the reconcile that
// judges it there and the close by hand, as scuttle does (#2804). Round 6:
// the keys are what anyone who may PutObject there chose, and a failed
// listing's error may quote them, so each is written as terminalSafe writes
// it, as printNamed writes what it names.
func (l cleanedLeft) printBy(w io.Writer, bucket, prefix, by string) {
	where := terminalSafe(fmt.Sprintf("where a direct upload of a release from v0.31.0 to v0.51.1 to s3://%s/%s stored its files",
		bucket, manifest.NormalizePrefix(prefix)))
	b, root := terminalSafe(bucket), terminalSafe(l.root)
	switch {
	case l.failed != nil && !l.stored: // round 4: a root the upload never stored in is no part of it
	case l.failed != nil:
		why := "listing it failed"
		if isAccessDenied(l.failed) {
			why = "S3 denied listing it"
		}
		_, _ = fmt.Fprintf(w, "   Not looked at:    s3://%s/%s, %s: %s (%s). %s takes nothing there but what the manifest "+
			"read records, and what else is there, which may be another upload's, stays stored and billed. With a budget "+
			"store, this upload's entry stays open on what the record of this deletion finds there, or as it is when that "+
			"listing fails too\n", b, root, where, why, terminalSafe(l.failed.Error()), by)
	case len(l.keys) > 0:
		_, _ = fmt.Fprintf(w, "   Not deleted:      %d object(s) under s3://%s/%s, %s, that %s doesn't take. They stay "+
			"stored and billed, and may be another upload's. With a budget store, this upload's budget entry stays open on "+
			"them until they are gone:\n", len(l.keys), b, root, where, by)
		keys := make([]string, len(l.keys))
		for i, k := range l.keys {
			keys[i] = terminalSafe(k)
		}
		listObjectURLs(w, b, keys)
		if l.named {
			l.printNamed(w, bucket, prefix)
		}
	}
}

// printNamed says on w that what l leaves in bucket holds an object named
// like a manifest of l.at, the upload at the prefix cleaned, for an upload
// read from prefix, and, with a budget store, what closes the upload's
// entry, in the words scuttle says them in (printKeptCleaned, #2804). The
// record counts it all on the upload's entry, which errs high where it is
// that other upload's (#2782 review, round 4).
func (l cleanedLeft) printNamed(w io.Writer, bucket, prefix string) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	cleanedAt := cost.UploadLocation(bucket, l.at.prefix)
	p("     It holds an object named like a manifest of upload %q stored at %s, so they may be that upload's: nothing "+
		"here says to delete them.\n", l.at.id, terminalSafe(cleanedAt))
	if !budgetStoreExists() {
		return
	}
	location := cost.UploadLocation(bucket, prefix)
	closeBy := rootedCommand("cargoship budget entry close PROJECT", "--upload", l.at.id, "--location", location)
	if terminalSafe(l.at.id) == l.at.id && terminalSafe(location) == location {
		closeBy += ` --class CLASS --at TIME --note "WHY" --apply`
	}
	p("     If they are a copy of the upload, %s finds it there. Where an open entry of the upload there counts it already, "+
		"as one budget reconcile --adopt opened does, both entries bill it until that run, which closes this one; "+
		"otherwise it names the run with --adopt that closes this one and opens one for the copy, as S3 bills a move. "+
		"Or close this one by hand: %s.\n", rootedCommand("cargoship budget reconcile", "--location", cleanedAt, "--apply"),
		closeBy)
}
