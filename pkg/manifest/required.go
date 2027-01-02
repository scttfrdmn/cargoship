package manifest

import (
	"errors"
	"fmt"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/jsonkeys"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

// ErrIncomplete is the error, wrapped, of a manifest FromJSON refuses for
// lacking a key every manifest this release writes records, or recording an
// entry no release that reads it writes (#3170).
var ErrIncomplete = errors.New("a field every manifest records is missing")

// IncompleteWayOn is the way on from a manifest FromJSON refuses as
// incomplete: no writer of this release writes one so, so the manifest is
// damaged or was planted, and what it records isn't trusted.
const IncompleteWayOn = "no release that reads it writes a manifest so, so this one is damaged or was planted: " +
	"restore from another version of the dataset, or upload the source again"

// shownKeys is how many of the keys a manifest lacks its refusal names; it
// counts the rest. A damaged manifest of a million entries can lack a key in
// each.
const shownKeys = 5

// incompleteError is a refusal that wraps ErrIncomplete.
type incompleteError struct{ text string }

func (e *incompleteError) Error() string { return e.text }

// Is reports whether target is ErrIncomplete.
func (e *incompleteError) Is(target error) bool { return target == ErrIncomplete }

// refuseIncomplete returns the refusal of m, decoded from data, when data
// lacks a key every manifest this release writes records, or m records an
// entry no release that reads it writes (#3170); nil otherwise:
//
//   - every key of a field with neither omitempty nor omitzero, at every
//     depth (jsonkeys.Missing): encoding/json writes such a field on every
//     encode, false, 0 and "" included, and every writer writes a manifest
//     by encoding a Manifest (ToJSON, ToCompactJSON), so each records it.
//     Among them track_deletes and, in a compaction record,
//     newest_created_at;
//   - of each file a direct upload stored (a file with an s3_key of a
//     manifest that IsDirectUpload) that isn't a duplicate, its object_etag
//     and mode: the direct uploader records both with the key, in one call
//     (Builder.RecordDirect), and refuses a PUT S3 gave no ETag for;
//   - of each duplicate, its mode: the scanner records it with the entry,
//     the one place a duplicate is made, on every platform (#1431);
//   - no file is a part of a split file (offset, length, part_index or
//     total_parts): NewPipeline refuses file splitting (refuseConfig, #1628),
//     so no upload stores a part.
//
// A release before v0.58.0 could write a manifest without them, and a reader
// took each absence for what that release meant by it. The format floor
// refuses such a manifest now, so one without them is damaged or was
// planted. It is refused, naming the upload and the keys, with
// IncompleteWayOn once; the caller names the object.
func refuseIncomplete(data []byte, m *Manifest) error {
	missing, err := jsonkeys.MissingDecoded(data, m) // FromJSON just decoded it
	if err != nil {
		return fmt.Errorf("failed to unmarshal JSON: %w", err)
	}
	missing = append(missing, unrecordedOfKind(m)...)
	what := "the manifest"
	if m.UploadID != "" {
		what += " of upload " + termsafe.Line(m.UploadID)
	}
	if len(missing) > 0 {
		return floor.WithWay(&incompleteError{text: fmt.Sprintf("%s records no %s, which every manifest this "+
			"release writes records", what, keysShown(missing))}, IncompleteWayOn)
	}
	if part := splitPart(m); part != "" {
		return floor.WithWay(&incompleteError{text: fmt.Sprintf("%s records %s, as only a split file's part "+
			"does, and no upload stores one (file splitting is refused, #1628)", what, part)}, IncompleteWayOn)
	}
	return nil
}

// unrecordedOfKind lists, as paths, the keys m's files lack that their
// writer records of each of their kind: a duplicate's mode, and the
// object_etag and mode of a file a direct upload stored. A duplicate has no
// object of its own, so no ETag.
func unrecordedOfKind(m *Manifest) []string {
	direct := m.IsDirectUpload()
	var out []string
	for i := range m.Files {
		f := &m.Files[i]
		stored := direct && f.S3Key != "" && !f.IsDuplicate
		if stored && f.ObjectETag == "" {
			out = append(out, fmt.Sprintf("files[%d].object_etag", i))
		}
		if (stored || f.IsDuplicate) && f.Mode == nil {
			out = append(out, fmt.Sprintf("files[%d].mode", i))
		}
	}
	return out
}

// splitPart names the first of m's entries that records a split file's
// part, and the field that says so; "" when none does.
func splitPart(m *Manifest) string {
	for _, list := range []struct {
		name  string
		files []FileEntry
	}{{"files", m.Files}, {"unstored_files", m.UnstoredFiles}} {
		for i := range list.files {
			f := &list.files[i]
			var field string
			switch {
			case f.TotalParts > 1:
				field = fmt.Sprintf("total_parts %d", f.TotalParts)
			case f.PartIndex != 0:
				field = fmt.Sprintf("part_index %d", f.PartIndex)
			case f.Offset != 0:
				field = fmt.Sprintf("offset %d", f.Offset)
			case f.Length != 0:
				field = fmt.Sprintf("length %d", f.Length)
			default:
				continue
			}
			return fmt.Sprintf("%s[%d] with a %s", list.name, i, field)
		}
	}
	return ""
}

// keysShown is keys, as a refusal names them: the first shownKeys, and a
// count of the rest.
func keysShown(keys []string) string {
	if len(keys) <= shownKeys {
		return jsonkeys.List(keys)
	}
	return fmt.Sprintf("%s and %d more", strings.Join(keys[:shownKeys], ", "), len(keys)-shownKeys)
}
