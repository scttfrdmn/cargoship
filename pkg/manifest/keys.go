package manifest

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/s3list"
)

// Encrypted final-manifest object names (--encrypt-manifest, #163).
const (
	EncryptedManifestFileName   = "manifest.encrypted.json"
	EncryptedManifestFileNameGZ = "manifest.encrypted.json.gz"
)

// NormalizePrefix returns prefix without leading or trailing slashes, the one
// form every upload key is built from (#1012). S3 treats "p//uploads" and
// "p/uploads" as different keys, so building keys from the prefix as typed put
// a bucket-root manifest at "/uploads/…" and a "p/" manifest at "p//uploads/…",
// where no lister looked.
func NormalizePrefix(prefix string) string {
	return strings.Trim(prefix, "/")
}

// UploadsPrefix returns the key prefix every upload under prefix lives in:
// "<prefix>/uploads/", or "uploads/" at a bucket root.
func UploadsPrefix(prefix string) string {
	if p := NormalizePrefix(prefix); p != "" {
		return p + "/uploads/"
	}
	return "uploads/"
}

// UploadKey returns the key of object name in upload uploadID under prefix.
func UploadKey(prefix, uploadID, name string) string {
	return UploadsPrefix(prefix) + uploadID + "/" + name
}

// legacyUploadsPrefix is where a writer before #1012 put an upload's manifests:
// "%s/uploads/" filled with the prefix as given. That is "/uploads/" at a bucket
// root and "<p>//uploads/" for a prefix typed with a trailing slash.
func legacyUploadsPrefix(prefix string) string {
	if p := NormalizePrefix(prefix); p != "" {
		return p + "//uploads/"
	}
	return "/uploads/"
}

// UploadsPrefixes returns the uploads prefix for prefix followed by its legacy
// form (see NormalizePrefix). Listers walk both so archives written before
// #1012 stay visible.
func UploadsPrefixes(prefix string) []string {
	return []string{UploadsPrefix(prefix), legacyUploadsPrefix(prefix)}
}

// rootedUploadsPrefix is where a release before v0.44.0 stored the uploads of
// s3://b//p: "/p/uploads/" (#2132). It kept the slash after the bucket, so it
// recorded the prefix "/p" (IsRootedPrefix) and built every key of the
// upload from it, its manifests, chunks and direct files alike. It is "" at a
// bucket root, which no release stored that way: it trimmed the one slash
// "s3://b//" leaves.
//
// No lister walks it, as they walk UploadsPrefixes: a read of one upload by
// its URL looks there last (DownloadOptions.RootedLocation). Such a release's
// sync stored the uploads of s3://b//p/ apart from it
// (rootedSlashUploadsPrefix, #2545).
func rootedUploadsPrefix(prefix string) string {
	if p := NormalizePrefix(prefix); p != "" {
		return "/" + p + "/uploads/"
	}
	return ""
}

// rootedSlashUploadsPrefix is where a sync before v0.44.0 stored the uploads
// of s3://b//p/, typed with the trailing slash: "/p//uploads/" (#2545).
// upload trimmed that slash, and sync didn't, so sync recorded the prefix
// "/p/" (IsRootedPrefix) and built every key of the upload from it, as
// "%s/uploads/%s" builds "/p//uploads/<id>/". It is "" at a bucket root.
func rootedSlashUploadsPrefix(prefix string) string {
	if p := NormalizePrefix(prefix); p != "" {
		return "/" + p + "//uploads/"
	}
	return ""
}

// rootedUploadsPrefixes returns where a release before v0.44.0 stored the
// uploads of s3://b//p, p being prefix however it is spelled:
// rootedUploadsPrefix, "/p/uploads/", then rootedSlashUploadsPrefix,
// "/p//uploads/", where its sync stored those of s3://b//p/ (#2545). It is
// nil at a bucket root.
func rootedUploadsPrefixes(prefix string) []string {
	if NormalizePrefix(prefix) == "" {
		return nil
	}
	return []string{rootedUploadsPrefix(prefix), rootedSlashUploadsPrefix(prefix)}
}

// RootedUploadsPrefixes is rootedUploadsPrefixes, for a reader outside the
// package: "/p/uploads/" and "/p//uploads/", nil at a bucket root. delete
// lists both for the versions stored there that may build on the one it
// deletes (#2141, #2545).
func RootedUploadsPrefixes(prefix string) []string {
	return rootedUploadsPrefixes(prefix)
}

// rootedUploadsPrefixOf returns the uploads prefix a release before v0.44.0
// stored an upload under for recorded, the rooted prefix its manifest
// records (IsRootedPrefix): recorded and "/uploads/", as it built the key,
// so "/p/uploads/" for "/p" and "/p//uploads/" for "/p/" (#2545). It is ""
// for any other prefix.
func rootedUploadsPrefixOf(recorded string) string {
	if !IsRootedPrefix(recorded) {
		return ""
	}
	return recorded + "/" + uploadsDir
}

// RootedPrefixStoredUnder returns the prefix a manifest that a release
// before v0.44.0 stored under base, one of RootedUploadsPrefixes, records:
// "/p" under "/p/uploads/", and "/p/" under "/p//uploads/" (#2545).
func RootedPrefixStoredUnder(base string) string {
	return strings.TrimSuffix(base, "/"+uploadsDir)
}

// rootedCleanedPrefix is where a release before v0.44.0 stored the files of a
// direct upload to s3://b//p when path.Join cleans p (#2143): "/" and the
// prefix as cleanedPrefix cleans it, "/x/y" for "/x//y". That release built
// a direct file's key with path.Join, which kept the leading slash and
// collapsed the rest, so it stored the files at "/x/y/uploads/<id>/<path>",
// apart from the manifest at "/x//y/uploads/<id>/". It is "" for a prefix
// path.Join leaves as it is, or cleans to the bucket root.
func rootedCleanedPrefix(prefix string) string {
	if c := cleanedPrefix(prefix); c != "" {
		return "/" + c
	}
	return ""
}

// RootedCleanedRoot returns the root a release before v0.44.0 stored the
// files of direct upload uploadID in, for a manifest that records the prefix
// "/p" (IsRootedPrefix), when path.Join changes p (#2143). That release keyed
// each file path.Join(prefix, "uploads", id, path), so this is that join of
// the root: /x/y/uploads/<id>/ for "/x//y", /y/uploads/<id>/ for "/x/../y",
// and /uploads/<id>/ for "/x/..", which it joined to the bucket root. It is
// "" for any other prefix, and for an upload ID that isn't one key segment.
//
// HeldRootedAt lists it (rootedRoots), so delete, dataset prune and the
// commands that build on a version refuse such an upload while it holds
// objects. The readers read a file there only when path.Join cleans p to
// another prefix (rootedCleanedPrefix): /uploads/<id>/ is the bucket root's
// root before #1012 too, and nothing tells such a file from a bucket-root
// upload's (cleanedPrefix), so a read of one under "/x/.." still fails.
func RootedCleanedRoot(prefix, uploadID string) string {
	if !IsRootedPrefix(prefix) || !IsUploadIDSegment(uploadID) {
		return ""
	}
	if root := path.Join(prefix, uploadsDir, uploadID) + "/"; root != rootedUploadsPrefixOf(prefix)+uploadID+"/" {
		return root
	}
	return ""
}

// rootedRoots returns the roots a release before v0.44.0 stored objects of
// upload m in, for a manifest that records the prefix "/p"
// (IsRootedPrefix): /p/uploads/<id>/ (rootedUploadsPrefixOf), then, when
// path.Join changes p, the root it stored a direct upload's files in under
// the prefix it joined, /x/y/uploads/<id>/ for "/x//y" and /uploads/<id>/
// for "/x/.." (RootedCleanedRoot, #2143). For one that records "/p/", as
// such a release's sync recorded for s3://b//p/, the first is
// /p//uploads/<id>/ (#2545).
func rootedRoots(m *Manifest) []string {
	roots := []string{rootedUploadsPrefixOf(m.Prefix) + m.UploadID + "/"}
	if r := RootedCleanedRoot(m.Prefix, m.UploadID); r != "" {
		roots = append(roots, r)
	}
	return roots
}

// RootedUploadRoots returns rootedRoots(m) for a manifest that records the
// prefix "/p" (IsRootedPrefix), and nil for any other: the roots a delete of
// such an upload held rooted lists and removes its objects from (#2141).
func RootedUploadRoots(m *Manifest) []string {
	if m == nil || !IsRootedPrefix(m.Prefix) {
		return nil
	}
	return rootedRoots(m)
}

// RootedUploadsPrefix is rootedUploadsPrefix, for a reader outside the
// package: "/p/uploads/", where a release before v0.44.0 stored the uploads
// of s3://b//p, and "" at a bucket root. delete lists it for the versions
// stored there that may build on the one it deletes (#2141).
func RootedUploadsPrefix(prefix string) string {
	return rootedUploadsPrefix(prefix)
}

// RootedManifestObjectKeys is ManifestObjectKeys under each of
// RootedUploadsPrefixes(prefix): every key a release before v0.44.0 stored
// upload uploadID's final manifest at for s3://b//p, or its sync for
// s3://b//p/ (#2545), nil at a bucket root.
func RootedManifestObjectKeys(prefix, uploadID string) []string {
	var keys []string
	for _, base := range rootedUploadsPrefixes(prefix) {
		for _, name := range []string{ManifestFileNameGZ, ManifestFileName, EncryptedManifestFileNameGZ, EncryptedManifestFileName} {
			keys = append(keys, base+uploadID+"/"+name)
		}
	}
	return keys
}

// RootedCleanedAtBucketRoot reports whether path.Join cleans the rooted
// prefix "/p" to the bucket root, as it cleans "/x/..": a release before
// v0.44.0 then stored a direct upload's files under /uploads/<id>/
// (RootedCleanedRoot), which is also the bucket root's root before #1012,
// and the readers don't read them there (rootedCleanedPrefix). So a delete
// of such an upload held rooted can't name them, and refuses (#2141).
func RootedCleanedAtBucketRoot(prefix string) bool {
	return IsRootedPrefix(prefix) && path.Join(prefix, uploadsDir) == path.Join("/", uploadsDir)
}

// MayPredateV044 reports whether a release before v0.44.0 may have written
// m. Such a release stored an upload to s3://b//p under /p/uploads/<id>/
// (#2132), and could build one there on a version under p/uploads/, as
// `upload --incremental --prev-manifest` builds one on any parent. A
// manifest records its format version, not the release that wrote it, and
// every release before v0.51.0 wrote a format before 2.3 (#1504): v0.43.1's
// and v0.44.0's manifests are both 2.2, with the same fields. So m may be
// one when its format is before 2.3, or not recorded (#2141).
func MayPredateV044(m *Manifest) bool {
	return m != nil && !manifestAtLeast(m.Version, 2, 3)
}

// IsRootedPrefix reports whether prefix is "/p", the prefix a release before
// v0.44.0 recorded for an upload to s3://b//p, and stored it under
// (rootedUploadsPrefix, #2132), or "/p/", the one such a release's sync
// recorded for s3://b//p/, typed with the trailing slash, and stored it
// under (rootedSlashUploadsPrefix, #2545). upload trimmed one trailing slash,
// and sync none. Either is stored under the prefix as recorded
// (rootedUploadsPrefixOf).
func IsRootedPrefix(prefix string) bool {
	p := NormalizePrefix(prefix)
	return p != "" && (prefix == "/"+p || prefix == "/"+p+"/")
}

// HeldRooted reports whether m, read from readPrefix in bucket, is held
// rooted (#2132): it records the prefix "/p" (IsRootedPrefix), it is read from
// p, as NewObjectKeys roots it, and an object of it is under
// /p/uploads/<id>/, where a release before v0.44.0 stored an upload to
// s3://b//p. A LIST of one key there decides the last, for such a manifest
// only. One that fails, S3's refusal included, holds m rooted and returns its
// error: the objects may be there.
//
// #2139 review of 7f3f385a, M1: a manifest that records "/p" with nothing
// under /p/uploads/<id>/ was moved, as `aws s3 mv --recursive s3://b//p/
// s3://b/p/` moves it, so its objects are at the keys without the slash.
// HeldRooted marks such a manifest, and NewObjectKeys then reads it as a
// release before #2132 did, under p. So the commands that refuse an upload
// held rooted (#2141) delete, prune and build on a moved one as they did.
//
// #2143: when path.Join changes p, as it cleans "x//y", m is held rooted too
// while an object is under the root that release stored a direct upload's
// files in, /x/y/uploads/<id>/, or /uploads/<id>/ for "/x/.."
// (RootedCleanedRoot). A v0.44.0–v0.51.1 resume of such an upload stored
// its manifest under x//y/uploads/<id>/, with nothing under
// /x//y/uploads/<id>/, so it was taken for a moved one: its files were read
// under x/y/uploads/<id>/, where they aren't, and a delete removed its
// manifest, left the files billed, and exited 0.
func HeldRooted(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, readPrefix string, m *Manifest) (bool, error) {
	root, err := HeldRootedAt(ctx, c, bucket, readPrefix, m)
	return root != "", err
}

// HeldRootedAt is HeldRooted, and says where: root is the first of m's
// rooted roots (rootedRoots) a listing found an object in, or whose listing
// failed, with err; "" when m isn't held rooted. A refusal names it
// (#2143).
func HeldRootedAt(ctx context.Context, c s3.ListObjectsV2APIClient, bucket, readPrefix string, m *Manifest) (root string, err error) {
	if m == nil || m.readUnrooted || !IsRootedPrefix(m.Prefix) || NormalizePrefix(readPrefix) != NormalizePrefix(m.Prefix) {
		return "", nil
	}
	for _, r := range rootedRoots(m) {
		out, lerr := s3list.ListObjectsV2(ctx, c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(r),
			MaxKeys: aws.Int32(1)})
		if lerr != nil {
			return r, fmt.Errorf("list s3://%s/%s: %w", bucket, r, lerr)
		}
		if len(out.Contents) > 0 {
			return r, nil
		}
	}
	m.readUnrooted = true
	return "", nil
}

// markMoved runs HeldRooted on m, read from readPrefix in bucket with c, for
// its mark. #2139 review of 374d890b, H1: the mark is on the object
// HeldRooted is given, so a manifest read afresh after a refusal judged
// another copy wasn't marked. Its keys resolved under /p/uploads/<id>/, and a
// check that looks only under the version's own root, as #1746's of the
// version an incremental builds on, skipped them all. Every read of a
// manifest from S3 in this package calls it, so none returns a moved
// manifest unmarked. A listing that fails leaves m held rooted, which a
// refusal then names, and the readers read its keys under /p/uploads/<id>/
// with the other spelling as the alternate. A nil c reads nothing.
//
// #2689: it also marks the entries of a compacted version that name its
// dataset root's files where a direct upload before #2052 stored them, when
// no dataset at the prefix as path.Join cleaned it can own them
// (markCompactedAncestors), so every read of the version, and of a chain
// built on it, reads them there. Read from readPrefix, another prefix than
// m records, they are read under readPrefix, and nothing is listed for them
// (#2689 review round 9).
//
// #2738: and it refuses the files a direct upload before #2052 stored for m's
// own upload under the prefix as path.Join cleaned it, when an upload's
// manifest is stored in that upload's root there (markOwnCleanedRoots).
func markMoved(ctx context.Context, c *s3.Client, bucket, readPrefix string, m *Manifest) {
	if c != nil {
		_, _ = HeldRooted(ctx, c, bucket, readPrefix, m)
		markCompactedAncestors(ctx, c, bucket, readPrefix, m)             // #2689
		markOwnCleanedRoots(ctx, c, func(key string) (*Manifest, error) { // #2738
			return readManifestObject(ctx, c, bucket, key)
		}, bucket, readPrefix, m)
	}
}

// uploadKeyCandidates returns the keys object name of upload uploadID may have,
// the current one first.
func uploadKeyCandidates(prefix, uploadID, name string) []string {
	bases := UploadsPrefixes(prefix)
	keys := make([]string, len(bases))
	for i, b := range bases {
		keys[i] = b + uploadID + "/" + name
	}
	return keys
}

// manifestReadOrder returns the keys a read of upload uploadID's final manifest
// under prefix tries, in turn, as DownloadFromS3WithOptions reads it: the
// encrypted names, then the plaintext ones, at the current location before
// the legacy one, each compressed before not. A read moves on to the next key
// only when there's no object at one, so every key before the one it read
// held none (IfUnchanged, #1791).
func manifestReadOrder(prefix, uploadID string) []string {
	var keys []string
	for _, names := range [][]string{{EncryptedManifestFileNameGZ, EncryptedManifestFileName}, {ManifestFileNameGZ, ManifestFileName}} {
		for _, base := range UploadsPrefixes(prefix) {
			for _, name := range names {
				keys = append(keys, base+uploadID+"/"+name)
			}
		}
	}
	return keys
}

// ManifestReadOrder is manifestReadOrder, for a reader outside the package:
// a final manifest stored at a key before the one a reader judged is the one
// a read resolves the version by now (#1967).
func ManifestReadOrder(prefix, uploadID string) []string {
	return manifestReadOrder(prefix, uploadID)
}

// ManifestObjectKeys returns every key a final manifest of uploadID may have
// under prefix: plaintext and encrypted, compressed and not, current and legacy
// location. Deleting an upload must remove all of them; deleting a key that
// doesn't exist is a no-op.
func ManifestObjectKeys(prefix, uploadID string) []string {
	var keys []string
	for _, name := range []string{ManifestFileNameGZ, ManifestFileName, EncryptedManifestFileNameGZ, EncryptedManifestFileName} {
		keys = append(keys, uploadKeyCandidates(prefix, uploadID, name)...)
	}
	return keys
}

// PartialManifestObjectKeys is ManifestObjectKeys for upload uploadID's
// partial manifests, plaintext and encrypted (#2004). A resume that can't
// delete its partial manifest, as a ghostship cycle's can't, leaves it beside
// the final one. Deleting the upload must remove it too, or its root would
// hold only a partial manifest, which every reader takes for an upload still
// in progress.
func PartialManifestObjectKeys(prefix, uploadID string) []string {
	var keys []string
	for _, name := range []string{PartialManifestFileNameGZ, PartialEncryptedManifestFileNameGZ} {
		keys = append(keys, uploadKeyCandidates(prefix, uploadID, name)...)
	}
	return keys
}

// UploadIDFromKey parses a key listed under listPrefix (one of UploadsPrefixes)
// into its upload ID and the object name inside the upload. The ID is the first
// segment after listPrefix, so a prefix that itself contains an "uploads"
// segment ("team/uploads") is not misparsed (#1012). ok is false for a key
// outside listPrefix or with no object name.
func UploadIDFromKey(listPrefix, key string) (uploadID, name string, ok bool) {
	rest, found := strings.CutPrefix(key, listPrefix)
	if !found {
		return "", "", false
	}
	uploadID, name, found = strings.Cut(rest, "/")
	if !found || uploadID == "" || name == "" {
		return "", "", false
	}
	return uploadID, name, true
}

// HasUnreachableLegacyChunks reports whether m's chunk objects were written
// where a restore doesn't look. Before #1012 the uploader joined the prefix as
// given ("p/" + "/" + key, so "p//uploads/…"), while readers resolve chunk keys
// against the trimmed prefix ("p/uploads/…"). A direct upload records full
// object keys, so only chunked uploads are affected.
func HasUnreachableLegacyChunks(m *Manifest) bool {
	return m != nil && len(m.Chunks) > 0 && m.Prefix != NormalizePrefix(m.Prefix)
}
