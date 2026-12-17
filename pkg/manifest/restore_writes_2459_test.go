package manifest

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestThenRefusal pins how #2459's dry run puts the refusal of a restore's
// writes after the refusals DryRunRefusal finds, as RestoreRefusal makes it
// after them: a refusal made whatever the answers is the restore's; where
// there is none, the writes' is; and where it is made for some answers
// only, a refusal of the writes made whatever is a reason in every case
// (the #2448 review, round 3, N1c), and one made for some is the last
// Otherwise of the chain (N1a), which isn't changed in place.
func TestThenRefusal(t *testing.T) {
	refused, writes := errors.New("refused"), errors.New("can't write")
	mayCase := func() *ConditionalRefusal {
		return &ConditionalRefusal{If: "the destination ignores case", Err: refused,
			Otherwise: &ConditionalRefusal{If: "the destination ignores Unicode normalization", Err: refused}}
	}
	mayWrite := &ConditionalRefusal{If: writeIf, Err: writes}
	never := func() error { t.Fatal("next asked after a refusal made whatever the answers"); return nil }

	assert.NoError(t, thenRefusal(nil, func() error { return nil }))
	assert.Equal(t, writes, thenRefusal(nil, func() error { return writes }))
	assert.Equal(t, refused, thenRefusal(refused, never))
	first := mayCase()
	assert.Equal(t, error(first), thenRefusal(first, func() error { return nil }))
	assert.Equal(t, writes, thenRefusal(first, func() error { return writes }))

	got := thenRefusal(first, func() error { return mayWrite })
	var cond *ConditionalRefusal
	if assert.ErrorAs(t, got, &cond) {
		assert.Equal(t, first.If, cond.If)
		if assert.NotNil(t, cond.Otherwise) && assert.NotNil(t, cond.Otherwise.Otherwise) {
			assert.Equal(t, mayWrite, cond.Otherwise.Otherwise)
		}
	}
	assert.Equal(t, mayCase(), first, "first isn't changed")
}
