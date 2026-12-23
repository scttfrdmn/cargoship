package manifest

import (
	"context"
	"slices"
	"strings"
)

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

// InUploadRootBelow reports whether key is in an upload root below root, an
// upload's own: one of the roots of key's uploads/ segments (UploadRootsOf)
// that is longer than root and starts with it, …/files/sub/uploads/B/ below
// …/uploads/A/ (#2125 review B1′).
func InUploadRootBelow(root, key string) bool {
	return slices.ContainsFunc(UploadRootsOf(key), func(r string) bool {
		return len(r) > len(root) && strings.HasPrefix(r, root)
	})
}
