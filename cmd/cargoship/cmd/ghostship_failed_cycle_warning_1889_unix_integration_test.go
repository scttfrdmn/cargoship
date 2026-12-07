//go:build integration && unix

package cmd

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestGhostshipRun_AFailedCycleAfterAWarnedOneKeepsNoWarning pins the agent
// loop's half of #1889 item 7 (#1932 review round 2): the heartbeat's warning
// is the latest cycle's, so a cycle that fails after one that warned doesn't
// keep that warning. recordCycleFailure pins the rule; this pins that the
// loop calls it, which an agent run with --once never shows, since one cycle
// has no warning before it.
//
// The record of how many files this writer's cycles found is a directory, so
// every cycle that runs warns that it can't be used (loadWriterScan). Then
// the source is made unreadable, so the next cycle fails.
func TestGhostshipRun_AFailedCycleAfterAWarnedOneKeepsNoWarning(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory its mode refuses")
	}
	f := newFleetPull(t)
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1889\n"), 0o600))
	// Signed directly: sign-config refuses a scan_interval under a minute.
	f.publishSignedBeforeStrictKeys(t, "w1", scanIntervalConfig(1, f.e.bucket, src, "300ms"))
	allowShortIntervals(t)
	cacheDir := t.TempDir()
	out, err := f.runOnce(t, "w1", "--manifest-cache-dir", cacheDir)
	require.NoError(t, err, out)
	scans, err := filepath.Glob(filepath.Join(cacheDir, "*.lastscan"))
	require.NoError(t, err)
	require.Len(t, scans, 1, "the first cycle records how many files it found")
	require.NoError(t, os.Remove(scans[0]))
	require.NoError(t, os.Mkdir(scans[0], 0o700))

	log, stop := f.startAgent(t, "w1", "--min-interval", "100ms", "--manifest-cache-dir", cacheDir)
	const unusable = "the record of how many files this writer's cycles found can't be used"
	f.waitForSource(t, log, src, "warned", func(ss fleet.SourceStatus) bool {
		return ss.OK && strings.Contains(ss.Warning, unusable)
	})
	require.NoError(t, os.Chmod(src, 0))
	t.Cleanup(func() { _ = os.Chmod(src, 0o700) })
	ss := f.waitForSource(t, log, src, "failed", func(ss fleet.SourceStatus) bool { return ss.LastError != "" })
	stop()
	t.Log(ss.LastError)
	assert.False(t, ss.OK)
	assert.Empty(t, ss.Warning, "the failed cycle warned of nothing, and the warned cycle's warning is gone")
}

// waitForSource waits up to 30s for writer w1's heartbeat to hold a status of
// source path that cond accepts, and returns it.
func (f *fleetPull) waitForSource(t *testing.T, log *lockedBuffer, path, what string,
	cond func(fleet.SourceStatus) bool) fleet.SourceStatus {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if st, ok := f.readStatus("w1"); ok {
			for _, ss := range st.Sources {
				if ss.Path == path && cond(ss) {
					return ss
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent's heartbeat never %s:\n%s", what, log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// readStatus reads writerID's heartbeat, and reports whether it could.
func (f *fleetPull) readStatus(writerID string) (fleet.WriterStatus, bool) {
	obj, err := f.e.s3.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(f.e.bucket),
		Key: aws.String(fleet.StatusKey("writers/" + writerID))})
	if err != nil {
		return fleet.WriterStatus{}, false
	}
	defer func() { _ = obj.Body.Close() }()
	data, err := io.ReadAll(obj.Body)
	var st fleet.WriterStatus
	if err != nil || json.Unmarshal(data, &st) != nil {
		return fleet.WriterStatus{}, false
	}
	return st, true
}
