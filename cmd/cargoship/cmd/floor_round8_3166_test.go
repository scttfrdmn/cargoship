package cmd

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// #3166 review round 8, rule F, for the lists of floor refusals that join
// several: each way on that more than one of them gives is stated once.

// upgrade3166 is the way on from what a later release wrote, as each of its
// refusals words it.
const upgrade3166 = "upgrade cargoship to read it"

// TestFloorRefusals_ACacheOfTwoLaterReleasesRecordsAndOneBefore pins item
// 4 with two of a later release's records: each refusal said to upgrade,
// and the way said it once more. The upgrade is stated once, and the move
// of the record a release before v0.58.0 wrote, with the --force, comes
// after it, as the later release's records refuse every cycle, --force
// too, until then. Alone, the later release's records give the upgrade
// once, and nothing to move.
func TestFloorRefusals_ACacheOfTwoLaterReleasesRecordsAndOneBefore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		below bool
	}{{"and one before v0.58.0", true}, {"alone", false}} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			p := syncRunParams{bucket: "b", prefix: "writers/w1", sourcePath: "/data", writerID: "w1", manifestCache: store}
			k := cacheKeyFor(p)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20261231-3166eeee00000008", Bucket: "b",
				Prefix: "writers/w1"}
			require.NoError(t, store.Save(k, m, "v0.58.0"))
			asFloorFile(t, store.EntryPath(k), laterMark)
			sent := manifest.ObjectStamp{Key: manifest.UploadKey("writers/w1", m.UploadID, manifest.ManifestFileNameGZ), Size: 1}
			require.NoError(t, store.SavePending(k, manifestcache.Pending{Sent: sent}, m))
			asFloorFile(t, store.PendingPath(k), laterMark)
			if tc.below {
				require.NoError(t, store.SaveRewrites(k, []manifestcache.Rewrite{{UploadID: m.UploadID, At: time.Now(),
					Objects: []string{"writers/w1/data/x"}}}))
				asV057File(t, store.RewritesPath(k))
			}

			err = refusedCacheRecords(p)
			require.ErrorIs(t, err, floor.ErrNewer)
			msg := err.Error()
			t.Log(msg)
			assert.Contains(t, msg, store.EntryPath(k))
			assert.Contains(t, msg, store.PendingPath(k))
			floortest.AssertEachWayOnOnce(t, msg, "upgrade cargoship")
			assert.Contains(t, msg, "For each one a later release wrote: "+upgrade3166)
			if !tc.below {
				assert.NotContains(t, msg, "move", "nothing to move: %s", msg)
				return
			}
			require.ErrorIs(t, err, floor.ErrBelow)
			floortest.AssertEachWayOnOnce(t, msg, ". Then run `") // round 10: a sentence of its own
			assert.Less(t, strings.Index(msg, upgrade3166), strings.Index(msg, "After upgrading, move the file named "+
				"here as written by a release before v0.58.0"), "the upgrade, then the move")
		})
	}
}

// TestFloorRefusals_TwoLaterReleasesStatesGiveTheUpgradeOnce pins rule F
// for resume list and resume clean: each refusal of a state a later release
// saved said to upgrade, so two of them said it twice. It is stated once;
// each still names its own file, which is kept.
func TestFloorRefusals_TwoLaterReleasesStatesGiveTheUpgradeOnce(t *testing.T) {
	for _, args := range [][]string{{"list"}, {"clean"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			emptyHome(t)
			var paths []string
			for range 2 {
				id := cleanID()
				savedState(t, id, "", time.Now().Add(-48*time.Hour))
				paths = append(paths, stateFileOf(t, id))
				asV059File(t, paths[len(paths)-1])
			}
			out, err := runResume3166(t, args...)
			require.ErrorIs(t, err, floor.ErrNewer, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			msg := err.Error()
			t.Log(msg)
			floortest.AssertEachWayOnOnce(t, msg, upgrade3166)
			for _, path := range paths {
				floortest.AssertEachWayOnOnce(t, msg, "its file, "+path+", is kept as it is")
			}
		})
	}
}

// TestFloorRefusals_UploadResumesListOfStatesGivesEachWayOnOnce pins rule F
// for upload --resume's list of the states it skipped: each refusal of a
// state a later release saved said to upgrade. It is stated once.
func TestFloorRefusals_UploadResumesListOfStatesGivesEachWayOnOnce(t *testing.T) {
	later := func(id string) error {
		return fmt.Errorf("%w; its file, /s/%s.json, is kept as it is", floor.CheckJSON("the resume state of upload "+id,
			[]byte(`{"format_floor":"`+laterMark+`","upload_id":"`+id+`"}`)), id)
	}
	e := &skippedStatesError{what: "the look found no state", refused: []error{later("u1"), later("u2")}}
	msg := e.Error()
	t.Log(msg)
	floortest.AssertEachWayOnOnce(t, msg, upgrade3166, "its file, /s/u1.json", "its file, /s/u2.json")
}
