//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// printedInfoURL is the upload URL in the "View info" step upload prints.
var printedInfoURL = regexp.MustCompile(`cargoship info (s3://\S+)`)

// TestUploadURL_PrefixWithUploadsSegmentRoundTrips pins #1340: for an upload
// under a prefix with an "uploads" segment of its own, the URL upload prints
// (s3://b/team/uploads/uploads/<id>) parsed as prefix "team" and upload ID
// "uploads/<id>". The manifest still loaded, but every object key resolved
// wrong: restore failed, and delete called the upload relocated. info,
// restore and delete now work from that exact URL.
func TestUploadURL_PrefixWithUploadsSegmentRoundTrips(t *testing.T) {
	e := newUploadEmulator(t)
	files := map[string]string{"a.txt": "cargoship-test 1340 a\n", "d/b.txt": "cargoship-test 1340 b\n"}
	for _, mode := range []struct{ name, prefix, flag string }{
		{"chunked", "team/uploads", "--direct-upload=false"},
		{"direct", "lab/uploads", "--direct-upload"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			out, err := runOut(t, NewUploadCmd(), writeSourceTree(t, files), "s3://"+e.bucket+"/"+mode.prefix,
				"--region", testRegion, "--ignore-budget", mode.flag)
			require.NoError(t, err, out)
			m := printedInfoURL.FindStringSubmatch(out)
			require.NotNil(t, m, "upload printed no info step:\n%s", out)
			url := m[1]
			require.Regexp(t, `^s3://`+regexp.QuoteMeta(e.bucket)+`/`+regexp.QuoteMeta(mode.prefix)+`/uploads/[^/]+$`, url)

			out, err = runOut(t, NewInfoCmd(), url, "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Prefix:           "+mode.prefix+"\n")

			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
			require.NoError(t, err, out)
			for rel, body := range files {
				got, rerr := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
				require.NoError(t, rerr, "restore output:\n%s", out)
				assert.Equal(t, body, string(got))
			}

			out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			assert.NotContains(t, out, "copied or moved", "the upload is where its manifest says")
			assert.NotContains(t, out, "Already gone")
			assert.Empty(t, e.keys(t, mode.prefix), "delete left objects behind")
		})
	}
}

// TestUploadTarget_FlagMustAgreeWithURL pins #1340 on the commands: `delete
// s3://b/p/uploads/A --upload-id B` deleted B, and info showed B. A flag that
// disagrees with the URL is now a usage error (exit 2) before anything is read
// or deleted.
func TestUploadTarget_FlagMustAgreeWithURL(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1340 conflict\n"})
	var ids []string
	for range 2 {
		out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/p", "--region", testRegion, "--ignore-budget", "--quiet")
		require.NoError(t, err, out)
	}
	for _, m := range e.manifestsUnder(t, "p") {
		ids = append(ids, m.UploadID)
	}
	require.Len(t, ids, 2)
	urlA := "s3://" + e.bucket + "/p/uploads/" + ids[0]
	before := e.keys(t, "p")

	out, err := runOut(t, NewInfoCmd(), urlA, "--region", testRegion, "--upload-id", ids[1])
	assert.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.NotContains(t, out, ids[1]+"\n", "info showed the other upload")

	out, err = runOut(t, NewDeleteCmd(), urlA, "--region", testRegion, "--upload-id", ids[1], "--yes")
	assert.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Equal(t, before, e.keys(t, "p"), "a refused delete removed objects")

	// A flag that agrees with the URL is fine.
	out, err = runOut(t, NewDeleteCmd(), urlA, "--region", testRegion, "--upload-id", ids[0], "--prefix", "p/", "--yes")
	require.NoError(t, err, out)
	assert.Len(t, e.manifestsUnder(t, "p"), 1)
}
