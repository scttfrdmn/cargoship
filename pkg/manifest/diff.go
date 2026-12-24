package manifest

import "sort"

// FileDiff summarizes the per-path differences between two effective file sets
// (each from a MergeChain/ResolveEffective view), for `dataset diff` (#521).
type FileDiff struct {
	Added    []string // paths present in `to` but not `from`
	Removed  []string // paths present in `from` but not `to`
	Modified []string // paths in both whose content differs, or may (Unverified)
	// Unverified are the paths of Modified whose content isn't known to
	// differ (#2887): of one size, where a side records no checksum, and
	// stored again, or with another modification time.
	Unverified []string
	Unchanged  int // paths in both that are identical
}

// DiffFiles compares two effective file sets by path. A path present on only one
// side is Added/Removed; a path on both is Modified when its content differs and
// Unchanged otherwise. Content is compared by Checksum when both entries carry
// one (the strong signal), else by Size, then by ContentHash when both carry
// one. #2887: an entry of the same size where a side records no checksum or
// content hash (sync --no-file-checksums, a version from before v0.38.0) is
// Modified, and Unverified, when it names another stored object or another
// modification time: it was stored again, and was counted as Unchanged.
// Output slices are sorted for deterministic reporting.
func DiffFiles(from, to []FileEntry) FileDiff {
	fromByPath := make(map[string]FileEntry, len(from))
	for _, f := range from {
		fromByPath[f.Path] = f
	}
	toByPath := make(map[string]FileEntry, len(to))
	for _, f := range to {
		toByPath[f.Path] = f
	}

	var d FileDiff
	for p, tf := range toByPath {
		ff, ok := fromByPath[p]
		if !ok {
			d.Added = append(d.Added, p)
			continue
		}
		switch fileChangeOf(ff, tf) {
		case fileUnverified:
			d.Unverified = append(d.Unverified, p)
			fallthrough
		case fileModified:
			d.Modified = append(d.Modified, p)
		default:
			d.Unchanged++
		}
	}
	for p := range fromByPath {
		if _, ok := toByPath[p]; !ok {
			d.Removed = append(d.Removed, p)
		}
	}
	sort.Strings(d.Added)
	sort.Strings(d.Removed)
	sort.Strings(d.Modified)
	sort.Strings(d.Unverified)
	return d
}

// fileChange is how two entries for the same path compare (fileChangeOf).
type fileChange int

const (
	fileUnchanged  fileChange = iota // the same content, or the same object
	fileModified                     // content known to differ
	fileUnverified                   // stored again, or of another time: it may differ
)

// fileChangeOf compares two entries for the same path: by checksum when both
// carry one, otherwise by size, then by content hash when both carry one, as
// sameBytes does. Without either hash, entries of one size are unchanged only
// when they name one stored object, at one place in it, with one modification
// time (#2887): a file stored again holds bytes no record compares.
func fileChangeOf(a, b FileEntry) fileChange {
	switch {
	case a.Checksum != "" && b.Checksum != "":
		if a.Checksum != b.Checksum {
			return fileModified
		}
		return fileUnchanged
	case a.Size != b.Size:
		return fileModified
	case a.ContentHash != "" && b.ContentHash != "":
		if a.ContentHash != b.ContentHash {
			return fileModified
		}
		return fileUnchanged
	case a.S3Key != b.S3Key || a.ArchiveOffset != b.ArchiveOffset || !a.ModTime.Equal(b.ModTime):
		return fileUnverified
	}
	return fileUnchanged
}

// HasChanges reports whether the diff found any added, removed, or modified path.
func (d FileDiff) HasChanges() bool {
	return len(d.Added) > 0 || len(d.Removed) > 0 || len(d.Modified) > 0
}
