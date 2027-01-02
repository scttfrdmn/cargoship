package manifestcache

import (
	"errors"
	"fmt"

	"github.com/scttfrdmn/cargoship/internal/jsonkeys"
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

// incompleteError is a refusal that wraps ErrIncomplete.
type incompleteError struct{ text string }

func (e *incompleteError) Error() string { return e.text }

// Is reports whether target is ErrIncomplete.
func (e *incompleteError) Is(target error) bool { return target == ErrIncomplete }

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
