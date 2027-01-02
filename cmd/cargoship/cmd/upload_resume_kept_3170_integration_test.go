//go:build integration

package cmd

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_RefusesOverAStateItCantReadAndStoresNothing pins #3170
// review, round 4, rule D: a resume state is a record of keep.KindState,
// the progress of an upload no other copy holds, so one a read refuses is
// kept, whatever the reason, and `upload --resume` of its source refuses
// before it stores anything: it names the file, exits 1, and writes over
// and deletes nothing.
func TestUploadResume_RefusesOverAStateItCantReadAndStoresNothing(t *testing.T) {
	const id = "20270102-3170aaaa3170aaaa"
	for _, tc := range []struct {
		name   string
		spoil  func(data []byte) []byte
		saying string
	}{
		{name: "a state that doesn't decode", spoil: func(data []byte) []byte { return data[:len(data)/2] },
			saying: "unexpected end of JSON input"},
		{name: "this release's own older form, without a key every state records", spoil: func(data []byte) []byte {
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &fields))
			delete(fields, "total_files")
			out, err := json.Marshal(fields)
			require.NoError(t, err)
			return out
		}, saying: "records no total_files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3170 a\n"})
			const prefix = "resume-kept-3170"
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, SourceDir: src, Bucket: e.bucket,
				Prefix: prefix, StartTime: time.Now(), TotalFiles: 1, Settings: &resume.UploadSettings{}}))
			t.Cleanup(func() { _ = os.Remove(stateFileOf(t, id)) })
			file := stateFileOf(t, id)
			data, err := os.ReadFile(file) // #nosec G304 -- the test's own file
			require.NoError(t, err)
			spoiled := tc.spoil(data)
			require.NoError(t, os.WriteFile(file, spoiled, 0o600))

			out, err := e.upload(t, src, prefix, "--resume")
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), file, "the refusal names the file")
			assert.Contains(t, out, tc.saying, "the warning before it says why")
			assert.Contains(t, err.Error(), "Nothing was uploaded")
			assert.Equal(t, string(spoiled), readFile3166(t, file), "the state is kept as it was")
			assert.Empty(t, e.keys(t, prefix), "a refused --resume stores nothing")
		})
	}
}
