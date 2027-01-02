package keep

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestCheckSound_ACacheRecordASoundRemovalRemovesKeepsNone pins #3170
// review, round 4, finding 4: records that are one unit, as a resume state
// and the parent snapshot beside it, are kept all together when one must
// be (Check). Removed soundly, once the state, the snapshot's owner, is
// going, a record of KindCache that is this release's own older form, or
// damaged, keeps none of them, as RemoveSound removes it; a later
// release's, an unreadable one, and one below the floor keep them all, and
// a record of KindState keeps them on every class Check's does.
func TestCheckSound_ACacheRecordASoundRemovalRemovesKeepsNone(t *testing.T) {
	read := func(err error) func() error { return func() error { return err } }
	for _, c := range []struct {
		name string
		err  error
		// cacheKeeps is whether a record of KindCache that read err keeps
		// the unit.
		cacheKeeps bool
	}{
		{"sound", nil, false},
		{"none", fmt.Errorf("read: %w", fs.ErrNotExist), false},
		{"this release's own older form", AsOlder(errors.New("records no objects")), false},
		{"damaged", AsDamaged(errors.New("not JSON")), false},
		{"below the floor", fmt.Errorf("read: %w", floor.ErrBelow), true},
		{"a later release's", fmt.Errorf("read: %w", floor.ErrNewer), true},
		{"unreadable", errors.New("permission denied"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			sound := func(n Name) Record { return Record{Name: n, What: "a sound record", Path: "sound", Read: read(nil)} }
			cache := Record{Name: ParentSnapshot, What: "the snapshot", Path: "snap", Read: read(c.err)}
			err := CheckSound("removed", sound(ResumeState), cache)
			assert.Equal(t, c.cacheKeeps, err != nil, "a record of KindCache: %v", err)
			if c.cacheKeeps {
				assert.ErrorIs(t, err, ErrKept)
				assert.ErrorContains(t, err, "kept the snapshot, snap, as it is, not removed")
			}

			state := Record{Name: ResumeState, What: "the state", Path: "state", Read: read(c.err)}
			err = CheckSound("removed", state, sound(ParentSnapshot))
			assert.Equal(t, MustKeep(c.err), err != nil, "a record of KindState, as Check: %v", err)
			assert.Equal(t, Check("removed", state, sound(ParentSnapshot)) != nil, err != nil)
		})
	}
}
