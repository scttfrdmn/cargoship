package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestKeepResumedState_KeepsAStateAReadRefusesSince pins #3170's review,
// round 3: a resume saves the state it loaded as it starts
// (keepResumedState, #1924 review round 3), and that save checked the
// state again for the format floor's refusal alone. A state that became
// one a read can't use after the resume read it, as one that lacks what
// every state records, isn't JSON, or can't be read, was written over, and
// the resume went on. It is kept as it is now, and the resume is refused,
// naming the state and its file, with the way on.
func TestKeepResumedState_KeepsAStateAReadRefusesSince(t *testing.T) {
	for _, d := range []struct {
		name string
		do   func(t *testing.T, path string)
	}{
		{"incomplete", func(t *testing.T, path string) {
			data, err := os.ReadFile(path) // #nosec G304 -- the test's own state
			require.NoError(t, err)
			var m map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &m))
			delete(m, "settings")
			data, err = json.Marshal(m)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0o600))
		}},
		{"not JSON", func(t *testing.T, path string) { require.NoError(t, os.WriteFile(path, []byte("{"), 0o600)) }},
		{"unreadable", func(t *testing.T, path string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a mode that refuses its owner a read")
			}
			require.NoError(t, os.Chmod(path, 0o000))
		}},
	} {
		t.Run(d.name, func(t *testing.T) {
			emptyHome(t)
			id := fmt.Sprintf("20261207-%016x", time.Now().UnixNano())
			st := &resume.UploadState{UploadID: id, StartTime: time.Now(), SourceDir: t.TempDir(), Bucket: "b",
				Prefix: "p", Settings: &resume.UploadSettings{}}
			require.NoError(t, resume.SaveState(st))
			loaded, err := resume.LoadState(id)
			require.NoError(t, err)
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			path := filepath.Join(dir, id+resume.StateFileExtension)
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			d.do(t, path) // after the load, before the resume's first save
			require.NoError(t, os.Chmod(path, 0o600))
			before, err := os.ReadFile(path) // #nosec G304 -- the test's own state
			require.NoError(t, err)
			d.do(t, path)

			err = keepResumedState(io.Discard, loaded)
			require.Error(t, err, "the resume is refused")
			assert.ErrorContains(t, err, "can't resume upload "+id+": kept the resume state of upload "+id+", "+path+
				", as it is, not written over")
			assert.ErrorContains(t, err, "`cargoship resume clean "+id+"` removes it", "the way on")
			require.NoError(t, os.Chmod(path, 0o600))
			after, err := os.ReadFile(path) // #nosec G304 -- the test's own state
			require.NoError(t, err, "nothing removes it")
			assert.Equal(t, before, after, "nothing writes over it")
		})
	}
}
