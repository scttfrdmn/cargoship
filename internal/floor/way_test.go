package floor

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// TestWithWay pins a refusal's way on: after it, once, read back by WayOn,
// and left out by Fact, under any wrapping. Check gives a later release's
// its own, NewerWayOn, and its text reads as it did.
func TestWithWay(t *testing.T) {
	err := fmt.Errorf("download s3://b/k: %w", ManifestRefusal("manifest"))
	if got := WayOn(err); got != ManifestWayOn {
		t.Errorf("WayOn = %q", got)
	}
	if !errors.Is(err, ErrBelow) {
		t.Error("not ErrBelow")
	}
	if got := Fact(err); got != "download s3://b/k: manifest: "+Message {
		t.Errorf("Fact = %q", got)
	}
	newer := fmt.Errorf("%w; its file, f, is kept as it is", Check("x", "v0.59"))
	if got := newer.Error(); got != `x: its format_floor is "v0.59", not "v0.58": written by a later release than `+
		"this one; upgrade cargoship to read it; its file, f, is kept as it is" {
		t.Errorf("newer = %q", got)
	}
	if WayOn(newer) != NewerWayOn || !errors.Is(newer, ErrNewer) {
		t.Errorf("newer's way on = %q", WayOn(newer))
	}
	if got := Fact(newer); strings.Contains(got, NewerWayOn) || !strings.HasSuffix(got, "this one; its file, f, is kept as it is") {
		t.Errorf("Fact(newer) = %q", got)
	}
	if WayOn(errors.New("x")) != "" || Fact(errors.New("x")) != "x" {
		t.Error("an error with no way on")
	}
}

// TestList pins rule F for a list (#3166 review round 8): each item named
// as it is, but a way on that more than one item gives, or that an item
// counted gives, is stated once after them, for the items that give it.
func TestList(t *testing.T) {
	below := func(id string) error { return fmt.Errorf("%s: %w", id, ManifestRefusal("manifest")) }
	newer := func(id string) error { return Check(id, "v0.59") }
	other := errors.New("damaged")
	unique := WithWay(Refusal("state u"), "its file is f, which `cargoship resume clean u` removes")
	laterFormat := func(id string) error { return WithWay(fmt.Errorf("%s: needs a newer cargoship", id), NewerWayOn) }
	for _, tc := range []struct {
		name         string
		items        []error
		shown        int
		named, after []string
	}{
		{"one, named", []error{below("a")}, 5, []string{"a: manifest: " + Message + "; " + ManifestWayOn}, nil},
		{"two, named", []error{below("a"), other, below("b")}, 5,
			[]string{"a: manifest: " + Message, "damaged", "b: manifest: " + Message},
			[]string{"for each one a release before v0.58.0 wrote: " + ManifestWayOn}},
		{"one, counted", []error{other, other, below("a")}, 2, []string{"damaged", "damaged"},
			[]string{"for the one a release before v0.58.0 wrote: " + ManifestWayOn}},
		{"one named, one counted", []error{below("a"), below("b")}, 1, []string{"a: manifest: " + Message},
			[]string{"for each one a release before v0.58.0 wrote: " + ManifestWayOn}},
		// #3166 review round 9: a later release's manifest, which a format
		// feature this release doesn't know marks, isn't ErrNewer, and its
		// way on is NewerWayOn.
		{"a later release's format, twice", []error{laterFormat("x"), laterFormat("y")}, 1,
			[]string{"x: needs a newer cargoship"}, []string{"for each one a later release wrote: " + NewerWayOn}},
		{"each its own, and a later release's twice", []error{unique, newer("x"), newer("y")}, 5,
			[]string{unique.Error(), `x: its format_floor is "v0.59", not "v0.58": ` + ErrNewer.Error(),
				`y: its format_floor is "v0.59", not "v0.58": ` + ErrNewer.Error()},
			[]string{"for each one a later release wrote: " + NewerWayOn}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			named, after := List(tc.items, tc.shown)
			if !reflect.DeepEqual(named, tc.named) || !reflect.DeepEqual(after, tc.after) {
				t.Errorf("List =\n%q\n%q\nwant\n%q\n%q", named, after, tc.named, tc.after)
			}
			all := strings.Join(append(named, after...), "\n")
			for _, w := range []string{ManifestWayOn, NewerWayOn} {
				if n := strings.Count(all, w); n > 1 {
					t.Errorf("%q %d times:\n%s", w, n, all)
				}
			}
		})
	}
}

// TestJoin pins Join: errors.Join's lines, each way on once, a Join inside
// it joined item by item, errors.Is through it, and nil for none.
func TestJoin(t *testing.T) {
	a, b := Check("a", "v0.59"), Check("b", "v0.60")
	err := Join(nil, a, Join(b, nil))
	want := `a: its format_floor is "v0.59", not "v0.58": written by a later release than this one` + "\n" +
		`b: its format_floor is "v0.60", not "v0.58": written by a later release than this one` + "\n" +
		"For each one a later release wrote: upgrade cargoship to read it"
	if err.Error() != want {
		t.Errorf("Join =\n%s\nwant\n%s", err, want)
	}
	if !errors.Is(err, ErrNewer) || !errors.Is(err, a) {
		t.Error("errors.Is doesn't see through it")
	}
	if one := Join(a); one.Error() != a.Error() {
		t.Errorf("Join of one = %q", one)
	}
	if Join(nil, nil) != nil {
		t.Error("Join of nils isn't nil")
	}
}
