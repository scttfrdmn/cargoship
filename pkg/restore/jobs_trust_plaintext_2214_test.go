package restore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestJob_TrustPlaintextJSON pins how a job records the restore's
// --trust-plaintext-manifest (#2214): under its own key, only when it was
// given, so a job saved without it loads as not trusting a plaintext
// manifest.
func TestJob_TrustPlaintextJSON(t *testing.T) {
	data, err := json.Marshal(Job{TrustPlaintext: true})
	require.NoError(t, err)
	assert.Contains(t, string(data), `"trust_plaintext_manifest":true`)
	data, err = json.Marshal(Job{})
	require.NoError(t, err)
	assert.NotContains(t, string(data), "trust_plaintext")

	s := newTestStore(t)
	job, err := s.NewJob("s3://b/p", "/out", "us-west-2", "bulk", 3, "b", []string{"k"}, SelectionCriteria{}, 0,
		func(j *Job) { j.UploadID = "u" })
	require.NoError(t, err)
	job.TrustPlaintext = true
	require.NoError(t, s.Save(job))
	loaded, err := s.Load(job.ID)
	require.NoError(t, err)
	assert.True(t, loaded.TrustPlaintext, "the flag survives a save")

	// A job file saved without the key.
	out, err := json.Marshal(t.TempDir())
	require.NoError(t, err)
	old := `{"format_floor":"v0.58","id":"a3f2c1d4e5b6a7f8","status":"ready","s3_url":"s3://b/p","output_dir":` +
		string(out) + `,"upload_id":"u","allow_relocated":true,"region":"us-west-2","selection":{},"tier":"bulk",` +
		`"restore_days":3,"chunk_keys":["k"],"bucket":"b","created_at":"2026-12-01T00:00:00Z"}`
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, "a3f2c1d4e5b6a7f8.json"), []byte(old), 0o600))
	loaded, err = s.Load("a3f2c1d4e5b6a7f8")
	require.NoError(t, err)
	assert.True(t, loaded.AllowRelocated)
	assert.False(t, loaded.TrustPlaintext, "a job without the key doesn't trust a plaintext manifest")
}
