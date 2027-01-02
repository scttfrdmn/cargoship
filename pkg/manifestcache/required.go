package manifestcache

import (
	"errors"
	"fmt"

	"github.com/scttfrdmn/cargoship/internal/jsonkeys"
	"github.com/scttfrdmn/cargoship/internal/keep"
)

// ErrIncomplete is the error, wrapped, of a record of the cache, an entry, a
// pending version, a last scan or the versions found rewritten, that lacks a
// key every record of its kind this release writes records (#3170). Each is
// written from its type by encoding/json, which writes every field whose tag
// has no omitempty, so the keys are the type's own (jsonkeys.Missing).
// Decoded, a missing key reads as zero: an entry without cached_at read as
// one cached in year 1, so expired, not damaged, and a cycle validated its
// chain again and built on it. Such a record is damaged, and each read
// treats it as it treats a corrupt one: as no record it can use, which it
// says, and never as what the zero would mean.
var ErrIncomplete = errors.New("manifestcache: a record lacks a key every one this release writes records")

// PendingSchema, LastScanSchema and RewritesSchema are the schema versions
// of the keys every pending version, last scan and record of the versions
// found rewritten this release writes records, as SchemaVersion is an
// entry's, which the golden files under testdata/required pin (#3170
// review, finding 2). A read takes a record without one of them for one it
// can't use, and a pending version lost so is a version the cycle stored
// and no longer knows of, so a change to them steps the version, with a
// decision, made then, about the records at the old one; a field that may
// be missing is optional, with its default stated where it is read. See the
// jsonkeys package doc.
const (
	PendingSchema  = 1
	LastScanSchema = 1
	RewritesSchema = 1
)

// incompleteError is a refusal that wraps ErrIncomplete.
type incompleteError struct{ text string }

func (e *incompleteError) Error() string { return e.text }

// Is reports whether target is ErrIncomplete, or keep.ErrOlder: a record
// the format floor let through, so this release's, that lacks a key is its
// own older form (#3170 review, round 4, rule A).
func (e *incompleteError) Is(target error) bool {
	return target == ErrIncomplete || target == keep.ErrOlder
}

// refuseIncomplete returns the refusal of data, the record what names,
// written from a value of v's type, that lacks a key every such record
// records, naming each; nil when it lacks none, or when data isn't the JSON
// of one, which the caller's decode names.
func refuseIncomplete(what string, data []byte, v any) error {
	missing, err := jsonkeys.Missing(data, v)
	if err != nil || len(missing) == 0 {
		return nil
	}
	return &incompleteError{text: fmt.Sprintf("manifestcache: %s records no %s, which every one this release writes "+
		"records", what, jsonkeys.List(missing))}
}
