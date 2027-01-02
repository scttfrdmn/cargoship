package cmd

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// fleetTableCells splits a rendered fleet status table into rows of cells.
// tabwriter pads with at least two spaces, and no cell here contains two
// spaces in a row, so a run of two or more spaces separates cells.
func fleetTableCells(t *testing.T, s string) [][]string {
	t.Helper()
	sep := regexp.MustCompile(`\s{2,}`)
	var rows [][]string
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		rows = append(rows, sep.Split(strings.TrimSpace(line), -1))
	}
	return rows
}

// TestRenderFleetTable_VersionAndConfig: fleet status shows each writer's
// cargoship version and the config version it runs (#706), both already in
// the heartbeat, so a fleet running an old release, or a config rollout that
// didn't land, shows up. A writer with no usable heartbeat (#1342) has a dash
// in both. #1907: UNFINISHED counts the uploads of failed cycles whose states
// the agent retired: the heartbeat's count, which may be more than it names.
// #1924 review round 2: HELD counts the failed cycles' states the agent
// holds, and is "-" for an agent that doesn't report them: it showed 0, which
// it never said. #3171: UNFINISHED is a plain count, 0 for a heartbeat that
// doesn't state it. The heartbeats are decoded from what agents write.
func TestRenderFleetTable_VersionAndConfig(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	heartbeat := func(s string) fleet.WriterStatus {
		t.Helper()
		var st fleet.WriterStatus
		if err := json.Unmarshal([]byte(s), &st); err != nil {
			t.Fatalf("heartbeat %s: %v", s, err)
		}
		return st
	}
	statuses := []fleet.WriterStatus{
		heartbeat(`{"writer_id":"nas-old","hostname":"old.local","cargoship_version":"0.47.1","config_version":6,` +
			`"updated_at":"2026-12-03T11:58:00Z","sources":[{"path":"/data","ok":true}]}`),
		heartbeat(`{"writer_id":"nas-new","hostname":"new.local","cargoship_version":"0.52.0","config_version":7,` +
			`"updated_at":"2026-12-03T11:59:00Z","sources":[{"path":"/data","ok":true}],` +
			`"unfinished_uploads":["20261203-b","20261203-a"],"unfinished_upload_count":120,"failed_cycle_states":2}`),
		heartbeat(`{"writer_id":"nas-none","hostname":"none.local","cargoship_version":"0.52.0","config_version":7,` +
			`"updated_at":"2026-12-03T11:59:00Z","sources":[{"path":"/data","ok":true}],` +
			`"unfinished_upload_count":0,"failed_cycle_states":0}`),
		// Flag mode: no fleet config, so no config version. It names an
		// upload without counting them.
		heartbeat(`{"writer_id":"nas-flags","hostname":"flags.local","cargoship_version":"0.52.0",` +
			`"updated_at":"2026-12-03T11:59:00Z","sources":[{"path":"/data","ok":false,"last_error":"disk gone"}],` +
			`"unfinished_uploads":["20261203-c"]}`),
	}
	silent := []fleet.SilentWriter{{WriterID: "nas-silent", LastActivity: now.Add(-time.Minute)}}

	cmd := NewFleetCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := renderFleetTable(cmd, "s3://b/p", statuses, silent, now, fleet.DefaultStaleThreshold); err != nil {
		t.Fatalf("renderFleetTable: %v", err)
	}
	rows := fleetTableCells(t, out.String())

	wantHeader := []string{"WRITER", "HOST", "INSTANCE", "VERSION", "CONFIG", "AGE", "HEALTHY", "SOURCES", "UNFINISHED", "HELD", "LAST ERROR"}
	if strings.Join(rows[0], "|") != strings.Join(wantHeader, "|") {
		t.Fatalf("header = %q, want %q\n%s", rows[0], wantHeader, out.String())
	}
	want := map[string][]string{
		"nas-old":    {"nas-old", "old.local", "-", "0.47.1", "v6", "2m", "yes", "1", "0", "-", "-"},
		"nas-new":    {"nas-new", "new.local", "-", "0.52.0", "v7", "1m", "yes", "1", "120", "2", "-"},
		"nas-none":   {"nas-none", "none.local", "-", "0.52.0", "v7", "1m", "yes", "1", "0", "0", "-"},
		"nas-flags":  {"nas-flags", "flags.local", "-", "0.52.0", "-", "1m", "NO", "1", "1", "-", "disk gone"},
		"nas-silent": {"nas-silent", "-", "-", "-", "-", "-", "NO", "-", "-", "-", "no heartbeat, no backup completed yet, newest object written 1m ago"},
	}
	if len(rows) != 1+len(want) {
		t.Fatalf("want %d writer rows, got %d:\n%s", len(want), len(rows)-1, out.String())
	}
	for _, row := range rows[1:] {
		w, ok := want[row[0]]
		if !ok {
			t.Errorf("unexpected row %q", row)
			continue
		}
		if strings.Join(row, "|") != strings.Join(w, "|") {
			t.Errorf("row %s = %q, want %q", row[0], row, w)
		}
	}
}

// TestWriteEmptyFleetHint: the hint goes under the table, or to stderr with
// --json, and only when nothing was listed and nothing was unreadable (#706).
func TestWriteEmptyFleetHint(t *testing.T) {
	const want = "cargoship fleet status s3://bkt\n"
	for _, tc := range []struct {
		name             string
		asJSON           bool
		prefix           string
		listed           int
		unreadable       bool
		wantOut, wantErr bool
	}{
		{name: "table, empty base", prefix: "base", wantOut: true},
		{name: "json, empty base", asJSON: true, prefix: "base", wantErr: true},
		{name: "writers listed", prefix: "base", listed: 2},
		{name: "heartbeats unreadable", prefix: "base", unreadable: true},
		{name: "bucket root", prefix: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewFleetCmd()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			writeEmptyFleetHint(cmd, tc.asJSON, "bkt", tc.prefix, tc.listed, tc.unreadable)
			if got := strings.Contains(out.String(), want); got != tc.wantOut {
				t.Errorf("stdout = %q, want hint: %v", out.String(), tc.wantOut)
			}
			if got := strings.Contains(errOut.String(), want); got != tc.wantErr {
				t.Errorf("stderr = %q, want hint: %v", errOut.String(), tc.wantErr)
			}
		})
	}
}

// TestBucketRootHint: suggested only below the bucket root (#706).
func TestBucketRootHint(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		want   bool
	}{
		{"", false},
		{"/", false},
		{"fleet-base", true},
		{"a/b/", true},
	} {
		got := bucketRootHint("bkt", tc.prefix, "status")
		if (got != "") != tc.want {
			t.Errorf("bucketRootHint(%q) = %q, want hint: %v", tc.prefix, got, tc.want)
		}
		if tc.want && !strings.Contains(got, "cargoship fleet status s3://bkt\n") {
			t.Errorf("bucketRootHint(%q) = %q, want the bucket-root command", tc.prefix, got)
		}
	}
	// fleet monitor (#1421) suggests rerunning itself.
	if got := bucketRootHint("bkt", "nas", "monitor"); !strings.Contains(got, "To monitor them:\n  cargoship fleet monitor s3://bkt\n") {
		t.Errorf("monitor hint = %q", got)
	}
}
