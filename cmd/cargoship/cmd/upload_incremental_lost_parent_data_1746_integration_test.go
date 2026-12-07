//go:build integration

package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_IncrementalOnAParentWithLostDataIsRefused pins #1746, #1638 for
// `upload --incremental`. A `cargoship delete` removes an upload's data
// objects before its manifest, so one interrupted between them leaves a
// manifest whose files are gone. An incremental upload on that version
// recorded only the changed files, relying on the version for the rest, and
// exited 0, and a restore of the new version failed for every file it
// inherited. The upload now checks the snapshot it takes of the version
// (#1562) for its own data objects, as sync does, and refuses before it
// uploads anything.
func TestUpload_IncrementalOnAParentWithLostDataIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string   // --direct-upload's value
		only []string // the data objects dropped; none drops them all
		what string
	}{
		{name: "a chunked version's chunks gone", mode: "false", what: "data objects its manifest names"},
		{name: "one of a direct version's files gone", mode: "true", only: []string{"/files/b.txt"},
			what: "missing 1 of the 2 data objects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1746 a\n", "b.txt": "cargoship-test 1746 b\n"})
			const prefix = "incr-lost-data-1746"
			args := []string{"--direct-upload=" + tc.mode}
			_, err := e.upload(t, src, prefix, args...)
			require.NoError(t, err)
			v1 := e.newUploadID(t, prefix)
			prev := e.prevManifestFile(t, prefix, v1)
			t.Logf("dropped %v", dropUploadData(t, e, prefix, v1, tc.only...))

			touchFile(t, src, "a.txt", "cargoship-test 1746 a, version two\n", time.Now().Add(-time.Hour))
			out, err := e.upload(t, src, prefix, append(args, "--incremental", "--prev-manifest", prev)...)
			require.Error(t, err, "an upload must not build on a version whose data is gone:\n%s", out)
			t.Log(err)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1
			assert.Contains(t, err.Error(), v1, "it names the version")
			assert.Contains(t, err.Error(), tc.what, "it says what is missing")
			assert.Contains(t, err.Error(), "cargoship delete "+url, "it says how to finish the delete")
			assert.Contains(t, err.Error(), "without --incremental", "it says how to upload every file instead")
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Equal(t, []string{v1}, uploadIDs(e.keys(t, prefix), prefix), "nothing is uploaded or recorded on it")
		})
	}
}
