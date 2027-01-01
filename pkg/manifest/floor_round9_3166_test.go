package manifest

import (
	"errors"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestNewerFormat_GivesTheUpgradeThroughWithWay pins #3166 review round 9:
// the refusal of a manifest a later release wrote, whose required_features
// hold a format feature this release doesn't know, or whose format version
// is a newer major one, put "upgrade cargoship to read it" into its text
// itself, so floor.List, which states a way on once for a list of refusals,
// couldn't find it. It gives it through floor.WithWay, with the same text.
// It is ErrNeedsNewerCargoship, as before. Round 10, rule G: and
// floor.ErrNewer, as a later floor's marker in a state file or a heartbeat
// is, so each reader that asks whether a later release wrote what it
// refuses finds it one (floor.Refused included).
func TestNewerFormat_GivesTheUpgradeThroughWithWay(t *testing.T) {
	for name, raw := range map[string]string{
		"a later release's floor feature": `{"version":"2.3","required_features":["` + FormatFeatureFloor +
			`","floor-v0.59"]}`,
		"a newer major format version": `{"version":"3.0","required_features":["` + FormatFeatureFloor + `"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := FromJSON([]byte(raw))
			if !errors.Is(err, ErrNeedsNewerCargoship) || !errors.Is(err, floor.ErrNewer) || !floor.Refused(err) ||
				errors.Is(err, floor.ErrBelow) {
				t.Fatalf("err = %v, want ErrNeedsNewerCargoship and floor.ErrNewer, not floor.ErrBelow", err)
			}
			if got := floor.WayOn(err); got != floor.NewerWayOn {
				t.Errorf("WayOn = %q, want %q", got, floor.NewerWayOn)
			}
			if !strings.HasSuffix(err.Error(), "; "+floor.NewerWayOn) {
				t.Errorf("err = %q, want it to end with the way on, as it did", err)
			}
		})
	}
}
