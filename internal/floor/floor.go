// Package floor is the v0.58.0 format floor (#3166): the marker that
// v0.58.0 and every later release write in their data, state and config,
// and the one refusal of anything without it.
//
// CargoShip is alpha. v0.58.0, the alpha reset (#3111), dropped the code
// that read what older releases wrote, so what they wrote is refused,
// everywhere it is read, with one message (Message). The release that wrote
// it still reads it: its signed binary stays downloadable.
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

// Message is the one refusal of data, state and config without the marker.
const Message = "written by a release before v0.58.0; restore it with that release's signed binary " +
	"(still downloadable), then upload it again"

// ErrBelow is the error, wrapped, of what is refused for lacking the
// marker. Its text is Message.
var ErrBelow = errors.New(Message)

// ErrNewer is the error, wrapped, of what carries a marker other than this
// release's: a later release's floor, which this release doesn't read.
var ErrNewer = errors.New("written by a later release than this one; upgrade cargoship to read it")

// maxShownMark bounds how much of an untrusted marker an error repeats.
const maxShownMark = 32

// Refusal returns the refusal of what, which has no marker: what and
// Message, wrapping ErrBelow.
func Refusal(what string) error {
	return fmt.Errorf("%s: %w", what, ErrBelow)
}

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
	return fmt.Errorf("%s: its %s is %s, not %q: %w", what, Key, strconv.Quote(mark), Mark, ErrNewer)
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
func CheckJSON(what string, data []byte) error {
	var head header
	if json.Unmarshal(data, &head) != nil {
		return nil
	}
	var mark string
	if len(head.Mark) > 0 && json.Unmarshal(head.Mark, &mark) != nil {
		mark = ""
	}
	return Check(what, mark)
}
