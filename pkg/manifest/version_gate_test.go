package manifest

import (
	"errors"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestFromJSON_RefusesNewerMajorVersion pins #921: a future 3.x manifest was read
// as 2.x and silently misinterpreted. Per the reader contract, a major bump is
// breaking. #3166: beside the format floor's marker, only the current format,
// or a later minor version of it, is read; any other 2.x, or none, is damaged.
func TestFromJSON_RefusesNewerMajorVersion(t *testing.T) {
	const (
		reads = iota
		newer
		damaged
	)
	for v, want := range map[string]int{
		"2.3": reads, "2.9": reads, "2.10": reads,
		"2.0": damaged, "2.2": damaged, "1.0": damaged, "": damaged, "test": damaged, "v2.1": damaged,
		"3.0": newer, "3": newer, "v3.1": newer, "10.0": newer,
	} {
		_, err := FromJSON(completeManifest(t, `{"version":"`+v+`","upload_id":"u","required_features":["floor-v0.58"],`+
			`"files":[],"chunks":[]}`))
		switch want {
		case reads:
			if err != nil {
				t.Errorf("version %q: unexpected error %v", v, err)
			}
		case newer:
			if err == nil || !strings.Contains(err.Error(), "upgrade cargoship") {
				t.Errorf("version %q: err = %v, want an upgrade-cargoship refusal", v, err)
			}
			// #1582: callers tell it from a corrupt manifest by the sentinel, as
			// they do an unknown required feature.
			if !errors.Is(err, ErrNeedsNewerCargoship) {
				t.Errorf("version %q: err = %v, want ErrNeedsNewerCargoship", v, err)
			}
		case damaged:
			if err == nil || errors.Is(err, ErrNeedsNewerCargoship) || errors.Is(err, floor.ErrBelow) ||
				!strings.Contains(err.Error(), "it is damaged") {
				t.Errorf("version %q: err = %v, want it damaged", v, err)
			}
		}
	}
}
