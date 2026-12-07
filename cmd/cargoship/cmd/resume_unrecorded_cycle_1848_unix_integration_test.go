//go:build integration && unix

package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestResume_ACycleOfACargoshipBeforeV052 pins #1848 item 1 end to end. An
// interrupted cycle of a cargoship before v0.52.0, with no deletions, records
// neither the cycle nor --allow-mixed-roots, as such a cycle's state and an
// `upload --incremental`'s were then. `cargoship resume` said the upload's
// resume state "records no snapshot … (a state saved before v0.52.0, or by
// an upload that couldn't list it)", and refused a deleted parent with only
// the upload's way on. It says now that a state of then records neither a
// snapshot nor which command started the upload, and its refusal names the
// way on for each command. A v0.52 upload's state is an upload's, as before.
func TestResume_ACycleOfACargoshipBeforeV052(t *testing.T) {
	no := false
	for i, k := range []struct {
		name          string
		set           func(*pipeline.PipelineConfig)
		started       string
		ways, notWays []string
	}{
		{"a cycle of a cargoship before v0.52.0", func(cfg *pipeline.PipelineConfig) {
			cfg.SyncCycle, cfg.DeletedPaths, cfg.AllowMixedRoots = "", nil, nil
		}, "resume state, saved before v0.52.0, records no snapshot of the version it builds on",
			[]string{"run the same `cargoship sync` again", "let the `cargoship ghostship run` agent run its next cycle",
				"`cargoship upload --incremental` and the manifest of the dataset's current version as --prev-manifest"},
			nil},
		{"an upload --incremental of v0.52.0", func(cfg *pipeline.PipelineConfig) {
			cfg.SyncCycle, cfg.DeletedPaths, cfg.AllowMixedRoots = "", nil, &no
		}, "resume state records no snapshot of the version it builds on",
			[]string{"Upload the source again with `cargoship upload --incremental`"},
			[]string{"cargoship sync", "ghostship"}},
	} {
		t.Run(k.name+"/a parent that is there", func(t *testing.T) {
			e := newUploadEmulator(t)
			v := newTwoVersions(t, e, fmt.Sprintf("resume-1848-ok-%d", i))
			id := syncCycleState(t, e, v, k.set)
			out, err := runResumeCmd(t, id)
			require.NoError(t, err, out)
			assert.Contains(t, out, k.started)
		})
		t.Run(k.name+"/the parent deleted before the resume", func(t *testing.T) {
			e := newUploadEmulator(t)
			v := newTwoVersions(t, e, fmt.Sprintf("resume-1848-gone-%d", i))
			id := syncCycleState(t, e, v, k.set)
			e.deleteKeys(t, e.keys(t, v.prefix+"/uploads/"+v.parent)...)
			out, err := runResumeCmd(t, id)
			require.Error(t, err, out)
			var changed *parentChangedError
			assert.True(t, errors.As(err, &changed), "%v", err)
			for _, way := range k.ways {
				assert.ErrorContains(t, err, way)
			}
			for _, way := range k.notWays {
				assert.NotContains(t, err.Error(), way)
			}
		})
	}
}
