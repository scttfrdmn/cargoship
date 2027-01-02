// Package floor is the v0.58.0 format floor (#3166): the marker that
// v0.58.0 and every later release write in their data, state and config,
// and the one refusal of anything without it.
//
// CargoShip is alpha. v0.58.0, the alpha reset (#3111), dropped the code
// that read what older releases wrote, so what they wrote is refused,
// everywhere it is read, with one fact (Message), and the way on from it
// that works for what it is, once. The release that wrote it still reads
// it: its signed binary stays downloadable.
//
// The marker takes the form each format allows:
//
//   - a manifest (final, partial or encrypted, once decrypted) lists
//     Feature in its required_features, which a release since v0.51.0
//     refuses as a feature it doesn't know, so v0.57.0 refuses what this
//     release writes, too;
//   - a JSON state file, a restore job, a manifest cache file and a fleet
//     heartbeat carry Key with the value Mark;
//   - a YAML config file carries the top-level key Key with the value Mark.
package floor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Release is the first release that writes the marker.
const Release = "v0.58.0"

// Mark is the value of Key in the JSON state and the YAML config that this
// release writes: the floor they meet.
const Mark = "v0.58"

// Key is the field that holds the marker in a JSON state file, a restore
// job, a manifest cache file, a fleet heartbeat and a YAML config file.
const Key = "format_floor"

// Feature is the manifest's marker: an entry of its required_features (and
// so of its format_features), written on every manifest.
const Feature = "floor-v0.58"

// Message is the one refusal of data, state and config without the marker:
// the fact alone. #3166 review round 6: it gave a manifest's way on, to
// restore and upload again, which was every kind's, a resume state's, a
// config file's and a heartbeat's included, beside the way on that works
// for each. Each kind's refusal adds its own, once: ManifestRefusal a
// manifest's.
const Message = "written by a release before " + Release

// ManifestWayOn is the way on from a manifest a release before v0.58.0
// wrote (ManifestRefusal), and from the data it records: the way on from
// that manifest alone.
const ManifestWayOn = "restore it with that release's signed binary (still downloadable), then upload it again"

// ErrBelow is the error, wrapped, of what is refused for lacking the
// marker. Its text is Message.
var ErrBelow = errors.New(Message)

// ErrNewer is the error, wrapped, of what carries a marker other than this
// release's: a later release's floor, which this release doesn't read. Its
// text is the fact alone; Check adds the way on from it, NewerWayOn (#3166
// review round 8).
var ErrNewer = errors.New("written by a later release than this one")

// NewerWayOn is the way on from what a later release wrote: to upgrade.
const NewerWayOn = "upgrade cargoship to read it"

// maxShownMark bounds how much of an untrusted marker an error repeats.
const maxShownMark = 32

// Refusal returns the refusal of what, which has no marker: what and
// Message, wrapping ErrBelow.
func Refusal(what string) error {
	return fmt.Errorf("%s: %w", what, ErrBelow)
}

// ManifestRefusal is Refusal(what) of a manifest, what, with the way on
// from it (ManifestWayOn). Every refusal of a manifest without the marker
// is one, the envelope of an encrypted one included, and no other is.
func ManifestRefusal(what string) error {
	return WithWay(Refusal(what), ManifestWayOn)
}

// PartialManifestWayOn is the way on from the partial manifest of an
// interrupted upload a release before v0.58.0 wrote (PartialManifestRefusal):
// that upload has no final manifest to restore, so the way on is to finish
// it, or delete it, with that release. #3166 review round 10: a partial
// manifest was given ManifestWayOn.
const PartialManifestWayOn = "finish the upload with that release's signed binary (still downloadable), with " +
	"`cargoship upload --resume` or `cargoship resume <upload-id>`, or delete it with that release's `cargoship delete`"

// PartialManifestRefusal is err, the refusal of a partial manifest, with
// the way on from a partial manifest a release before v0.58.0 wrote
// (PartialManifestWayOn) in place of a manifest's: an interrupted upload has
// no final manifest to restore. Any other err is returned as it is, a later
// release's refusal (ErrNewer) with its way on, to upgrade.
func PartialManifestRefusal(err error) error {
	if !errors.Is(err, ErrBelow) || WayOn(err) != ManifestWayOn {
		return err
	}
	return ReWay(err, PartialManifestWayOn)
}

// Refused reports whether err is a format floor refusal: of what a release
// before v0.58.0 wrote (ErrBelow), or a later release (ErrNewer). #3166
// review round 10, rule H: the one predicate that decides access advice.
// Advice to fix access, to check a KMS key or the access to it, or to
// delete anyway (--allow-unreadable) is for an error that isn't one: the
// access is not at fault, and what another release wrote is that release's
// to read.
func Refused(err error) bool {
	return errors.Is(err, ErrBelow) || errors.Is(err, ErrNewer)
}

// Later returns err, the refusal of what a later release wrote that this
// release finds by other than its marker (Check), as a manifest's format
// feature it doesn't know, or its newer major version, as a later release's
// refusal: errors.Is(Later(err), ErrNewer) is true, as it is for each error
// err wraps, and its way on is NewerWayOn. Its text is err's, then that way
// on. #3166 review round 10, rule G: there is one "a later release wrote
// this" error, so every reader that asks whether a later release wrote
// what it refuses asks errors.Is(err, ErrNewer), of a manifest too.
func Later(err error) error { return WithWay(&laterError{err: err}, NewerWayOn) }

// laterError is Later's refusal, without its way on.
type laterError struct{ err error }

func (e *laterError) Error() string { return e.err.Error() }

// Unwrap returns err and ErrNewer.
func (e *laterError) Unwrap() []error { return []error{e.err, ErrNewer} }

// Check returns nil when mark, the marker what records, is Mark. It returns
// Refusal(what) for no marker, and the refusal of a later floor (ErrNewer)
// for any other.
func Check(what, mark string) error {
	switch mark {
	case Mark:
		return nil
	case "":
		return Refusal(what)
	}
	if len(mark) > maxShownMark {
		mark = mark[:maxShownMark] + "…"
	}
	return WithWay(fmt.Errorf("%s: its %s is %s, not %q: %w", what, Key, strconv.Quote(mark), Mark, ErrNewer),
		NewerWayOn)
}

// header is what CheckJSON decodes: Key's field alone.
type header struct {
	Mark json.RawMessage `json:"format_floor"`
}

// CheckJSON is Check of data, the JSON object what names, by its Key field
// alone, for a caller whose decode of the rest failed: data an older
// release wrote is refused as that, not as damaged. It returns nil for data
// that isn't a JSON object, which is damaged. A Key that isn't a string is
// no marker.
//
// #3170 review, round 4, rule A: of data that isn't a whole JSON object,
// as a file torn by a crash, it reads the top-level keys up to where the
// data stops being JSON, and a Key among them, with a string value, is the
// record's marker: one a later release wrote is refused as that, not taken
// for damage, when its marker comes before the tear. Torn data with no
// marker found is damage, and it returns nil: every release since v0.58.0
// writes the marker, so what has none, and isn't whole, isn't a later
// release's either.
func CheckJSON(what string, data []byte) error {
	var head header
	if json.Unmarshal(data, &head) != nil {
		if mark, ok := tornMark(data); ok {
			return Check(what, mark)
		}
		return nil
	}
	var mark string
	if len(head.Mark) > 0 && json.Unmarshal(head.Mark, &mark) != nil {
		mark = ""
	}
	return Check(what, mark)
}

// tornMark returns the marker of data, a JSON object that isn't whole, and
// true, when the top-level keys it reads before the data stops being JSON
// hold Key with a string value (CheckJSON). It returns false for data that
// doesn't start as a JSON object, and for one whose marker, if any, is
// past the tear.
func tornMark(data []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", false
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return "", false
		}
		if k, _ := t.(string); k == Key {
			v, err := dec.Token()
			mark, isString := v.(string)
			return mark, err == nil && isString && mark != ""
		}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return "", false
		}
	}
	return "", false
}
