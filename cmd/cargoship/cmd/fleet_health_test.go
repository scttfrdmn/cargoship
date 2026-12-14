package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestWriterProblems pins what makes a writer with a fresh heartbeat
// unhealthy enough for fleet monitor to alert on (#1420, #1418).
func TestWriterProblems(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	const threshold = time.Hour
	ok := fleet.SourceStatus{Path: "/ok", OK: true, LastSuccess: now}
	for _, tc := range []struct {
		name       string
		st         fleet.WriterStatus
		want       []string // substrings, one per problem
		failingFor time.Duration
	}{
		{name: "healthy", st: fleet.WriterStatus{Sources: []fleet.SourceStatus{ok}}},
		{name: "failed within the threshold: degraded, not a problem", st: fleet.WriterStatus{Sources: []fleet.SourceStatus{
			ok, {Path: "/blip", LastError: "x", LastSuccess: now.Add(-10 * time.Minute)}}}},
		{name: "failing for 30 days", st: fleet.WriterStatus{Sources: []fleet.SourceStatus{
			ok, {Path: "/data", LastError: "permission denied", LastSuccess: now.Add(-30 * 24 * time.Hour)}}},
			want: []string{"source /data has had no successful backup for 30d: permission denied"}, failingFor: 30 * 24 * time.Hour},
		{name: "failing, no success recorded", st: fleet.WriterStatus{Sources: []fleet.SourceStatus{{Path: "/data", LastError: "boom"}}},
			want: []string{"source /data is failing, with no successful backup recorded: boom"}, failingFor: threshold},
		{name: "a config_error", st: fleet.WriterStatus{ConfigVersion: 4, ConfigError: "refusing config version 3",
			Sources: []fleet.SourceStatus{ok}},
			want: []string{"its last config pull was refused, so it runs config v4: refusing config version 3"}, failingFor: threshold},
		{name: "no sources", st: fleet.WriterStatus{}, want: []string{"its heartbeat lists no sources"}, failingFor: threshold},
		{name: "a clock 30 days ahead of S3's", st: fleet.WriterStatus{UpdatedAt: now.Add(30 * 24 * time.Hour), StoredAt: now,
			Sources: []fleet.SourceStatus{ok}},
			want: []string{"its clock is 30d ahead of S3's"}, failingFor: threshold},
		{name: "a clock a minute ahead: within tolerance", st: fleet.WriterStatus{UpdatedAt: now.Add(time.Minute), StoredAt: now,
			Sources: []fleet.SourceStatus{ok}}},
		{name: "every problem at once", st: fleet.WriterStatus{ConfigError: "refused", UpdatedAt: now.Add(time.Hour), StoredAt: now,
			Sources: []fleet.SourceStatus{{Path: "/a", LastError: "e", LastSuccess: now.Add(-48 * time.Hour)}}},
			want:       []string{"config pull was refused", "source /a has had no successful backup for 2d", "its clock is 1h ahead"},
			failingFor: 48 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, failingFor := writerProblems(tc.st, now, threshold)
			assert.Len(t, got, len(tc.want), "%v", got)
			for i, w := range tc.want {
				if i < len(got) {
					assert.Contains(t, got[i], w)
				}
			}
			assert.Equal(t, tc.failingFor, failingFor)
		})
	}
}

// TestRenderFleetTable_ClockSkew pins #1418 in fleet status: AGE is from the
// earlier of updated_at and when S3 stored the heartbeat, and a writer whose
// clock ran ahead is HEALTHY NO with the skew as its LAST ERROR.
func TestRenderFleetTable_ClockSkew(t *testing.T) {
	stored := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	now := stored.Add(3 * time.Hour)
	ok := []fleet.SourceStatus{{Path: "/d", OK: true}}
	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := renderFleetTable(cmd, "s3://b/nas", []fleet.WriterStatus{
		{WriterID: "fast", UpdatedAt: stored.Add(30 * 24 * time.Hour), StoredAt: stored, Sources: ok},
		{WriterID: "fine", UpdatedAt: stored.Add(-time.Second), StoredAt: stored, Sources: ok},
	}, nil, now, 4*time.Hour) // over their 3h age: neither is stale (#2207), which this test isn't about
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out.String(), "\n")
	if len(lines) < 3 {
		t.Fatalf("table:\n%s", out.String())
	}
	fast, fine := strings.Fields(lines[1]), strings.Fields(lines[2])
	assert.Equal(t, []string{"fast", "-", "-", "-", "-", "3h", "NO", "1", "-", "-", "its", "clock", "is", "30d", "ahead"}, fast[:15], lines[1])
	assert.Equal(t, []string{"fine", "-", "-", "-", "-", "3h", "yes", "1", "-", "-", "-"}, fine, lines[2])
}
