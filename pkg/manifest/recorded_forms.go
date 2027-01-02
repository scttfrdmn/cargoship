package manifest

import (
	"fmt"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// recordedFormsIssue is the issue the refusal of a form no release since
// v0.58.0 records names.
const recordedFormsIssue = "#3168"

// ValidUploadID reports whether id can name an upload: it is not empty, "."
// or "..", and holds no "/", "\" or "..". It is the one rule for an upload
// ID: a manifest's upload_id and previous_manifest_id (FromJSON, #3168) and
// the name of a resume state file (resume.ValidateUploadID, #921) are held
// to it. An ID that breaks it is read as another one where it is joined
// into a key: a previous_manifest_id "A/B" names the manifest key
// <prefix>/uploads/A/B/manifest.json.gz, which is upload A's.
func ValidUploadID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\`) && !strings.Contains(id, "..")
}

// recordedFormError is FromJSON's refusal of a manifest that carries the
// format floor's marker but records a prefix, an upload ID or an object key
// in a form no release since v0.58.0 writes (#3168): a release before it
// wrote one, or something other than CargoShip rewrote the manifest. It is
// a floor refusal (floor.Refused): every reader refuses it as it refuses
// what a release before v0.58.0 wrote, and a command that passes over such
// a manifest, as list does, warns of it and goes on. It gives no way on of
// its own: the release that wrote the form refuses the marker, so the
// manifest is read by no release as it is.
type recordedFormError struct{ fact string }

func (e *recordedFormError) Error() string { return e.fact }

// Unwrap returns floor.ErrBelow.
func (e *recordedFormError) Unwrap() error { return floor.ErrBelow }

// formRefused returns the recordedFormError of a manifest whose field holds
// value, which is not in form, the one form a release since v0.58.0 records
// there.
func formRefused(field, value, form string) error {
	return &recordedFormError{fact: fmt.Sprintf("manifest: %s %q is not %s, the one form a release since %s records "+
		"there, so the manifest is refused (%s)", field, value, form, floor.Release, recordedFormsIssue)}
}

// checkRecordedIDs returns the refusal of m (recordedFormError) when its
// prefix or an upload ID it records is in a form no release since v0.58.0
// writes, nil otherwise (#3168). It is checked after the format floor's
// marker (checkFormat), so it refuses only a manifest that claims this
// format:
//
//   - its prefix is its canonical spelling (CanonicalPrefix), exactly: with
//     no leading or trailing "/", and no empty, "." or ".." segment. The
//     trailing "/" CanonicalPrefix accepts of a prefix as typed is not one a
//     writer records (#3240, DF-2);
//   - its upload_id, and its previous_manifest_id when it has one, are
//     upload IDs (ValidUploadID; #3240, DF-12).
func checkRecordedIDs(m *Manifest) error {
	if c, _ := CanonicalPrefix(m.Prefix); m.Prefix != c {
		return formRefused("prefix", m.Prefix, fmt.Sprintf("its canonical spelling %q", c))
	}
	const id = "an upload ID: not empty, \".\" or \"..\", with no \"/\", \"\\\" or \"..\""
	if !ValidUploadID(m.UploadID) {
		return formRefused("upload_id", m.UploadID, id)
	}
	if m.PreviousManifestID != "" && !ValidUploadID(m.PreviousManifestID) {
		return formRefused("previous_manifest_id", m.PreviousManifestID, id)
	}
	return nil
}

// checkRecordedKeys returns the refusal of m (recordedFormError) when a key
// an entry of it records is in a form no release since v0.58.0 writes, nil
// otherwise (#3168). It is the one check of the keys, for FromJSON and
// FromViewJSON alike. Each key is of the prefix the version that recorded
// its entry records: m's own, but in a view whose state names another
// version of its chain (FromViewJSON, #2151), which unmarshalViewState
// checks it is (checkStateChain):
//
//   - the key of each chunk, and each chunk key a shard lists, is a chunk
//     key relative to the prefix, uploads/<id>/shard-<n>/chunk-<name>, or
//     that key under the prefix (recordedChunkKey);
//   - the s3_key and original_s3_key of each file, when it has one, are
//     such a chunk key, or a direct file's key under the prefix,
//     <prefix>/uploads/<id>/files/<path> (recordedDirectKey).
//
// Each <id> is an upload ID. What those forms replaced, and the readers no
// longer read, is refused here, once, for every reader: a key qualified with
// an s3:// or https:// URL or with the bucket, one with a leading "/", a
// direct file at <prefix>/<name> from before v0.31.0 or under the prefix as
// path.Join cleaned it from before v0.52.0, and a chunk under an
// uploads/uploads/ root from before #1637.
func checkRecordedKeys(m *Manifest) error {
	prefixOf := func(in entryPrefix) string {
		if in.set {
			return in.prefix
		}
		return m.Prefix
	}
	chunk := func(p string) string {
		return "a chunk key, " + UploadsPrefix(p) + "<id>/shard-<n>/chunk-<name> or it without the prefix"
	}
	for i := range m.Chunks {
		c := &m.Chunks[i]
		p := prefixOf(c.recordedIn)
		if c.S3Key != "" && !recordedChunkKey(p, c.S3Key) {
			return formRefused(fmt.Sprintf("chunks[%d].s3_key", i), c.S3Key, chunk(p))
		}
	}
	for i := range m.Shards {
		for j, k := range m.Shards[i].ChunkKeys {
			if k != "" && !recordedChunkKey(m.Prefix, k) {
				return formRefused(fmt.Sprintf("shards[%d].chunk_keys[%d]", i, j), k, chunk(m.Prefix))
			}
		}
	}
	for i := range m.Files {
		f := &m.Files[i]
		p := prefixOf(f.recordedIn)
		for _, fk := range []struct{ name, key string }{{"s3_key", f.S3Key}, {"original_s3_key", f.OriginalS3Key}} {
			if fk.key != "" && !recordedChunkKey(p, fk.key) && !recordedDirectKey(p, fk.key) {
				return formRefused(fmt.Sprintf("files[%d].%s", i, fk.name), fk.key,
					chunk(p)+", or a direct file's key, "+UploadsPrefix(p)+"<id>/files/<path>")
			}
		}
	}
	return nil
}

// recordedChunkKey reports whether key is a chunk key a release since
// v0.58.0 records under prefix, a canonical prefix: a relative chunk key
// (isRelativeChunkKey) whose <id> is an upload ID, or that key under prefix.
func recordedChunkKey(prefix, key string) bool {
	if prefix != "" {
		if rel, ok := strings.CutPrefix(key, prefix+"/"); ok && isRelativeChunkKey(rel) {
			key = rel
		}
	}
	if !isRelativeChunkKey(key) {
		return false
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(key, uploadsDir), "/")
	return ValidUploadID(id)
}

// recordedDirectKey reports whether key is a direct file's key a release
// since v0.58.0 records under prefix, a canonical prefix:
// <prefix>/uploads/<id>/files/<path>, <id> an upload ID and <path> not
// empty (#1020).
func recordedDirectKey(prefix, key string) bool {
	rest, ok := strings.CutPrefix(key, UploadsPrefix(prefix))
	if !ok {
		return false
	}
	id, rest, ok := strings.Cut(rest, "/")
	if !ok || !ValidUploadID(id) {
		return false
	}
	path, ok := strings.CutPrefix(rest, directFilesDir)
	return ok && path != ""
}
