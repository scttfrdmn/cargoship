//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestList_JSONOfAChainOfTwoSourceRootsWarnsOnStderr pins the #1800 review's
// third nit (#1827): `list` and `info` say when a version's chain records two
// source roots (#1713), and only their text output was checked. `list --json`
// says it too, on stderr, where its progress goes, so its stdout stays the
// one JSON document a script reads.
func TestList_JSONOfAChainOfTwoSourceRootsWarnsOnStderr(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mixed-roots-list-json-1827"
	a, b := twoRoots(t)
	_, err := e.upload(t, a, prefix)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	const v2 = "20261207-1827000000000a02"
	e.incrementalUpload(t, b, prefix, v2, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = []string{"y.txt"}
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 2
	})
	m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)

	list := func(t *testing.T, id string) (stdout, stderr string) {
		t.Helper()
		var out, errOut bytes.Buffer
		c := NewListCmd()
		c.SetArgs([]string{"s3://" + e.bucket + "/" + prefix + "/uploads/" + id, "--json", "--region", testRegion})
		c.SetOut(&out)
		c.SetErr(&errOut)
		c.SilenceUsage = true
		var runErr error
		printed := captureStdout(t, func() { runErr = c.Execute() })
		require.NoError(t, runErr, errOut.String())
		assert.Empty(t, printed, "nothing goes to the process's stdout outside the command's")
		return out.String(), errOut.String()
	}

	stdout, stderr := list(t, v2)
	dec := json.NewDecoder(bytes.NewReader([]byte(stdout)))
	var doc map[string]any
	require.NoError(t, dec.Decode(&doc), "stdout is a JSON document:\n%s", stdout)
	assert.False(t, dec.More(), "and only one:\n%s", stdout)
	assert.Equal(t, v2, doc["upload_id"])
	assert.NotContains(t, stdout, "source roots")
	assert.Contains(t, stderr, "source roots", "list --json says the chain has two roots, on stderr:\n%s", stderr)
	assert.Contains(t, stderr, first.SourcePath+": "+v1, stderr)
	assert.Contains(t, stderr, m2.SourcePath+": "+v2, stderr)

	_, stderr = list(t, v1)
	assert.NotContains(t, stderr, "source roots", "a chain of one root is quiet")
}
