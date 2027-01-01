package floor

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// TestMessage pins the one refusal #3166 names, word for word, and that
// ErrBelow's text is it. #3166 review round 6: the fact alone, with no way
// on, which each kind adds; a manifest's is ManifestRefusal's.
func TestMessage(t *testing.T) {
	const want = "written by a release before v0.58.0"
	if Message != want {
		t.Errorf("Message = %q, want %q", Message, want)
	}
	err := ManifestRefusal("manifest")
	if !errors.Is(err, ErrBelow) || err.Error() != "manifest: written by a release before v0.58.0; restore it with "+
		"that release's signed binary (still downloadable), then upload it again" {
		t.Errorf("ManifestRefusal = %v, want the manifest's way on, once", err)
	}
	if ErrBelow.Error() != Message {
		t.Errorf("ErrBelow = %q, want Message", ErrBelow)
	}
	if !strings.Contains(Message, Release) {
		t.Errorf("Message doesn't name %s", Release)
	}
}

// TestCheck pins what each marker gets: this release's passes, none is the
// refusal, what then the message, and any other is a later floor's, with
// the marker shown quoted and cut short.
func TestCheck(t *testing.T) {
	if err := Check("x", Mark); err != nil {
		t.Errorf("Check(Mark) = %v", err)
	}
	err := Check("the state of u", "")
	if !errors.Is(err, ErrBelow) || err.Error() != "the state of u: "+Message {
		t.Errorf("Check(\"\") = %v, want the refusal", err)
	}
	if err := Refusal("w"); !errors.Is(err, ErrBelow) || err.Error() != "w: "+Message {
		t.Errorf("Refusal = %v", err)
	}
	for _, mark := range []string{"v0.59", "v0.57", "\x1b[2J", strings.Repeat("v", 100)} {
		err := Check("x", mark)
		if !errors.Is(err, ErrNewer) || errors.Is(err, ErrBelow) {
			t.Errorf("Check(%q) = %v, want ErrNewer", mark, err)
		}
		if strings.Contains(err.Error(), "\x1b") || len(err.Error()) > 200 {
			t.Errorf("Check(%q) = %q: the marker is shown quoted and short", mark, err)
		}
	}
}

// TestCheckJSON pins the decode-free check: the marker by Key alone, no
// marker or one that isn't a string the refusal, and data that isn't an
// object nil, left to its decode.
func TestCheckJSON(t *testing.T) {
	for _, tc := range []struct {
		data string
		want error
	}{
		{`{"format_floor":"v0.58","x":1}`, nil},
		{`{"format_floor":"v0.58","x":"not the type the rest wants"}`, nil},
		{`{"x":1}`, ErrBelow},
		{`{"format_floor":58}`, ErrBelow},
		{`{"format_floor":null}`, ErrBelow},
		{`{"format_floor":"v0.60"}`, ErrNewer},
		{`[1,2]`, nil},
		{`{not json`, nil},
		{``, nil},
	} {
		err := CheckJSON("x", []byte(tc.data))
		if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("CheckJSON(%s) = %v, want %v", tc.data, err, tc.want)
		}
	}
}

// TestKey pins that CheckJSON reads the field Key names: its struct tag is
// written out, as a tag must be.
func TestKey(t *testing.T) {
	if tag := reflect.TypeOf(header{}).Field(0).Tag.Get("json"); tag != Key {
		t.Errorf("tag %q, want Key %q", tag, Key)
	}
	if err := CheckJSON("x", []byte(`{"`+Key+`":"`+Mark+`"}`)); err != nil {
		t.Errorf("CheckJSON of Key: %v", err)
	}
	if Feature != "floor-"+Mark {
		t.Errorf("Feature = %q, want floor-%s", Feature, Mark)
	}
}

// TestUnnamedManifests pins what a summary adds after its count of the
// manifests it doesn't name, for those of them a release before v0.58.0
// wrote (#3166 review round 7): the fact and the manifest's way on, once,
// and nothing when there are none.
func TestUnnamedManifests(t *testing.T) {
	for _, tc := range []struct {
		below, more int
		want        string
	}{
		{0, 3, ""},
		{1, 1, ", which a release before v0.58.0 wrote: " + ManifestWayOn},
		{3, 3, ", each written by a release before v0.58.0: for each, " + ManifestWayOn},
		{1, 4, ", 1 of them written by a release before v0.58.0: for that one, " + ManifestWayOn},
		{2, 4, ", 2 of them written by a release before v0.58.0: for each of those, " + ManifestWayOn},
	} {
		got := UnnamedManifests(tc.below, tc.more)
		if got != tc.want {
			t.Errorf("UnnamedManifests(%d, %d) = %q, want %q", tc.below, tc.more, got, tc.want)
		}
		if tc.below > 0 && strings.Count(got, ManifestWayOn) != 1 {
			t.Errorf("UnnamedManifests(%d, %d) = %q: the way on, once", tc.below, tc.more, got)
		}
	}
}
