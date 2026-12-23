package manifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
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

// cleanedPath returns prefix as path.Join cleans it into a key, trimmed of
// slashes, whether or not that is another prefix than prefix as typed (as
// cleanedPrefix has it): "x/y" for "x//y", "/x/y/", "x/./y" and "x/y", and
// "" for one that cleans to the bucket root (#2689 review round 10, 3).
func cleanedPath(prefix string) string {
	return strings.TrimPrefix(path.Clean("/"+NormalizePrefix(prefix)), "/")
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
//
// #2798: and only where a direct upload of a release that wrote m's format
// stored a file (keyInLayoutOf), as a duplicate's key is read there (the
// #2775 review, round 2): directly in the root at format 2.2 alone, in
// files/ at 2.2 or 2.3; and, directly in the root, never at the name of an
// object an upload stores of its own (storedObjectName), a manifest's, a
// partial manifest's or a chunk's. It bound the entry's own path there
// whatever the format and the name, so a version planted under x//y that
// claims the ID of an upload stored at x/y read that upload's manifest or
// chunk as a file of a path it chose, and restore wrote those bytes there.
// A name in files/, an upload root below it included, is the upload's own
// file's: such a tree of the source, files/d/uploads/B/manifest.json, is
// read there, as reconcile counts it (#2106 review), where a duplicate's
// key isn't (storedObjectShaped, #2830), as the SHA-256 that binds a
// duplicate's bytes binds no file's.
func cleanedFileKey(m *Manifest, f *FileEntry) bool {
	if !cleanedFileKeyOf(m, f, m.UploadID) {
		return false
	}
	root, key, ok := keyInLayoutOf(m.Prefix, dupRecord{uploadID: m.UploadID, format: m.Version}, f)
	return ok && !storedObjectName(strings.TrimPrefix(key, root))
}

// cleanedFileKeyOf reports whether f, an entry of m, records the key the
// direct uploader before #2052 stored a file of upload id at under m's
// prefix as path.Join cleaned it (cleanedFileKey, for m's own upload ID).
func cleanedFileKeyOf(m *Manifest, f *FileEntry, id string) bool {
	// Before v0.31.0 (format 2.1) the key was "<cleaned>/<path>" (fullKeys).
	c := cleanedPrefix(m.Prefix)
	if c == "" || f.S3Key == "" || !m.IsDirectUpload() || fullKeys(m) || !IsUploadIDSegment(id) {
		return false
	}
	rel, ok := uploaderPath(m.SourcePath, f.Path)
	if !ok {
		return false
	}
	key := strings.TrimLeft(f.S3Key, "/")
	root := c + "/" + uploadsDir + id + "/"
	return key == root+directFilesDir+rel || key == root+rel
}

// ownDuplicateKey reports whether f, an entry of m, is a --enable-dedup
// duplicate that records the key the direct uploader before #2052 stored
// another file of m's own upload at, under m's prefix as path.Join cleaned
// it, with the SHA-256 of its bytes (#2745). A direct upload from v0.31.0 to
// v0.51.1 with --enable-dedup gave each duplicate the key of the file whose
// content it has (Builder.PatchDuplicateLocations), and stored no object of
// its own. cleanedFileKey binds an entry's own path alone, so such a
// duplicate was read there only through the original's entry, which marks
// the key (ObjectKeys): once a later version changed or deleted the
// original, a chain's merged view held the duplicate alone, which was read
// under the prefix as typed, where nothing was stored, and its restore got
// a 404. The key is one a release that wrote m's format stored a file of
// the upload at (duplicateKeyOfFormat), and what binds the bytes there to
// the entry is its SHA-256, which every reader checks, with verification off
// too (FileEntry.dupKey), as for a compacted version's merged file
// (compactedAncestorKey).
func ownDuplicateKey(m *Manifest, f *FileEntry) bool {
	return f.IsDuplicate && recordsSHA256(m, f) && !cleanedFileKey(m, f) && duplicateKeyOfFormat(m, f)
}

// duplicateKeyOfFormat reports whether f, a duplicate of m, records a key in
// the root of m's upload under m's prefix as path.Join cleaned it, by a path
// with no ".", ".." or empty segment, where a direct upload of a release that
// wrote m's format stored a file (#2775 review, round 2). It read one at any
// plain path there, whatever the format, so a manifest planted under x//y
// that claims a real x/y upload's ID named x/y/uploads/<id>/manifest.json.gz
// as a duplicate, which readers then GET, and plain verify HEADs, whether
// the planted SHA-256 is its or not: whether it exists, and its size.
//
// Format 2.2 (#521) was written from v0.31.0 to v0.50.x, and 2.3 (#1504)
// from v0.51.0. A direct upload stored its files under the prefix cleaned
// from v0.31.0 until #2052 (v0.52.0): directly in the upload's root to
// v0.43.x, as <root><path>, and in its files/ directory from v0.44.0, as
// <root>files/<path>. Before v0.31.0 every key was a full key (fullKeys).
// v0.51.0 packs a run given --enable-dedup into chunks (#1461), but its
// resume of a stopped direct run takes the setting from the run's state
// (UploadState.EnableDeduplication), so it may write a 2.3 manifest whose
// duplicates record files/ keys. So a key directly in the root is one of
// format 2.2 alone, and one in files/ of 2.2 or 2.3. A format after 2.3 was
// never written by a release that stored a file there.
//
// Nor is a key shaped like an object an upload stores of its own read there
// (storedObjectShaped), a chunk's, a manifest's or a control object's, in
// the root or in an upload root below it: no file of a direct upload was
// stored at one, as the uploader keyed each file by its path.
func duplicateKeyOfFormat(m *Manifest, f *FileEntry) bool {
	return m.IsDirectUpload() && duplicateKeyIn(m.Prefix, dupRecord{uploadID: m.UploadID, format: m.Version}, f)
}

// dupRecord is the upload and format of the version that recorded an entry
// MergeChain reads as a --enable-dedup duplicate in its upload's root
// (FileEntry.dupOf).
type dupRecord struct {
	uploadID, format string
}

// duplicateKeyIn is duplicateKeyOfFormat of a direct upload's version, of
// upload and format d, recorded under prefix.
func duplicateKeyIn(prefix string, d dupRecord, f *FileEntry) bool {
	root, key, ok := keyInLayoutOf(prefix, d, f)
	return ok && !storedObjectShaped(root, key)
}

// keyInLayoutOf reports whether f records a key in the root of upload
// d.uploadID under prefix as path.Join cleaned it, by a path with no ".",
// ".." or empty segment, where a direct upload of a release that wrote
// format d.format stored a file (duplicateKeyOfFormat): directly in the
// root at format 2.2, in files/ at 2.2 or 2.3. root is that root, and key
// f's key, its leading slashes dropped. A duplicate's key must be one
// (duplicateKeyIn), and a file's own (cleanedFileKey, #2798).
func keyInLayoutOf(prefix string, d dupRecord, f *FileEntry) (root, key string, ok bool) {
	c := cleanedPrefix(prefix)
	if c == "" || f.S3Key == "" || !IsUploadIDSegment(d.uploadID) || !manifestAtLeast(d.format, 2, 2) ||
		manifestAtLeast(d.format, 2, 4) {
		return "", "", false
	}
	root = c + "/" + uploadsDir + d.uploadID + "/"
	key = strings.TrimLeft(f.S3Key, "/")
	rel, in := strings.CutPrefix(key, root)
	if !in || !plainPath(rel) {
		return "", "", false
	}
	return root, key, strings.HasPrefix(rel, directFilesDir) || !manifestAtLeast(d.format, 2, 3)
}

// stateDupKey reports whether f, an entry of m, a view read back from its
// JSON, may be read in its upload's root as a --enable-dedup duplicate, as
// the view's state says (FileEntry.dupKey, UnmarshalViewState): what
// ownDuplicateKey requires of the entry itself (#2775 review, round 4). f
// is a duplicate that records 64 hex digits, and isn't the file at its
// own path's key there (cleaned, the state's cleaned_key), and its key is
// one duplicateKeyIn binds for d, the upload and format of the version
// that recorded it (FileEntry.dupOf, round 5), under the prefix it records:
// a plain path in that upload's root under the prefix as path.Join cleaned
// it, in the layout of that format, not shaped like a stored object there
// (storedObjectShaped). A state that marks any other is refused: it would
// read a chunk, a manifest or a control object, another upload's object,
// or any object unchecked, as the duplicate's.
func stateDupKey(m *Manifest, f *FileEntry, recorded entryPrefix, d dupRecord, cleaned bool) bool {
	prefix := m.Prefix
	if recorded.set {
		prefix = recorded.prefix
	}
	if cleaned || !f.IsDuplicate || len(f.Checksum) != 2*sha256.Size {
		return false
	}
	if _, err := hex.DecodeString(f.Checksum); err != nil {
		return false
	}
	return duplicateKeyIn(prefix, d, f)
}

// storedObjectShaped reports whether key, in root, an upload's root, is at
// the name of an object an upload stores of its own rather than a file's
// (storedObjectName), directly in root or in an upload root below it
// (InUploadRootBelow), as an upload stored at a prefix inside files/ keeps
// them.
//
// #2775 review, round 5 (#2830): by the names an upload stores, not the
// wider rule ownObjectShaped keeps for delete, prune and verify, any name
// in the root that starts "manifest." and any key under a shard-…
// directory. By that rule, a file of the source's a direct upload from
// v0.31.0 to v0.43.x stored directly in its root, manifest.yaml or
// shard-notes, had its duplicate read under the prefix as typed, where
// nothing is stored: every reader got a 404. A duplicate's bytes are
// checked against its SHA-256 wherever it is read (digestMismatch), so a
// planted manifest naming an object an upload stores as a duplicate, which
// these names refuse, reads nothing unchecked either way.
func storedObjectShaped(root, key string) bool {
	for _, r := range append([]string{root}, UploadRootsOf(key)...) {
		rel, ok := strings.CutPrefix(key, r)
		if !ok || len(r) < len(root) {
			continue
		}
		if storedObjectName(rel) {
			return true
		}
	}
	return false
}

// storedObjectName reports whether rel, a key relative to an upload's root,
// is the name of an object an upload stores there of its own: directly in
// the root, a manifest object (IsManifestObjectName: the final manifests,
// the partial ones and a compaction's backup) or a partial manifest
// ("manifest.partial…", as `budget reconcile` takes a control object); in
// a shard directory, shard-<n>/, a chunk, chunk-<m>.tar or chunk-<m>.tar.…,
// or a balance's, chunk-rebalance-<m>.tar…, with n and m decimal (#2830).
func storedObjectName(rel string) bool {
	shard, name, nested := strings.Cut(rel, "/")
	if !nested {
		return IsManifestObjectName(rel) || strings.HasPrefix(rel, "manifest.partial")
	}
	n, ok := strings.CutPrefix(shard, "shard-")
	if !ok || !isDecimal(n) || strings.Contains(name, "/") {
		return false
	}
	m, ok := strings.CutPrefix(name, "chunk-")
	if !ok {
		return false
	}
	digits, ext, ok := strings.Cut(strings.TrimPrefix(m, "rebalance-"), ".")
	return ok && isDecimal(digits) && (ext == "tar" || strings.HasPrefix(ext, "tar."))
}

// sharedDuplicateKeys returns the keys m's --enable-dedup duplicates are
// read by in their upload's root (FileEntry.dupKey, ownDuplicateKey) that
// another entry records too with no binding of its own, or a chunk: an
// entry that isn't such a duplicate, a merged file (FileEntry.ancestorKey)
// or the file at its own path's key there (cleanedFileKey), a duplicate
// with no SHA-256 among them (#2775 review).
//
// ObjectKeys resolves a key, not an entry, as for sharedAncestorKeys: once
// a duplicate's key was read in its upload's root, every entry that records
// it was, and digestMismatch checks only a bound one with --no-verify. So a
// duplicate with no SHA-256 beside one with it read the original's object
// unchecked once a later version changed the original, and a manifest
// planted under the prefix as typed with a duplicate given any 64 hex
// digits beside one with none read any plain key in that root, a chunk's or
// manifest's of a root of the v0.31.0 to v0.43.x layout too. A shared key
// is read as typed for each of them, where nothing was stored. A real
// upload of those releases recorded each duplicate's SHA-256 (the dedup
// index's hash), and each file at a key of its own.
func sharedDuplicateKeys(m *Manifest) map[string]bool {
	var dups map[string]bool
	for i := range m.Files {
		if f := &m.Files[i]; f.S3Key != "" && (f.dupKey || ownDuplicateKey(m, f)) {
			if dups == nil {
				dups = map[string]bool{}
			}
			dups[f.S3Key] = true
		}
	}
	if dups == nil {
		return nil
	}
	shared := map[string]bool{}
	for i := range m.Files {
		f := &m.Files[i]
		bound := f.dupKey || ownDuplicateKey(m, f) || f.ancestorKey || f.cleanedKey || cleanedFileKey(m, f)
		if dups[f.S3Key] && !bound {
			shared[f.S3Key] = true
		}
	}
	for i := range m.Chunks {
		if dups[m.Chunks[i].S3Key] {
			shared[m.Chunks[i].S3Key] = true
		}
	}
	return shared
}

// compactedAncestorKey returns the upload ID of the root f's key is in, and
// ok, when f, an entry of m, records the key the direct uploader before
// #2052 stored a file of another upload at, under m's prefix as path.Join
// cleaned it (mergedFileKeyOf), with the SHA-256 of its bytes
// (recordsSHA256), and m is a version a dataset prune compacted: a full
// version of a dataset whose root is another upload, with no parent (#2689).
// A prune before v0.52.0 merged the entries of the versions it removed into
// the version it compacted, keys and all, and removed their manifests, so
// only the compacted version names their files: the root's, and those of
// each version between the root and it.
//
// #2689 review round 4: it took only the root's, m.DatasetID, so a prune that
// kept the newest of three syncs left the second's files read under the
// prefix as typed, where nothing was stored. It takes any upload ID's root
// in the cleaned prefix's uploads/ tree now, which is no wider: a manifest
// planted under the prefix as typed can name any root there as its
// dataset's anyway. m's own root is cleanedFileKey's, read under #2088
// review H1's binding.
//
// #2689 review round 5: what binds such a file to m is the SHA-256 m records
// for it, which every reader checks the bytes it reads there against, with
// verification off too (markCompactedAncestors). One with none is read
// under the prefix as typed, as every other key of m is.
func compactedAncestorKey(m *Manifest, f *FileEntry) (id string, ok bool) {
	if m.PreviousManifestID != "" || !recordsSHA256(m, f) {
		return "", false
	}
	return mergedUploadKey(m, f)
}

// recordsSHA256 reports whether f, an entry of m, records the SHA-256 of
// its file's bytes: m records the sha256 algorithm, and f a checksum of 64
// hex digits.
func recordsSHA256(m *Manifest, f *FileEntry) bool {
	if m.ChecksumAlgorithm != ChecksumAlgorithmSHA256 || len(f.Checksum) != 2*sha256.Size {
		return false
	}
	_, err := hex.DecodeString(f.Checksum)
	return err == nil
}

// mergedUploadKey is compactedAncestorKey of m whatever parent and checksum
// it records: of m as a compaction of it is written, with no parent
// (UnrecordableCleanedKeys).
func mergedUploadKey(m *Manifest, f *FileEntry) (id string, ok bool) {
	c := cleanedPrefix(m.Prefix)
	if c == "" || m.DatasetID == m.UploadID || !IsUploadIDSegment(m.DatasetID) || !IsUploadIDSegment(m.UploadID) {
		return "", false
	}
	rest, found := strings.CutPrefix(strings.TrimLeft(f.S3Key, "/"), c+"/"+uploadsDir)
	if !found {
		return "", false
	}
	id, _, _ = strings.Cut(rest, "/")
	if id == m.UploadID || !mergedFileKeyOf(m, f, id) {
		return "", false
	}
	return id, true
}

// mergedFileKeyOf reports whether f, an entry of m, records a key the
// direct uploader before #2052 stored a file of upload id at, under m's
// prefix as path.Join cleaned it: one in that upload's files/ directory
// there, by a path with no ".", ".." or empty segment, or as cleanedFileKeyOf
// has it. For a --enable-dedup duplicate, a key directly in the upload's root
// by such a path is one too, as v0.31.0 to v0.43.x keyed a file, with no
// files/.
//
// #2689 review round 5, 3: it was cleanedFileKeyOf alone, which takes the
// path the file's key ends in from m's source root. A prune merges versions
// whatever source each was synced from, so the file of one synced from
// another path, /data/src/sub/a.txt from /data/src into a version synced
// from /mnt/src, wasn't recognised, and was read under the prefix as typed,
// where nothing was stored. The files/ directory holds an upload's files
// alone, and the checksum binds the bytes (compactedAncestorKey).
//
// #2689 review round 7: the key's path also had to end in the base name of
// f's path, so an entry that names another file's object wasn't recognised,
// and was read under the prefix as typed. A direct upload from v0.31.0 to
// v0.50.x with --enable-dedup records each duplicate with the key of the
// file whose content it has (Builder.PatchDuplicateLocations), and stores no
// object of its own. v0.51.0 stopped that: --enable-dedup packs an upload
// into chunks (#1461). The SHA-256 binds the bytes, whichever file's object
// holds them. In a root of v0.31.0 to v0.43.x, which holds the upload's
// chunks and manifests beside its files, only a duplicate is read by a key
// that isn't its own path's (cleanedFileKeyOf).
func mergedFileKeyOf(m *Manifest, f *FileEntry, id string) bool {
	if cleanedFileKeyOf(m, f, id) {
		return true
	}
	c := cleanedPrefix(m.Prefix)
	if c == "" || f.S3Key == "" || !m.IsDirectUpload() || fullKeys(m) || !IsUploadIDSegment(id) {
		return false
	}
	root := c + "/" + uploadsDir + id + "/"
	key := strings.TrimLeft(f.S3Key, "/")
	if rel, ok := strings.CutPrefix(key, root+directFilesDir); ok {
		return plainPath(rel)
	}
	rel, ok := strings.CutPrefix(key, root)
	return ok && f.IsDuplicate && plainPath(rel)
}

// markCompactedAncestors marks each entry of m that records the file of an
// upload a prune merged into it, its dataset's root or a version between,
// where a direct upload before #2052 stored it (compactedAncestorKey), so it
// is read there (ObjectKeys), unless an upload's manifest is stored under
// the prefix as path.Join cleaned m's, or under it with a leading slash,
// where a release before v0.44.0 stored a dataset at it
// (cleanedPrefixHoldsUpload, #2689 review round 3). #2088 review H1 reads
// such a key only for m's own upload ID: a manifest's upload ID and dataset
// ID aren't bound to where it is read from, and the cleaned prefix's
// uploads/ tree is that of the dataset stored there, whose compacted version
// names the files of the versions it merged, in roots that hold no manifest
// any more. A manifest planted under the prefix as typed could claim any of
// them as its own dataset's. A real dataset under x//y stored before v0.52.0
// has only files under x/y.
//
// A LIST that fails leaves them unmarked, so they are read under the prefix
// as typed, as every other key of m is, and its error (compactedRootError)
// goes with the key each resolves to there, which ObjectKeys.CompactedRootErr
// returns: restore, browse, verify, download, restore jobs download and
// shell refuse such a file with it before they read anything, naming the
// listing and the permission, where they got a 404 in place of S3's refusal
// (#2689 review, 2). #2689 review round 2: such a LIST marked them, so a
// reader that didn't ask CompactedRootErr read them where their upload
// stored them with (b) never checked: download, restore jobs download and shell
// read another dataset's file for a manifest planted under the prefix as
// typed. Unmarked, no reader reaches that key, whether it asks or not.
//
// #2689 review round 5: the listing can't tell every such dataset. One
// synced before v0.52.0 to x/./y, or x///y, keeps its manifests under that
// spelling, which path.Join cleans to x/y too, and there is no end of those;
// an upload stored at x/y that hasn't saved its first manifest (#1691) has
// none. A manifest planted under x//y could claim either's files. So what
// binds a marked file to m is what is read, not what is listed: only an
// entry that records the file's SHA-256 is marked (compactedAncestorKey),
// and every reader checks the bytes it reads there against it, with
// verification off too: restore, browse, download, restore jobs download
// and shell's get, cat and head (SelectiveExtractor.digestMismatch), and
// verify --deep (DeepVerifier.VerifyFiles), which reads them through the
// chain's merged view as restore does. verify without --deep reads no data,
// as for any upload, and says how many there are (MergedFileCount, #2689
// review round 6). A planter who
// can't read the file can't record its SHA-256, which no ETag gives; one
// who can could copy its bytes under x//y anyway. The listing stays, as a
// first filter that reads nothing of a dataset it finds.
//
// #2689 review round 9, 2: m read from readPrefix, another prefix than it
// records (once each is cleaned, cleanedPath: review round 10, 3), is a copy, and ObjectKeys.Key reads every key of it under
// readPrefix as typed, a marked file's with them: x/y/uploads/<id>/… of a
// version recording x//y at z//w/uploads/<id>/…, the prefix the copy is
// read from, as every other file of it. No uploads/ tree of the prefix it
// records, cleaned, is read, so none is listed: the listing refused a
// role allowed s3:ListBucket on the prefix it reads alone, with "Allow
// s3:ListBucket … x/y/uploads/", files it reads under that prefix. The
// SHA-256 binds them as before.
//
// #2689 review round 10, 2: a file the listing leaves unmarked, as an
// upload's manifest is stored under the cleaned prefix, is refused with why
// (compactedRootHeldError), naming that manifest, as one is when the
// listing fails: it was left unmarked without a word, and read under the
// prefix as typed, where nothing was stored, so restore failed with a bare
// 404.
//
// #2689 review round 12: m read from the prefix it records as path.Join
// cleaned it, x/y, NormalizePrefix(readPrefix) == cleanedPrefix(m.Prefix),
// a copy of the dataset at x//y to x/y, reads the marked files at their
// keys under x/y, where the copy stores them, and nothing is listed for
// them, as for a read from another prefix. Since review round 10, 3, that
// read was listed: it found the copy's own manifests, the version read's
// or a newer version's of it, or failed for a role allowed s3:ListBucket on
// x/y/ alone, without /x/y/uploads/, and refused every marked file, which
// v0.54.0 read there. The SHA-256 the version records binds what is read
// there: bytes that match it are the file's, whoever stored them. A read
// from x//y, x/./y or any other prefix that cleans to x/y is still listed.
func markCompactedAncestors(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, readPrefix string, m *Manifest) {
	var marked []*FileEntry
	for i := range m.Files {
		if id, ok := compactedAncestorKey(m, &m.Files[i]); ok {
			m.Files[i].ancestorOf = ancestorRoot{version: m.UploadID, root: id}
			marked = append(marked, &m.Files[i])
		}
	}
	judgeAncestors(ctx, c, bucket, readPrefix, m.Prefix, marked, cachedPrefixHoldsUpload)
}

// ancestorRoot is what an entry markCompactedAncestors judges is a file of:
// the compacted version that names it, and the upload, a prune merged into
// that version, whose root it is in (FileEntry.ancestorOf).
type ancestorRoot struct {
	version, root string
}

// judgeAncestors sets on each of files, the files of uploads a prune merged
// into a compacted version that records prefix (FileEntry.ancestorOf), the
// verdict of a read from readPrefix in bucket with c (markCompactedAncestors):
// read where its upload stored it (ancestorKey), or under the prefix as
// typed and refused with why (ancestorErr). holds is how it finds whether a
// dataset is stored at the prefix as path.Join cleaned it: a read from S3
// takes the verdict the process reached (cachedPrefixHoldsUpload), and
// MarkCachedView lists afresh (freshPrefixHoldsUpload).
func judgeAncestors(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, readPrefix, prefix string, files []*FileEntry,
	holds func(context.Context, s3.ListObjectsV2APIClient, string, string) (string, error)) {
	if len(files) == 0 {
		return
	}
	// A read from another prefix. #2689 review round 10, 3: as path.Join
	// cleans each. One from x/./y, for a version recording x//y, reads the
	// marked files in the tree the listing checks, so it is listed:
	// compared as typed, it was taken for another prefix. Review round 12:
	// one from x/y itself, or /x/y/, which reads them where a copy of the
	// dataset to x/y stores them, isn't.
	cleaned := cleanedPrefix(prefix)
	if cleanedPath(readPrefix) != cleanedPath(prefix) || NormalizePrefix(readPrefix) == cleaned {
		for _, f := range files {
			f.ancestorKey, f.ancestorErr = true, nil
		}
		return
	}
	held, err := holds(ctx, c, bucket, cleaned)
	for _, f := range files {
		f.ancestorKey, f.ancestorErr = false, nil
		switch {
		case err != nil:
			f.ancestorErr = &compactedRootError{bucket: bucket, cleaned: cleaned, version: f.ancestorOf.version,
				root: f.ancestorOf.root, err: err}
		case held != "":
			f.ancestorErr = &compactedRootHeldError{bucket: bucket, cleaned: cleaned, version: f.ancestorOf.version,
				root: f.ancestorOf.root, manifest: held}
		default:
			f.ancestorKey = true
		}
	}
}

// MarkCachedView judges again each file of m, a view of a chain read back
// from its JSON and its state (UnmarshalViewState), as a manifest cache
// reads one, that is a file of an upload a prune before v0.52.0 merged into
// the version it compacted, as a read of that version from readPrefix in
// bucket with c judges it (markCompactedAncestors, #2689): read where its
// upload stored it, or under the prefix as typed and refused with why. The
// state keeps which files are such files, and never the verdict, which is
// one listing's (the #2704 review, 1 and 2): a listing that failed once
// would refuse the file for good, a dataset stored at the cleaned prefix
// since would never be seen, and the reason would come back as text, which
// errors.As doesn't match. Each is judged by the prefix its own version
// records. A nil c lists nothing, and leaves them read under the prefix as
// typed, as a read with none does.
//
// The #2704 review, round 2, 1: it lists afresh on each call, and its verdict
// replaces the one the process keeps (freshPrefixHoldsUpload). It took the
// process's (cachedPrefixHoldsUpload), which a ghostship agent keeps for as
// long as it runs, so every cycle read the files where their upload stored
// them, by the listing of its first, after a dataset was stored at the
// cleaned prefix. A cycle reads one view back, and lists for it once.
func MarkCachedView(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, readPrefix string, m *Manifest) {
	if m == nil || c == nil {
		return
	}
	byPrefix := map[string][]*FileEntry{}
	var prefixes []string
	for i := range m.Files {
		f := &m.Files[i]
		if f.ancestorOf.root == "" {
			continue
		}
		p := m.Prefix
		if f.recordedIn.set {
			p = f.recordedIn.prefix
		}
		if _, seen := byPrefix[p]; !seen {
			prefixes = append(prefixes, p)
		}
		byPrefix[p] = append(byPrefix[p], f)
	}
	for _, p := range prefixes {
		judgeAncestors(ctx, c, bucket, readPrefix, p, byPrefix[p], freshPrefixHoldsUpload)
	}
}

// sharedAncestorKeys returns the keys of m's files a prune before v0.52.0
// merged into it from other uploads (FileEntry.ancestorKey) that an entry
// with no such binding records too: a file, of m's own version or of
// another of its chain, read as typed, or a chunk (#2689 review round 8).
//
// ObjectKeys resolves a key, not an entry: once a merged file's key is
// read where its upload stored it, every entry that records that key is.
// So a manifest planted with a merged entry, given any 64 hex digits for a
// checksum, beside an entry with no checksum and the same key had restore
// of the second read the other dataset's object unchecked, which
// digestMismatch checks only for a merged file or one with a checksum. A
// shared key is read as typed for each of them, where nothing was stored.
// A real version records each of its files at a key of its own
// (DirectUploaderStage.claimKey, #1335), and a --enable-dedup duplicate is
// a merged file itself (mergedFileKeyOf).
func sharedAncestorKeys(m *Manifest) map[string]bool {
	var merged map[string]bool
	for i := range m.Files {
		if f := &m.Files[i]; f.ancestorKey && f.S3Key != "" {
			if merged == nil {
				merged = map[string]bool{}
			}
			merged[f.S3Key] = true
		}
	}
	if merged == nil {
		return nil
	}
	shared := map[string]bool{}
	for i := range m.Files {
		f := &m.Files[i]
		// #2745: a duplicate read by its upload's key is checked too.
		if merged[f.S3Key] && !f.ancestorKey && !f.cleanedKey && !cleanedFileKey(m, f) && !f.dupKey && !ownDuplicateKey(m, f) {
			shared[f.S3Key] = true
		}
	}
	for i := range m.Chunks {
		if merged[m.Chunks[i].S3Key] {
			shared[m.Chunks[i].S3Key] = true
		}
	}
	return shared
}

// directMismatch is why the restore of entry, a direct object whose bytes
// don't match the SHA-256 it records, fails. For a file of an upload a prune
// before v0.52.0 merged into the version (FileEntry.ancestorKey), it names
// where it was read, and what a mismatch there means (#2689 review round 5).
func (se *SelectiveExtractor) directMismatch(entry *FileEntry) error {
	if !entry.ancestorKey {
		return fmt.Errorf("checksum mismatch for %s: stored object does not match manifest", entry.Path)
	}
	return fmt.Errorf("checksum mismatch for %s: s3://%s/%s, where a direct upload before v0.52.0 stored a file of "+
		"another upload that a prune before v0.52.0 merged into this version, doesn't match the SHA-256 the version "+
		"records for it, so it isn't this dataset's file, or it changed. This check is made with --no-verify too (#2689)",
		entry.Path, se.objectBucket(), strings.TrimLeft(entry.S3Key, "/"))
}

// MergedFileCount returns how many files of m, a version or a chain's
// merged view (MergeChain), a prune before v0.52.0 merged into it from
// another upload, and are read where a direct upload before v0.52.0 stored
// them (FileEntry.ancestorKey). Only their SHA-256 binds them to the
// dataset, which every reader checks them against (markCompactedAncestors),
// and verify --deep checks them with the rest of the data (VerifyFiles).
// verify without --deep reads no data, and gives this count (#2689 review
// round 6).
func MergedFileCount(m *Manifest) int {
	n, shared := 0, sharedAncestorKeys(m)
	for i := range m.Files {
		if f := &m.Files[i]; f.ancestorKey && !shared[f.S3Key] {
			n++
		}
	}
	return n
}

// compactedRootError is why a read can't tell whether the files of an
// upload a prune merged into a compacted version, root, where a direct
// upload before #2052 stored them, are its dataset's
// (markCompactedAncestors): the listing of the uploads/ trees of the prefix
// as path.Join cleaned it failed.
type compactedRootError struct {
	bucket, cleaned string
	version, root   string
	err             error
}

func (e *compactedRootError) Error() string {
	trees := compactedRootTrees(e.cleaned)
	last := len(trees) - 1
	return fmt.Sprintf("can't read the files of upload %s that version %s names, under s3://%s/%s%s/, where a "+
		"direct upload before v0.52.0 stored them and a prune before v0.52.0 merged them into that version: they "+
		"are read there only when no dataset is stored at %s, nor at /%s, where a release before v0.44.0 stored one "+
		"for s3://%s//%s, and listing there failed: %v. Allow s3:ListBucket on s3://%s for the prefixes %s and %s (#2689)",
		e.root, e.version, e.bucket, trees[0], e.root, e.cleaned, e.cleaned, e.bucket, e.cleaned, e.err, e.bucket,
		strings.Join(trees[:last], ", "), trees[last])
}

func (e *compactedRootError) Unwrap() error { return e.err }

// compactedRootHeldError is why a read doesn't read the files of an upload
// a prune merged into a compacted version, root, where a direct upload
// before #2052 stored them, under the prefix as path.Join cleaned it: an
// upload's manifest is stored at manifest, in one of the uploads/ trees
// compactedRootTrees lists, so a dataset is stored there that may own them
// (markCompactedAncestors, #2689 review round 10, 2).
type compactedRootHeldError struct {
	bucket, cleaned         string
	version, root, manifest string
}

func (e *compactedRootHeldError) Error() string {
	files := UploadsPrefix(e.cleaned) + e.root + "/"
	return fmt.Sprintf("can't read the files of upload %s that version %s names, under s3://%s/%s, where a direct "+
		"upload before v0.52.0 stored them and a prune before v0.52.0 merged them into that version: an upload's "+
		"manifest is stored at s3://%s/%s, so a dataset stored at the prefix %s may own them, and they are read "+
		"there only when none is. Restore the version's other files by path; these are under s3://%s/%s, and the "+
		"version records the SHA-256 of each (#2689)",
		e.root, e.version, e.bucket, files, e.bucket, e.manifest, e.cleaned, e.bucket, files)
}

// CompactedRootErr returns the error a restore of targets is refused with,
// before it reads or requests anything, when one of the files it restores is
// a file of an upload a prune merged into a compacted version whose read
// couldn't tell whether it is the dataset's (ObjectKeys.CompactedRootErr,
// #2689 review, 2), and nil otherwise.
func (se *SelectiveExtractor) CompactedRootErr(targets []string) error {
	keys := se.objectKeys()
	for _, key := range se.ChunkKeysForPaths(targets) {
		if err := keys.CompactedRootErr(key); err != nil {
			return err
		}
	}
	return nil
}

// CompactedRootRefused returns each of targets, resolved as BatchRestore
// resolves them, that is a file of an upload a prune merged into a
// compacted version whose read couldn't tell it is the dataset's
// (CompactedRootErr), with why, which names its path. BatchRestore fails
// each before it fetches anything for it, and restores the others (#2689
// review round 12, 2).
func (se *SelectiveExtractor) CompactedRootRefused(targets []string) []RefusedTarget {
	keys := se.objectKeys()
	if len(keys.unchecked) == 0 {
		return nil
	}
	var refused []RefusedTarget
	for _, target := range targets {
		e := se.resolveEntry(target)
		if e == nil {
			continue
		}
		if err := keys.CompactedRootErr(se.resolveKey(e.S3Key)); err != nil {
			refused = append(refused, RefusedTarget{Target: target, Path: e.Path, Err: fmt.Errorf("%s: %w", e.Path, err)})
		}
	}
	return refused
}

// cleanedPrefixHoldsUpload returns the key of an upload's manifest, final or
// partial, plaintext or encrypted, stored in an upload root directly under
// one of the uploads/ trees of the datasets stored at prefix
// (compactedRootTrees), the first it finds, and "" for none: whether a
// dataset is stored at prefix whose manifests can name a key in prefix's
// uploads/ tree (#2689). #2689 review round 10, 2: the key, so a read it
// stops can name it.
//
// #2689 review, 1: it lists each tree once, not each root in it
// (uploadsTreeHoldsManifest). It listed every root, one LIST each, on every
// read of such a version: some 5,000 for a dataset of 5,000 versions.
func cleanedPrefixHoldsUpload(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string) (string, error) {
	for _, base := range compactedRootTrees(prefix) {
		held, err := uploadsTreeHoldsManifest(ctx, c, bucket, base)
		if err != nil || held != "" {
			return held, err
		}
	}
	return "", nil
}

// heldVerdicts holds the verdicts of cleanedPrefixHoldsUpload this process
// reached, per S3 client, bucket and prefix (cachedPrefixHoldsUpload).
var heldVerdicts struct {
	sync.Mutex
	of map[heldVerdictKey]string
}

// heldVerdictKey is what a verdict of heldVerdicts is of. The client is held
// weakly, so a verdict keeps no client alive, and one reached with a client
// since collected is never another client's.
type heldVerdictKey struct {
	client         weak.Pointer[s3.Client]
	bucket, prefix string
}

// maxHeldVerdicts bounds heldVerdicts: when it is full, it starts again.
const maxHeldVerdicts = 1024

// cachedPrefixHoldsUpload is cleanedPrefixHoldsUpload, reached once in the
// process for each S3 client c, bucket and prefix (#2689 review round 9).
// markMoved marks every manifest read from S3 (markCompactedAncestors), so
// every read of a compacted version listed the uploads/ trees again: each
// version of a chain, each re-read, and shell's on each command, with read-
// only commands paying for it too. A verdict reached is kept for the
// process; an error isn't, so the next read lists again.
//
// A dataset stored at prefix after the verdict that none is changes nothing
// a reader could be led to read: the files it marks are bound by the
// SHA-256 their version records, which every reader checks
// (markCompactedAncestors). A client that isn't an *s3.Client, a test's,
// lists each time. MarkCachedView doesn't take the verdict: it lists, and
// its verdict replaces it (freshPrefixHoldsUpload).
func cachedPrefixHoldsUpload(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string) (string, error) {
	client, ok := c.(*s3.Client)
	if !ok || client == nil {
		return cleanedPrefixHoldsUpload(ctx, c, bucket, prefix)
	}
	key := heldVerdictKey{client: weak.Make(client), bucket: bucket, prefix: prefix}
	heldVerdicts.Lock()
	held, seen := heldVerdicts.of[key]
	heldVerdicts.Unlock()
	if seen {
		return held, nil
	}
	held, err := cleanedPrefixHoldsUpload(ctx, c, bucket, prefix)
	if err != nil {
		return held, err
	}
	keepHeldVerdict(key, held)
	return held, nil
}

// freshPrefixHoldsUpload is cleanedPrefixHoldsUpload, listed now, whatever
// verdict the process reached before: the verdict it reaches replaces that
// one (cachedPrefixHoldsUpload), so a read from S3 after it agrees with it,
// and an error drops it, so the next read lists again. MarkCachedView judges
// a view read back by it (the #2704 review, round 2, 1).
func freshPrefixHoldsUpload(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, prefix string) (string, error) {
	held, err := cleanedPrefixHoldsUpload(ctx, c, bucket, prefix)
	client, ok := c.(*s3.Client)
	if !ok || client == nil {
		return held, err
	}
	key := heldVerdictKey{client: weak.Make(client), bucket: bucket, prefix: prefix}
	if err != nil {
		heldVerdicts.Lock()
		delete(heldVerdicts.of, key)
		heldVerdicts.Unlock()
		return held, err
	}
	keepHeldVerdict(key, held)
	return held, nil
}

// keepHeldVerdict keeps held as the verdict of key in heldVerdicts.
func keepHeldVerdict(key heldVerdictKey, held string) {
	heldVerdicts.Lock()
	defer heldVerdicts.Unlock()
	if heldVerdicts.of == nil || len(heldVerdicts.of) >= maxHeldVerdicts {
		heldVerdicts.of = map[heldVerdictKey]string{}
	}
	heldVerdicts.of[key] = held
}

// compactedRootTrees returns the uploads/ trees that hold the manifests of
// a dataset whose objects can be in prefix's uploads/ tree, in the order
// cleanedPrefixHoldsUpload lists them: prefix's own, at the current location
// and where a writer before #1012 put it (UploadsPrefixes), then
// "/p/uploads/" and "/p//uploads/" (RootedUploadsPrefixes), where a release
// before v0.44.0 stored the manifests of an upload and a sync to s3://b//p
// and s3://b//p/ (#2132, #2545).
//
// #2689 review round 3: a release since v0.44.0 writes such an upload's new
// objects without the slash, in p/uploads/<id>/: balance keys a chunk with
// ResolveObjectKey, which drops it (pipeline's rebalance, and rootedTwin).
// A balance stores its manifest there too once it is done, but one stopped
// between the two leaves its chunks there with the upload's manifests
// under /p/uploads/ only, where a listing of p's own trees doesn't look: a
// manifest planted under a prefix path.Join cleans to p, x//y for x/y,
// could then claim the upload as its dataset's root and read those chunks.
func compactedRootTrees(prefix string) []string {
	return slices.Concat(UploadsPrefixes(prefix), rootedUploadsPrefixes(prefix))
}

// uploadsTreeHoldsManifest returns the key of an object with a manifest
// object's name (IsManifestObjectName) directly in an upload root under
// base, an uploads/ tree: "<base><id>/manifest.json.gz", as
// StoredUploads.Holding finds one in a root, and "" for none. It lists the
// tree's objects without a delimiter, a page at a time, and stops at the
// first.
//
// A page that ends inside a root goes on from where that root's manifest
// objects would be, or past the root once it has read them
// (nextUploadsTreeStart): so it reads at most a page or two of each root's
// files/, however many it has, and the files of many small roots a page at
// a time. Its LISTs are about the lesser of the tree's objects over 1,000
// and twice its roots: a LIST of the roots with a delimiter, then one of each
// root's manifest names, would be one a root, and more for a tree of small
// roots, with nothing fewer for one of large ones (#2689 review round 9). A page that says more follow but holds no key, or gives no way on,
// is an error, not a tree that holds none, as StoredUploads.Holding has it.
func uploadsTreeHoldsManifest(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, base string) (string, error) {
	in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(base), MaxKeys: aws.Int32(1000)}
	for {
		out, err := s3list.ListObjectsV2(ctx, c, in)
		if err != nil {
			return "", fmt.Errorf("list s3://%s/%s: %w", bucket, base, err)
		}
		last := ""
		for _, o := range out.Contents {
			key := aws.ToString(o.Key)
			if _, name, ok := strings.Cut(strings.TrimPrefix(key, base), "/"); ok && strings.HasPrefix(key, base) &&
				!strings.Contains(name, "/") && IsManifestObjectName(name) {
				return key, nil
			}
			last = max(last, key)
		}
		if more := out.IsTruncated; more != nil && !*more || more == nil && aws.ToString(out.NextContinuationToken) == "" {
			return "", nil
		}
		next := nextUploadsTreeStart(base, last)
		if last == "" || next <= aws.ToString(in.StartAfter) {
			return "", fmt.Errorf("list s3://%s/%s: S3 said more objects follow, but gave none to list on from", bucket, base)
		}
		in.StartAfter = aws.String(next)
	}
}

// nextUploadsTreeStart returns the key a listing of the uploads/ tree base
// goes on after, when its last page ended at last (uploadsTreeHoldsManifest).
// In an upload root, "<base><id>/", the names that sort before "manifest"
// hold no manifest object, and those after every "manifest." one, such as
// shard-…/, none either; every key in the root sorts before "<base><id>0",
// as "/" sorts just before "0". So a page that ends before the root's
// manifest objects goes on just before them, one that ends below a
// directory of the root named "manifest.…" past that directory, and one
// that ends past them past the root. Any other key is gone on from as it is.
func nextUploadsTreeStart(base, last string) string {
	id, name, ok := strings.Cut(strings.TrimPrefix(last, base), "/")
	if !ok || !strings.HasPrefix(last, base) {
		return last
	}
	root := base + id + "/"
	switch dir, _, nested := strings.Cut(name, "/"); {
	case name < manifestName:
		return root + manifestName
	case strings.HasPrefix(name, manifestNamePrefix) && nested:
		return root + dir + "0"
	case strings.HasPrefix(name, manifestNamePrefix) || name < manifestNamePrefix:
		return last
	default:
		return base + id + "0"
	}
}

// manifestName is manifestNamePrefix without its dot: every name in an
// upload root before it sorts before every manifest object's.
const manifestName = "manifest"

// ownObjectShaped reports whether key, a direct file's key in the prefix as
// path.Join cleaned it, c (cleanedFileKey), names an upload's own object in
// the root it is in rather than a file (#2088 review, R2): it has the form
// v0.31.0 to v0.43.x stored a file at, "<c>/uploads/<id>/<path>", with no
// files/ segment, and <path> is a chunk's, under a shard-… directory, as the
// chunked uploaders store them, or a manifest's, a name in the root that
// starts with "manifest.", as every manifest object's does: a wider rule
// than the one StoredUploads.Holding takes one by (IsManifestObjectName,
// #2169), so as to keep more, not less. A file of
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
//
// #2689: a file of an upload a prune before v0.52.0 merged into the version
// it compacted, which that version names (compactedAncestorKey), is read
// through a compaction of the dataset as written, a full version with no
// parent, so it isn't one (mergedUploadKey: m is the chain's merged view,
// which records the parent the compaction drops). #2689 review round 4:
// whichever upload's it is, the root's or a version's between.
//
// #2745: an older version's --enable-dedup duplicate read by the key of
// another file of its upload (FileEntry.dupKey) is one, though a compaction
// would name it as such a merged file: only a listing as the compaction is
// read binds one (markCompactedAncestors), and prune's check of the
// compaction it plans reads the key as typed, where nothing is stored, and
// refused it with a cause that isn't this one (refuseUnstoredKeptObjects).
func UnrecordableCleanedKeys(m *Manifest) []string {
	var paths []string
	for i := range m.Files {
		f := &m.Files[i]
		_, merged := mergedUploadKey(m, f)
		switch {
		case f.cleanedKey && !cleanedFileKey(m, f):
		case f.ancestorKey && !merged:
		case f.dupKey && !ownDuplicateKey(m, f):
		default:
			continue
		}
		paths = append(paths, f.Path)
	}
	return paths
}
