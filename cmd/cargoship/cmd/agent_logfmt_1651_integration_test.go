//go:build integration

package cmd

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetMonitor_LogsTheDocumentedLogfmt pins the agents' machine format
// as docs/enterprise/deployment.md ("Logs") documents it (#1651 item 10):
// one logfmt record per line, time (RFC 3339 with milliseconds and the zone
// offset), level, msg, then component and writer_id.
func TestFleetMonitor_LogsTheDocumentedLogfmt(t *testing.T) {
	e := newUploadEmulator(t)
	url := "s3://" + e.bucket + "/nas"
	e.heartbeat(t, "nas", fleet.WriterStatus{WriterID: "logfmt-1", UpdatedAt: time.Now(),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true, LastSuccess: time.Now()}}})
	out, err := e.monitorOnce(t, url, "--threshold", "1h")
	require.NoError(t, err, out)
	record := regexp.MustCompile(`^time=\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}(Z|[+-]\d\d:\d\d) level=(INFO|WARN|ERROR) ` +
		`msg="[^"]+" component=fleet-monitor( |$)`)
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "writer_id=logfmt-1") {
			line = l
		}
	}
	require.NotEmpty(t, line, "no record names the writer:\n%s", out)
	assert.Regexp(t, record, line)
	assert.Contains(t, line, `msg="writer ok" component=fleet-monitor writer_id=logfmt-1`)
}
