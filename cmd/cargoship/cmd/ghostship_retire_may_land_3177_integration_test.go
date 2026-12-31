//go:build integration

package cmd

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestRetireCycleStates_AManifestThatMayLand pins the #3177 review, round 2,
// finding 6. A cycle stopped as it wrote its final manifest says that, if
// no manifest of it is ever stored, the upload is listed among the agent's
// unfinished uploads once a cycle completes 15 minutes or more after it. But
// the agent timed those 15 minutes from the state's last save, which comes
// before the manifest's write, and checked for the manifest only once, before
// it retired the state. So a write that began 5 minutes after the last save
// and landed 2 minutes after the window had the upload recorded, and its
// retirement logged with `cargoship delete`, a minute before its manifest
// was stored: a delete of a complete version.
//
// The window is timed from the cycle's end too (resume.UploadState
// ManifestMayLandAt), and the upload is checked for a manifest again just
// before it is recorded as retired, the record the log names a delete for.
func TestRetireCycleStates_AManifestThatMayLand(t *testing.T) {
	e := newUploadEmulator(t)
	p := retireParams1924(t, e, "gs-may-land-3177")
	completed := cycleRun{p: p, completed: true}

	t.Run("timed from the cycle's end", func(t *testing.T) {
		saved := time.Now().Add(-time.Hour) // T, the state's last save
		id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
		storeChunk1924(t, e, p, id)
		s := summary1924(p, id, saved)
		s.ManifestMayLandAt = saved.Add(5 * time.Minute) // the write begins, and the cycle ends
		states := &failedCycleStates{all: []resume.StateSummary{s}}
		u := tempList1924(t)
		var deleted []string
		deleteState := func(id string) error {
			deleted = append(deleted, id)
			return nil
		}

		retired, errs := retireCycleStates(context.Background(), completed, states, u, saved.Add(16*time.Minute),
			deleteState)
		require.Empty(t, errs)
		assert.Empty(t, retired, "no delete is advised a cycle before the manifest lands")
		assert.Empty(t, u.Uploads, "nor is the upload recorded as unfinished")
		assert.Empty(t, deleted, "and its state is kept")

		e.putObject(t, manifest.UploadKey(p.prefix, id, manifest.ManifestFileNameGZ), "cargoship-test 3177: landed")
		retired, errs = retireCycleStates(context.Background(), completed, states, u, saved.Add(21*time.Minute),
			deleteState)
		require.Empty(t, errs)
		assert.Empty(t, retired, "its manifest landed, so the upload is complete")
		assert.Empty(t, u.Uploads)
		assert.Equal(t, []string{id}, deleted, "and the state of a complete upload is retired")
	})

	t.Run("a manifest that lands as the state is retired", func(t *testing.T) {
		id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
		storeChunk1924(t, e, p, id)
		states := &failedCycleStates{all: []resume.StateSummary{summary1924(p, id, time.Now().Add(-time.Hour))}}
		u := tempList1924(t)
		retired, errs := retireCycleStates(context.Background(), completed, states, u, time.Now(), func(string) error {
			// After the first check of the upload, before the delete is
			// advised.
			e.putObject(t, manifest.UploadKey(p.prefix, id, manifest.ManifestFileNameGZ), "cargoship-test 3177: landed")
			return nil
		})
		require.Empty(t, errs)
		assert.Empty(t, retired, "the manifest is found before a delete of the upload is advised")
		assert.Empty(t, u.Uploads, "and the upload isn't left recorded as unfinished")
	})
}
