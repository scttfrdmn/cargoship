package manifest

import (
	"path"
	"slices"
	"strings"
)

// directFilesDir is the directory a direct upload's files sit in under its
// upload root since v0.44.0 (#1020): "<prefix>/uploads/<id>/files/".
const directFilesDir = "files/"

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
	upload := strings.TrimSuffix(root, directFilesDir)
	nested = slices.ContainsFunc(UploadRootsOf(copyKey), func(r string) bool {
		return len(r) > len(upload) && strings.HasPrefix(r, upload)
	})
	return copyKey, nested, true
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

// cleanedFileKey reports whether f, an entry of m, records the key the direct
// uploader before #2052 stored its file at under m's prefix as path.Join
// cleaned it (cleanedPrefix): m is a direct upload, and the key, leading
// slashes dropped, is exactly "<cleaned>/uploads/<m.UploadID>/files/<path>",
// or "<cleaned>/uploads/<m.UploadID>/<path>" as v0.31.0 to v0.43.x stored it,
// <path> being the file's path as that uploader keyed it (uploaderPath). A
// prefix keeps an interior "//", or a "." or ".." segment, as typed, and that
// uploader stored each file of x//y at x/y/uploads/<id>/files/<path>, apart
// from its manifest and chunks at x//y/uploads/<id>/.
//
// #2088 review, H1: only such a key, of such an entry, is read there
// (ObjectKeys). The cleaned prefix's uploads/ tree holds every upload of the
// dataset stored there, which a manifest under the prefix as typed can name
// but doesn't own: a key there that the entry's own upload didn't store, a
// chunk's, a manifest's, or another upload's, is scoped under the prefix as
// typed, as every other key is (ResolveObjectKey). An entry can still claim
// another upload's ID and path, so delete, prune and lifecycle act on such a
// key only when no manifest is stored in its root (ObjectKeys.InCleanedPrefix).
func cleanedFileKey(m *Manifest, f *FileEntry) bool {
	// Before v0.31.0 (format 2.1) the key was "<cleaned>/<path>" (fullKeys).
	c := cleanedPrefix(m.Prefix)
	if c == "" || f.S3Key == "" || !m.IsDirectUpload() || fullKeys(m) || !IsUploadIDSegment(m.UploadID) {
		return false
	}
	rel, ok := uploaderPath(m.SourcePath, f.Path)
	if !ok {
		return false
	}
	key := strings.TrimLeft(f.S3Key, "/")
	root := c + "/" + uploadsDir + m.UploadID + "/"
	return key == root+directFilesDir+rel || key == root+rel
}

// ownObjectShaped reports whether key, a direct file's key in the prefix as
// path.Join cleaned it, c (cleanedFileKey), names an upload's own object in
// the root it is in rather than a file (#2088 review, R2): it has the form
// v0.31.0 to v0.43.x stored a file at, "<c>/uploads/<id>/<path>", with no
// files/ segment, and <path> is a chunk's, under a shard-… directory, as the
// chunked uploaders store them, or a manifest's, a name in the root that
// starts with "manifest.", which StoredUploads.Holding looks for. A file of
// that form can be at any key of the root, so an entry can name such an
// object by a path it claims. One of an upload stored at c that hasn't saved
// its first manifest yet (#1691) is in a root Holding finds nothing in.
func ownObjectShaped(c, key string) bool {
	rest, ok := strings.CutPrefix(key, c+"/"+uploadsDir)
	if !ok {
		return false
	}
	_, rel, ok := strings.Cut(rest, "/")
	if !ok || strings.HasPrefix(rel, directFilesDir) {
		return false
	}
	return strings.HasPrefix(rel, "shard-") || !strings.Contains(rel, "/") && strings.HasPrefix(rel, manifestNamePrefix)
}

// IsUploadIDSegment reports whether id is one key segment path.Join keeps as
// it is.
func IsUploadIDSegment(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
}

// uploaderPath returns the path the direct uploader keyed the file at p by,
// under the upload's source root sourcePath: p relative to it, or p's base
// name when it is outside it, cleaned, as path.Join cleaned it into the key.
// ok is false for a path no key ends in.
func uploaderPath(sourcePath, p string) (rel string, ok bool) {
	if rel = RelativeToSource(sourcePath, p); rel == p {
		rel = path.Base(p)
	}
	rel = path.Clean(rel)
	return rel, rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") && !strings.HasPrefix(rel, "/")
}

// UnrecordableCleanedKeys returns the paths of m's files whose keys are where
// a direct upload before #2052 stored them under its prefix as path.Join
// cleaned it (cleanedFileKey), as the version that recorded each one says,
// and that m, written as it is, would no longer read there: a merged chain's
// file of an older version, which has its own upload ID. A manifest written
// from the chain, as prune's compaction writes one, must not record these, or
// it names objects it can't read, and that nothing deletes.
func UnrecordableCleanedKeys(m *Manifest) []string {
	var paths []string
	for i := range m.Files {
		if f := &m.Files[i]; f.cleanedKey && !cleanedFileKey(m, f) {
			paths = append(paths, f.Path)
		}
	}
	return paths
}
