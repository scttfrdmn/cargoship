//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// symlinkedRoot makes a directory of regular files and returns a symbolic
// link to it, the source a #1336 user passes.
func symlinkedRoot(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	target := writeSourceTree(t, map[string]string{
		"a.txt":     "cargoship-test symlinked root a\n",
		"sub/b.txt": "cargoship-test symlinked root b\n",
	})
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(target, link))
	return link
}

// dataKeys are the keys under prefix that hold a backup: manifests and stored
// data, not a ghostship heartbeat.
func dataKeys(keys []string) []string {
	var out []string
	for _, k := range keys {
		if !strings.HasSuffix(k, fleet.StatusKey("")) && !strings.Contains(k, "/fleet/") {
			out = append(out, k)
		}
	}
	return out
}

// TestUpload_SymlinkedRootFails pins what upload does with a source that is a
// symbolic link to a directory: symbolic links aren't followed, so it fails
// with exit 1, names the link and writes nothing. #1336 makes sync and the
// ghostship cycle do the same.
func TestUpload_SymlinkedRootFails(t *testing.T) {
	e := newUploadEmulator(t)
	link := symlinkedRoot(t)
	const prefix = "linked-root-upload"

	var err error
	stderr := captureStderr(t, func() { _, err = e.upload(t, link, prefix) })
	require.Error(t, err)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "nothing to upload: 1 symbolic link skipped")
	assert.Contains(t, stderr, link+"\": symbolic link (not followed)")
	assert.Empty(t, e.keys(t, prefix), "no manifest or object may be written")
}

// TestSync_SymlinkedRootFails pins #1336 for sync. The delta scan didn't
// follow the root symlink and skipped the root itself, so it saw no entries:
// sync printed "No changes detected - everything is up to date!", exited 0,
// and stored nothing.
func TestSync_SymlinkedRootFails(t *testing.T) {
	e := newUploadEmulator(t)
	link := symlinkedRoot(t)
	const prefix = "linked-root-sync"

	var err error
	stderr := captureStderr(t, func() { err = e.sync(t, link, prefix) })
	require.Error(t, err, "a sync of a symlinked root must not report everything up to date")
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "nothing to upload: 1 symbolic link skipped")
	assert.Contains(t, stderr, link+"\": symbolic link (not followed)")
	assert.Empty(t, e.keys(t, prefix))
}

// TestGhostshipRun_SymlinkedRootFails pins #1336 for a ghostship cycle, which
// logged "no changes; nothing to back up" with a healthy heartbeat every cycle
// and never stored anything. The cycle now fails, and the heartbeat says why.
func TestGhostshipRun_SymlinkedRootFails(t *testing.T) {
	e := newUploadEmulator(t)
	link := symlinkedRoot(t)
	const prefix = "linked-root-ghostship"

	c := NewGhostshipCmd()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SetArgs([]string{"run", link, "s3://" + e.bucket + "/" + prefix, "--writer-id", "gs-link", "--once",
		"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir()})
	err := c.Execute()
	require.Error(t, err, "a ghostship cycle of a symlinked root must fail, not report no changes")
	// #1359: the refusal names where the link points, and how to opt in.
	resolved, rerr := filepath.EvalSymlinks(link)
	require.NoError(t, rerr)
	assert.Contains(t, err.Error(), "watch path "+link+" is a symbolic link to "+resolved)
	assert.Contains(t, err.Error(), "Pass "+resolved+" itself, or run ghostship from a config whose watch path sets follow_root_symlink: true")

	keys := e.keys(t, prefix)
	assert.Empty(t, dataKeys(keys), "nothing may be backed up")

	obj, gerr := e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(fleet.StatusKey(prefix + "/writers/gs-link"))})
	require.NoError(t, gerr, "the heartbeat must be written (keys: %v)", keys)
	defer func() { _ = obj.Body.Close() }()
	data, rerr := io.ReadAll(obj.Body)
	require.NoError(t, rerr)
	var st fleet.WriterStatus
	require.NoError(t, json.Unmarshal(data, &st))
	require.Len(t, st.Sources, 1)
	assert.False(t, st.Sources[0].OK, "the heartbeat must not report the source healthy")
	assert.Contains(t, st.Sources[0].LastError, "is a symbolic link to "+resolved)
}
