//go:build integration

package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// #3166 review round 8, rule F: each message states each distinct way on
// exactly once. An item's refusal carries its way on; a list states the
// way on that more than one of its items gives, or that one it only counts
// gives, once; a summary around a list adds only a step of its command's
// that no item states.

// deleteStep3166 is sync's step for the upload of a manifest a release
// before v0.58.0 wrote, which no refusal states: its removal, with that
// release's delete, before the next sync to the prefix.
const deleteStep3166 = "with that release's `cargoship delete`"

// putV057Manifest3166 stores upload id's manifest under prefix as a release
// before v0.58.0 wrote it: with no format floor among its required_features.
func putV057Manifest3166(t *testing.T, e *uploadEmulator, prefix, id string) {
	t.Helper()
	e.putRawManifest(t, prefix, id, map[string]any{"version": "2.3", "upload_id": id, "required_features": []any{}})
}

// TestSync_StatesEachWayOnFromTheFloorOnce pins item 1 end to end: sync's
// way, around the listing's refusal of the manifests under the prefix,
// restated the way on from one a release before v0.58.0 wrote, which its
// refusal already states, so one such manifest gave it twice; and from six
// on, where the listing counts the rest, it gave it once more for those it
// counts. Each is stated once now, the listing's, with sync's own step
// after it once: to remove the upload with that release's delete.
func TestSync_StatesEachWayOnFromTheFloorOnce(t *testing.T) {
	for _, tc := range []struct {
		name           string
		damaged, below int
	}{
		{"one before v0.58.0", 0, 1},
		{"five damaged and one before v0.58.0", 5, 1},
		{"seven before v0.58.0", 0, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("r8sync%d%d", tc.damaged, tc.below)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3166 r8\n"})
			for i := 1; i <= tc.damaged; i++ {
				damageManifest1849(t, e, prefix, fmt.Sprintf("20261201-3166d0000000000%d", i))
			}
			for i := 1; i <= tc.below; i++ {
				putV057Manifest3166(t, e, prefix, fmt.Sprintf("20261231-3166b0000000000%d", i))
			}
			err := e.sync(t, src, prefix)
			require.Error(t, err)
			require.ErrorIs(t, err, floor.ErrBelow)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			msg := err.Error()
			t.Log(msg)
			floortest.AssertEachWayOnOnce(t, msg, floor.ManifestWayOn, deleteStep3166)
			assert.Less(t, strings.Index(msg, floor.ManifestWayOn), strings.Index(msg, deleteStep3166),
				"the way on, then sync's step")
		})
	}
}

// fleetView3166 is the dashboard's Fleet view of the writers under prefix,
// as it draws it after a refresh.
func fleetView3166(t *testing.T, e *uploadEmulator, prefix string) string {
	t.Helper()
	d := tui.NewDashboard(context.Background(), nil, nil, nil, dashFleet{client: e.s3, bucket: e.bucket, prefix: prefix},
		"s3://"+e.bucket+"/"+prefix, tui.DashboardFleet, time.Millisecond, nil)
	batch, ok := d.Init()().(tea.BatchMsg)
	require.True(t, ok, "Init returns its fetch and its tick")
	for _, cmd := range batch {
		d.Update(cmd()) // the fetch's data, and a tick, which only asks for the next
	}
	return d.View()
}

// TestDashFleet_FortyRefusedWritersAreCappedSortedAndStable pins item 3:
// the Fleet view added a line, and a blank one, for each writer whose
// heartbeat the format floor refused, each with the way on, in the order
// of a map, so a fleet of agents before v0.58.0 ran on for two lines a
// writer and changed order on each refresh. ListWriters lists them by
// writer ID, and the view names the first five, counts the rest, which
// `cargoship fleet status` names, and states the way on once, the same on
// each refresh.
func TestDashFleet_FortyRefusedWritersAreCappedSortedAndStable(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "nas"
	for _, i := range []int{17, 3, 40, 1, 29, 8, 22, 35, 12, 5, 38, 26, 14, 31, 2, 19, 10, 33, 24, 7, 36, 15, 28, 4, 39,
		21, 11, 30, 6, 18, 34, 25, 9, 37, 13, 27, 20, 32, 16, 23} {
		putV057Heartbeat3166(t, e, prefix, fmt.Sprintf("w%02d", i))
	}
	ws, err := dashFleet{client: e.s3, bucket: e.bucket, prefix: prefix}.ListWriters(context.Background())
	require.NoError(t, err)
	require.Len(t, ws, 40)
	assert.True(t, slices.IsSortedFunc(ws, func(a, b tui.WriterSummary) int { return strings.Compare(a.WriterID, b.WriterID) }),
		"ListWriters lists the writers by ID")

	first := fleetView3166(t, e, prefix)
	t.Log(first)
	assert.Equal(t, first, fleetView3166(t, e, prefix), "the view is the same on each refresh")
	assert.Equal(t, 5, strings.Count(first, "heartbeat s3://"), "five refusals named")
	for i := 1; i <= 5; i++ {
		assert.Contains(t, first, fmt.Sprintf("/writers/w%02d/status.json", i), "the first five by writer ID")
	}
	assert.NotContains(t, first, "/writers/w06/status.json")
	assert.Contains(t, first, "and 35 more heartbeats the format floor refused, which `cargoship fleet status` names")
	floortest.AssertEachWayOnOnce(t, first, "agent to "+floor.Release+" or later")
	assert.Contains(t, first, "floor: upgrade its agent", "a writer's cell")
}
