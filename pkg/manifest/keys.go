package manifest

import (
	"path"
	"slices"
	"strings"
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

// CanonicalPrefix returns the canonical spelling of prefix, the one spelling
// a prefix is written under (#3167): with no leading or trailing "/", and no
// empty, "." or ".." segment, as path.Clean resolves them. It is "" for the
// bucket root. ok reports whether prefix is that spelling, or it with the
// one trailing "/" a URL of a directory takes. A prefix that cleans above
// the bucket root has no canonical spelling; the writers refuse it first.
func CanonicalPrefix(prefix string) (canonical string, ok bool) {
	canonical = strings.Trim(path.Clean("/"+prefix), "/")
	return canonical, prefix == canonical || (canonical != "" && prefix == canonical+"/")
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

// manifestReadOrder returns the keys a read of upload uploadID's final manifest
// under prefix tries, in turn, as DownloadFromS3WithOptions reads it: the
// encrypted names, then the plaintext ones, each compressed before not. A
// read moves on to the next key only when there's no object at one, so every
// key before the one it read held none (IfUnchanged, #1791).
func manifestReadOrder(prefix, uploadID string) []string {
	var keys []string
	for _, name := range []string{EncryptedManifestFileNameGZ, EncryptedManifestFileName, ManifestFileNameGZ, ManifestFileName} {
		keys = append(keys, UploadKey(prefix, uploadID, name))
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
// under prefix: plaintext and encrypted, compressed and not. Deleting an
// upload must remove all of them; deleting a key that doesn't exist is a
// no-op.
func ManifestObjectKeys(prefix, uploadID string) []string {
	var keys []string
	for _, name := range []string{ManifestFileNameGZ, ManifestFileName, EncryptedManifestFileNameGZ, EncryptedManifestFileName} {
		keys = append(keys, UploadKey(prefix, uploadID, name))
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
		keys = append(keys, UploadKey(prefix, uploadID, name))
	}
	return keys
}

// UploadIDFromKey parses a key listed under listPrefix (UploadsPrefix)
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

// IsUploadIDSegment reports whether id is one key segment path.Join keeps as
// it is.
func IsUploadIDSegment(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.Contains(id, "/")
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

// directFilesDir is the directory a direct upload's files sit in under its
// upload root since v0.44.0 (#1020): "<prefix>/uploads/<id>/files/".
const directFilesDir = "files/"
