package manifest

import (
	"context"
	"path"
	"strings"
)

// FROZEN FOR #3109. #3168 removed the direct files a release before
// v0.52.0 stored under a prefix as path.Join cleaned it (x/y/uploads/<id>/
// files/ for x//y): no reader resolves, reads or acts on them, and a
// manifest that records a prefix that isn't canonical is refused
// (FromJSON). The budget code, under the patch freeze until its redesign
// (#3109), still calls the helpers below, so they are kept here as they
// were, and nothing else may call them (TestCleanedHelpersAreBudgetsAlone).
// ObjectKeys no longer sets what InCleanedPrefix and
// OwnObjectInCleanedPrefix report, so both report false for every key, as
// they did for every manifest under a canonical prefix. Remove this file
// with the budget code's calls in #3109.

// cleanedPrefix returns prefix, trimmed of slashes, as path.Join cleaned it
// into a direct upload's file keys before #2052 ("x//y" and "x/./y" are
// "x/y", "x/../y" is "y"), when that is another prefix than prefix as typed.
// It is "" for a prefix path.Join left as it was, and for one it cleaned to
// the bucket root, such as "x/..": such a file's key is a bucket-root
// upload's, and nothing tells the two apart.
func cleanedPrefix(prefix string) string {
	p := NormalizePrefix(prefix)
	if p == "" {
		return ""
	}
	if c := path.Clean(p); c != p && c != "." {
		return c
	}
	return ""
}

// CleanedPrefix returns prefix as path.Join cleaned it into a direct upload's
// file keys before #2052, "x/y" for "x//y", when that is another prefix than
// prefix as typed, and "" otherwise (cleanedPrefix). A manifest can record a
// key ObjectKeys.InCleanedPrefix reports only under a prefix it returns one
// for, so a reader that lists the prefix as typed can tell from it alone
// whether such files may be outside that listing (#2095).
func CleanedPrefix(prefix string) string {
	return cleanedPrefix(prefix)
}

// CleanedFilesRoot returns the root a direct upload before #2052 stored the
// files of upload uploadID in under prefix, as path.Join cleaned it
// (cleanedPrefix): "<cleaned>/uploads/<id>/files/", x/y/uploads/<id>/files/
// under x//y. It is "" for a prefix path.Join leaves as it is, or cleans to
// the bucket root, and for an upload ID that isn't one key segment: their
// files are under no other root.
//
// #2095: a resume reads it, for the class a file it skips is stored in, and
// to find how an upload stopped before its first partial-manifest save stores
// its files. The cleaned prefix holds the uploads stored there, which no
// manifest under the prefix as typed owns, so a key there is acted on only
// under #2088 review H1's binding: one with no ".", ".." or empty segment
// below the root, in no upload root that holds an upload's manifest
// (StoredUploads.Holding). A resume deletes there the copy of a file the
// source no longer has (#1959, #2113), and its sweep deletes a file, or
// aborts a multipart upload, that a stopped run left there (#2111). The copy
// there of a file the resume stored again it keeps; delete, prune and
// lifecycle take it with the file (CleanedCopyKey, #2126).
func CleanedFilesRoot(prefix, uploadID string) string {
	c := cleanedPrefix(prefix)
	if c == "" || !IsUploadIDSegment(uploadID) {
		return ""
	}
	return c + "/" + uploadsDir + uploadID + "/" + directFilesDir
}

// CleanedCopyKey returns the key a direct upload before #2052 stored the
// file at whose key under prefix as typed is key: the same path in the
// upload's files/ root under the prefix as path.Join cleaned it
// (CleanedFilesRoot), x/j/uploads/<id>/files/a.txt for
// x//j/uploads/<id>/files/a.txt (#2126). ok is false when key is no direct
// file's in an upload's files/ root under prefix, when its path there has a
// ".", ".." or empty segment, which a store that maps keys onto a filesystem
// can take for another object's, and when prefix has no other cleaned form.
//
// A resume with #2052 of a direct upload such a release stopped before its
// first partial-manifest save stores each file again as typed, and keeps the
// stopped run's copy there, as a store can hold the two keys as one object
// (#2125). The manifest records the file as typed, so no entry names the
// copy. Delete, prune and lifecycle take it with its file, under #2088
// review H1's binding: they act on it only when no upload's manifest is
// stored in a root it is in (StoredUploads.Holding). nested is whether it is
// in an upload root below the upload's own there (UploadRootsOf): the root
// of another upload, stored at a prefix inside the upload's files/ with its
// manifest under another spelling of that prefix, which nothing listed from
// the copy finds (#2125 review B1′). They never act on one of those.
func CleanedCopyKey(prefix, key string) (copyKey string, nested, ok bool) {
	id, name, found := UploadIDFromKey(UploadsPrefix(prefix), key)
	if !found {
		return "", false, false
	}
	rel, file := strings.CutPrefix(name, directFilesDir)
	root := CleanedFilesRoot(prefix, id)
	if !file || root == "" || !plainPath(rel) {
		return "", false, false
	}
	copyKey = root + rel
	return copyKey, InUploadRootBelow(strings.TrimSuffix(root, directFilesDir), copyKey), true
}

// plainPath reports whether rel, a key below a root, has no ".", ".." or
// empty segment.
func plainPath(rel string) bool {
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// LeftoverFate is what a resume's sweep does with an object a stopped run
// left in an upload's files/ root under its prefix as path.Join cleaned it
// (CleanedFilesRoot), x/y/uploads/<id>/files/ under x//y, that the upload's
// manifest doesn't name (#2111). CleanedLeftoverOf gives it. The sweep acts
// on it, and `budget reconcile` counts by it what the sweep booked, so the
// two keep to one rule (#2160).
type LeftoverFate int

const (
	// LeftoverIgnored is a key outside the root, or with a ".", ".." or
	// empty segment below it, which a store that maps keys onto a filesystem
	// can take for another object's (#2113). The sweep neither deletes nor
	// books it.
	LeftoverIgnored LeftoverFate = iota
	// LeftoverHeld is one in an upload root that holds an object named like
	// an upload's manifest, final or partial (StoredUploads.Holding): that
	// upload's (#2088 review H1), or this upload's, as no name tells which.
	// The sweep keeps it, says so, and books it (#2821), and `budget
	// reconcile` holds the upload as booked (#2806).
	LeftoverHeld
	// LeftoverNested is one in an upload root below the upload's own that
	// holds none (InUploadRootBelow). An upload stored at a prefix inside the
	// upload's files/ stores its objects in such a root when its manifest is
	// under another spelling of that prefix, which no listing from the key
	// finds, so it may be that upload's (#2125 review B1′). The sweep keeps
	// it, says so, and books it.
	LeftoverNested
	// LeftoverFree is one in no upload root that holds a manifest, and in
	// none below the upload's own: the stopped run's. The sweep deletes it,
	// but for the copy of a file the resume stored again, which it keeps and
	// books (#2125).
	LeftoverFree
	// LeftoverUnchecked is one whose roots couldn't be checked for a
	// manifest. The sweep keeps it, says so, and books it, and so it does
	// every other object it asked of with it.
	LeftoverUnchecked
)

// IsCleanedLeftover reports whether key is an object a resume's sweep looks
// at in root, an upload's files/ root under its prefix cleaned
// (CleanedFilesRoot): one under it with no ".", ".." or empty segment below
// it. The sweep leaves any other, and doesn't book it (LeftoverIgnored).
func IsCleanedLeftover(root, key string) bool {
	rel, under := strings.CutPrefix(key, root)
	return root != "" && under && plainPath(rel)
}

// CleanedLeftoverOf returns the fate of the object at key, one a stopped run
// left in root, an upload's files/ root under its prefix cleaned
// (CleanedFilesRoot), that the upload's manifest doesn't name. stored is asked
// whether an upload's manifest is in each root key is in, its own and any
// other (UploadRootsOf), as `cargoship delete` asks of a key there (#2088
// review H1). A check that fails is LeftoverUnchecked, with its error.
func CleanedLeftoverOf(ctx context.Context, stored *StoredUploads, root, key string) (LeftoverFate, error) {
	if !IsCleanedLeftover(root, key) {
		return LeftoverIgnored, nil
	}
	held, err := stored.Holding(ctx, key)
	switch {
	case err != nil:
		return LeftoverUnchecked, err
	case held != "":
		return LeftoverHeld, nil
	case InUploadRootBelow(strings.TrimSuffix(root, directFilesDir), key):
		return LeftoverNested, nil
	}
	return LeftoverFree, nil
}

// InCleanedPrefix reports whether key, an object key Key returned, is a
// direct file's that a release before #2052 stored under the prefix as
// path.Join cleaned it (cleanedFileKey), outside the prefix the manifest is
// read from. #2088 review, H1: the root it is in, "<cleaned>/uploads/<id>/",
// is in the uploads/ tree of another dataset, the one at the cleaned prefix,
// and a manifest's upload ID isn't bound to where it is read from: a manifest
// planted at x//y/uploads/<id>/ can claim the ID and paths of an upload at
// x/y. So delete, prune and lifecycle act on such a key only when no manifest
// is stored in that root (StoredUploads.Holding), as they act on a chunk's
// PriorObjectKey. A real upload's root there holds only its files: its
// manifest is under the prefix as typed.
func (k *ObjectKeys) InCleanedPrefix(key string) bool {
	return k.outside[key]
}

// OwnObjectInCleanedPrefix reports whether key, one InCleanedPrefix reports,
// has the shape of an upload's own object in the root it is in, a chunk's or
// a manifest's, not a file's (#2088 review, R2): a direct upload from v0.31.0
// to v0.43.x stored each file at "<cleaned>/uploads/<id>/<path>", so an entry
// can name any object of the root by the path it claims. Holding guards such
// a key only once the upload stored there has saved a manifest, and a chunked
// upload stores chunks before its first partial manifest (#1691). Delete,
// prune and lifecycle never act on such a key: it is kept, as one another
// upload may own.
//
// #2689 review, 3: so is each CompactedRootFile.
func (k *ObjectKeys) OwnObjectInCleanedPrefix(key string) bool {
	return k.ownShaped[key]
}
