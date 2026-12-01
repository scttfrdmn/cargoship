package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParseUploadPath_LastUploadsSegment pins #1340: parseUploadPath split at
// the FIRST "/uploads/", so the URL upload prints for an upload under a prefix
// with an "uploads" segment of its own (team/uploads, allowed since #1012)
// parsed as prefix "team" and upload ID "uploads/<id>". Upload IDs never
// contain "/", so the split is at the last "/uploads/".
func TestParseUploadPath_LastUploadsSegment(t *testing.T) {
	const id = "20261201-a1b2c3d4"
	tests := []struct {
		name, path, prefix, id string
		wantErr                bool
	}{
		{name: "bucket root", path: "uploads/" + id, id: id},
		{name: "bucket root, trailing slash", path: "uploads/" + id + "/", id: id},
		{name: "prefix", path: "p/uploads/" + id, prefix: "p", id: id},
		{name: "nested prefix", path: "team/proj/env/uploads/" + id, prefix: "team/proj/env", id: id},
		{name: "prefix ending in uploads", path: "team/uploads/uploads/" + id, prefix: "team/uploads", id: id},
		{name: "prefix that is uploads", path: "uploads/uploads/" + id, prefix: "uploads", id: id},
		{name: "uploads segment mid-prefix", path: "a/uploads/b/uploads/" + id, prefix: "a/uploads/b", id: id},
		{name: "prefix with uploads, trailing slash", path: "team/uploads/uploads/" + id + "/", prefix: "team/uploads", id: id},
		{name: "an object key, not an upload", path: "p/uploads/" + id + "/files/a.txt", wantErr: true},
		{name: "no upload ID", path: "team/uploads/uploads/", wantErr: true},
		{name: "prefix only", path: "team/uploads", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefix, uploadID, err := parseUploadPath(tt.path)
			if tt.wantErr {
				assert.Error(t, err, "prefix %q, id %q", prefix, uploadID)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.prefix, prefix)
			assert.Equal(t, tt.id, uploadID)
		})
	}
}

// TestResolveUploadTarget_FlagConflictsWithURL pins #1340: --bucket, --prefix
// and --upload-id silently replaced the URL's parts, so `delete
// s3://b/p/uploads/A --upload-id B` deleted B. A flag that disagrees with the
// URL is a usage error; one that agrees is fine.
func TestResolveUploadTarget_FlagConflictsWithURL(t *testing.T) {
	const url = "s3://b/team/uploads/uploads/A"
	tests := []struct {
		name                     string
		bucket, prefix, uploadID string
		wantErr                  string
	}{
		{name: "no flags"},
		{name: "flags that agree", bucket: "b", prefix: "team/uploads", uploadID: "A"},
		{name: "a prefix that agrees but for slashes", prefix: "/team/uploads/"},
		{name: "another upload ID", uploadID: "B", wantErr: `--upload-id "B"`},
		{name: "another bucket", bucket: "other", wantErr: `--bucket "other"`},
		{name: "another prefix", prefix: "team", wantErr: `--prefix "team"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, p, u := tt.bucket, tt.prefix, tt.uploadID
			err := resolveUploadTarget([]string{url}, &b, &p, &u)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrUsage), "a conflict is a usage error: %v", err)
				assert.Equal(t, ExitUsage, ExitCode(err))
				assert.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "b", b)
			assert.Equal(t, "team/uploads", p)
			assert.Equal(t, "A", u)
		})
	}

	t.Run("flags alone", func(t *testing.T) {
		b, p, u := "b", "p", "A"
		require.NoError(t, resolveUploadTarget(nil, &b, &p, &u))
		assert.Equal(t, []string{"b", "p", "A"}, []string{b, p, u})
	})
}

// TestExtractUploadID: balance parsed its URL with its own first-"/uploads/"
// split (#1340); it now shares parseUploadPath.
func TestExtractUploadID(t *testing.T) {
	uploadID, prefix, err := extractUploadID("team/uploads/uploads/20261201-a1b2c3d4")
	require.NoError(t, err)
	assert.Equal(t, "20261201-a1b2c3d4", uploadID)
	assert.Equal(t, "team/uploads", prefix)

	_, _, err = extractUploadID("team/data")
	assert.Error(t, err)
}
