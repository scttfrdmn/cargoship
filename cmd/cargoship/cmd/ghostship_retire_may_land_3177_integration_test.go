//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"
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

// errListing3177 is the failure of every listing listingFails3177 fails.
var errListing3177 = errors.New("cargoship-test 3177: the listing failed")

// listingFails3177 is a client for the emulator whose ListObjectsV2 fails
// with errListing3177 while fail is set.
func listingFails3177(e *uploadEmulator, fail *atomic.Bool) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("listingFails3177", func(ctx context.Context,
		in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput,
		middleware.Metadata, error) {
		if fail.Load() && awsmiddleware.GetOperationName(ctx) == "ListObjectsV2" {
			return middleware.InitializeOutput{}, middleware.Metadata{}, errListing3177
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(e.s3.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}

// TestRetireFailedCycles_ACheckThatFailsAdvisesNoDelete pins the #3177
// review, round 3, finding 3. A failed cycle's upload is checked for what is
// left twice before its state is retired with a `cargoship delete` logged
// for it: before its state is removed, and again just before (round 2). A
// first check that failed recorded the upload, as one may have stored
// something, and a second that failed counted as no manifest found, so a
// listing that failed both times logged a delete of an upload no listing had
// seen, its manifest stored, a complete version. A check that fails, either,
// leaves the upload recorded as unfinished, with no delete logged and the
// failure logged, until a later cycle's recheck lists it.
func TestRetireFailedCycles_ACheckThatFailsAdvisesNoDelete(t *testing.T) {
	e := newUploadEmulator(t)
	var fail atomic.Bool
	p := retireParams1924(t, e, "gs-unchecked-3177")
	p.s3Client = listingFails3177(e, &fail)
	completed := cycleRun{p: p, completed: true}
	landed := func(id string) {
		e.putObject(t, manifest.UploadKey(p.prefix, id, manifest.ManifestFileNameGZ), "cargoship-test 3177: landed")
	}

	t.Run("both checks fail", func(t *testing.T) {
		id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
		storeChunk1924(t, e, p, id)
		landed(id)
		fail.Store(true)
		t.Cleanup(func() { fail.Store(false) })
		states := &failedCycleStates{all: []resume.StateSummary{summary1924(p, id, time.Now().Add(-time.Hour))}}
		u := tempList1924(t)
		var log strings.Builder
		retireFailedCycles(context.Background(), slog.New(slog.NewTextHandler(&log, nil)), []cycleRun{completed},
			states, u)
		t.Logf("log:\n%s", log.String())
		assert.NotContains(t, log.String(), "cargoship delete", "no delete is logged for an upload no listing saw")
		assert.NotContains(t, log.String(), "retired the resume states of failed cycles")
		assert.Contains(t, log.String(), errListing3177.Error(), "the failure is logged")
		require.Len(t, u.Uploads, 1, "the upload stays recorded as unfinished")
		assert.Equal(t, id, u.Uploads[0].UploadID)

		// A later cycle's recheck lists it, finds its manifest, and drops it.
		fail.Store(false)
		dropped, errs := u.recheck(context.Background(), p.s3Client)
		require.Empty(t, errs)
		assert.Equal(t, 1, dropped)
		assert.Empty(t, u.Uploads)
	})

	t.Run("the check before the delete fails", func(t *testing.T) {
		id := fmt.Sprintf("20261231-%016x", time.Now().UnixNano())
		storeChunk1924(t, e, p, id)
		t.Cleanup(func() { fail.Store(false) })
		states := &failedCycleStates{all: []resume.StateSummary{summary1924(p, id, time.Now().Add(-time.Hour))}}
		u := tempList1924(t)
		retired, errs := retireCycleStates(context.Background(), completed, states, u, time.Now(), func(string) error {
			// After the first check, which found the upload unfinished: its
			// manifest lands, and the check before the delete fails.
			landed(id)
			fail.Store(true)
			return nil
		})
		assert.Empty(t, retired, "no delete is advised for an upload the last check didn't see")
		require.Len(t, errs, 1)
		assert.ErrorIs(t, errs[0], errListing3177, "the failure is named")
		require.Len(t, u.Uploads, 1, "the upload stays recorded as unfinished, for a later cycle's recheck")
		assert.Equal(t, id, u.Uploads[0].UploadID)
	})
}
