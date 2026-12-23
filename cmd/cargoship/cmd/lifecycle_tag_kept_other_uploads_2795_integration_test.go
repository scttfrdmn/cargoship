//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestTagExisting_CountsInJSONTheObjectsThatMayBeAnotherUploads pins #2795
// for tag-existing. An object a manifest names that no flag tags, as it may
// be another upload's, is kept untagged and fails nothing (the #2777
// review, round 8), so a scheduled --json run that checks its exit code saw
// the sign that someone may write under the prefix only in kept_objects,
// among those a flag tags. kept_other_uploads counts them, 0 included, as
// the stderr warning sums them up.
func TestTagExisting_CountsInJSONTheObjectsThatMayBeAnotherUploads(t *testing.T) {
	const line = "cargoship-test 2795 tag-existing kept_other_uploads ...........\n"
	run := func(t *testing.T, e *uploadEmulator, prefix string, args ...string) (map[string]json.RawMessage, string, error) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		c := NewLifecycleCmd()
		c.SetArgs(append([]string{"tag-existing", "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--json"},
			args...))
		c.SetOut(&stdout)
		c.SetErr(&stderr)
		c.SilenceUsage = true
		err := c.Execute()
		var report map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &report), "stdout is the report alone:\n%s", stdout.String())
		return report, stderr.String(), err
	}
	count := func(t *testing.T, report map[string]json.RawMessage) int {
		t.Helper()
		raw, ok := report["kept_other_uploads"]
		require.True(t, ok, "the report has kept_other_uploads, 0 included: %v", report)
		var n int
		require.NoError(t, json.Unmarshal(raw, &n))
		return n
	}

	e := newUploadEmulator(t)
	const prefix = "tag2795"
	require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)}), prefix))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	m := ms[0]

	report, _, err := run(t, e, prefix, "--dry-run")
	require.NoError(t, err)
	assert.Equal(t, 0, count(t, report), "a genuine dataset's run counts none")

	// Another dataset's chunk, at PREFIX/sub, which a version planted as m
	// names: no flag tags it.
	const nested = prefix + "/sub"
	require.NoError(t, e.sync(t, writeSourceTree(t, map[string]string{"b.bin": bigFile("sub "+line, 6)}), nested))
	subs := e.manifestsUnder(t, nested)
	require.Len(t, subs, 1)
	require.NotEmpty(t, subs[0].Chunks, "the nested dataset must be chunked")
	victim := manifest.ResolveObjectKey(nested, e.bucket, subs[0].Chunks[0].S3Key)
	require.True(t, strings.HasPrefix(victim, nested+"/uploads/"+subs[0].UploadID+"/"), victim)
	e.plantKey2653(t, m, strings.TrimPrefix(victim, prefix+"/"))

	for _, args := range [][]string{{"--dry-run"}, nil, {"--allow-outside-objects"}} {
		report, stderr, err := run(t, e, prefix, args...)
		require.NoError(t, err, "%v: one no flag tags fails nothing:\n%s", args, stderr)
		assert.Equal(t, 1, count(t, report), "%v", args)
		assert.Contains(t, stderr, "No flag tags 1 of them", "%v", args)
	}

	// And an object in no upload's root that the same version names, which
	// --allow-outside-objects tags, isn't counted: such is a direct upload's
	// file before v0.31.0.
	outside := prefix + "/notes/keep.txt"
	e.putObject(t, outside, "cargoship-test 2795: an object under the prefix no manifest names\n")
	extra := m.Chunks[0]
	extra.ID = len(m.Chunks) + 2795
	extra.S3Key = "notes/keep.txt"
	m.Chunks = append(m.Chunks, extra)
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	e.putObject(t, manifest.UploadKey(m.Prefix, m.UploadID, manifest.ManifestFileNameGZ), string(body))
	report, stderr, err := run(t, e, prefix, "--dry-run")
	require.Error(t, err, "the flag would tag it, so it fails the run:\n%s", stderr)
	assert.ErrorContains(t, err, "--allow-outside-objects tags 1 of them")
	assert.Equal(t, 1, count(t, report), "only the one no flag tags")
}
