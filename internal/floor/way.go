package floor

import (
	"errors"
	"strings"
)

// #3166 review round 8, rule F: each message states each distinct way on
// exactly once. A refusal carries the way on from what it refuses
// (WithWay), as the reader of each kind gives it. A list of refusals shows
// each item's refusal, and states each way on that more than one of them
// gives, or that one it only counts gives, once after them (List, Join). A
// summary around a list adds no way on of its own, only a step of its
// command's that no item states.

// wayError is a floor refusal, err, with the way on from it, way, after it.
type wayError struct {
	err error
	way string
}

func (e *wayError) Error() string { return e.err.Error() + "; " + e.way }

// Unwrap returns the refusal.
func (e *wayError) Unwrap() error { return e.err }

// WithWay returns err, a floor refusal, with way, the way on from it, after
// it: "<err>; <way>". WayOn of it is way.
func WithWay(err error, way string) error { return &wayError{err: err, way: way} }

// ReWay returns err, a refusal with a way on (WithWay), with way as its way
// on in place of the one it gives: its text is Fact(err), then way.
func ReWay(err error, way string) error { return WithWay(&factError{err: err}, way) }

// factError is err's text without the way on it gives (Fact).
type factError struct{ err error }

func (e *factError) Error() string { return Fact(e.err) }

// Unwrap returns err.
func (e *factError) Unwrap() error { return e.err }

// WayOn returns the way on err gives (WithWay), or "" for none.
func WayOn(err error) string {
	var w *wayError
	if errors.As(err, &w) {
		return w.way
	}
	return ""
}

// Fact returns err's text without the way on it gives (WayOn): what a list
// shows of an item whose way on it states once for all that give it.
func Fact(err error) string {
	text, way := err.Error(), WayOn(err)
	if way == "" {
		return text
	}
	if i := strings.LastIndex(text, "; "+way); i >= 0 {
		return text[:i] + text[i+len("; "+way):]
	}
	return text
}

// List is how a list shows items, refusals and other errors, when it names
// the first shown of them and counts the rest: the text of each item it
// names, and the ways on to state after them, each once, in the order the
// items give them.
//
// An item named whose way on no other item gives keeps it. A way on that
// more than one item gives, or that an item counted gives, is stated after
// the list, for the items that give it, by what wrote them: "for each one a
// release before v0.58.0 wrote: <way>", "for the one a later release wrote:
// <way>". The items that give it are named without it (Fact). #3170 review,
// round 3: a way on of what no release's format refuses, as a file a read
// kept (keep.Record.Kept), blames no release: "for each one: <way>".
func List(items []error, shown int) (named, after []string) {
	shown = max(0, min(shown, len(items)))
	gives := map[string]int{}
	for _, e := range items {
		if w := WayOn(e); w != "" {
			gives[w]++
		}
	}
	inline := func(i int, w string) bool { return gives[w] == 1 && i < shown }
	for i, e := range items[:shown] {
		if w := WayOn(e); w != "" && !inline(i, w) {
			named = append(named, Fact(e))
			continue
		}
		named = append(named, e.Error())
	}
	stated := map[string]bool{}
	for i, e := range items {
		w := WayOn(e)
		if w == "" || stated[w] || inline(i, w) {
			continue
		}
		stated[w] = true
		which := "for each one"
		if gives[w] == 1 {
			which = "for the one"
		}
		if wrote := wroteIt(e); wrote != "" {
			which += " " + wrote
		}
		after = append(after, which+": "+w)
	}
	return named, after
}

// wroteIt says what wrote what err, a floor refusal, refuses: a later
// release for ErrNewer's, a manifest's a later release's format feature
// marks included (Later, #3166 review round 10, rule G), and a release
// before v0.58.0 for ErrBelow's. It is "" for err that isn't a refusal
// (#3170 review, round 3).
func wroteIt(err error) string {
	switch {
	case errors.Is(err, ErrNewer):
		return "a later release wrote"
	case errors.Is(err, ErrBelow):
		return "a release before " + Release + " wrote"
	}
	return ""
}

// Join is errors.Join of errs, the nil ones left out, as a list of them all
// (List): one item to a line, then each way on that more than one of them
// gives, once, on a line of its own. A Join among errs is joined item by
// item. It returns nil when every err is nil.
func Join(errs ...error) error {
	var items []error
	for _, e := range errs {
		if j, ok := e.(*joinError); ok {
			items = append(items, j.items...)
		} else if e != nil {
			items = append(items, e)
		}
	}
	if len(items) == 0 {
		return nil
	}
	return &joinError{items: items}
}

// joinError is Join's error.
type joinError struct{ items []error }

func (e *joinError) Error() string {
	named, after := List(e.items, len(e.items))
	for _, w := range after {
		named = append(named, strings.ToUpper(w[:1])+w[1:])
	}
	return strings.Join(named, "\n")
}

// Unwrap returns the errors joined.
func (e *joinError) Unwrap() []error { return e.items }
