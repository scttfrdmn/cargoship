package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetPass_AWarnedWriterFailsThePass pins #2327 for --once: a writer
// whose last cycle warned fails the pass, as a stale or unhealthy one does.
func TestFleetPass_AWarnedWriterFailsThePass(t *testing.T) {
	assert.EqualError(t, fleetCheckError(fleetPass{writers: 3, warned: 1}, nil), "fleet check: 1 of 3 writer(s) warned")
}

// TestSourceWarnings: what fleet monitor alerts on for a warned writer is each
// source's warning, with its path, made printable; a note and a config_warning
// aren't among them.
func TestSourceWarnings(t *testing.T) {
	for name, tc := range map[string]struct {
		st   fleet.WriterStatus
		want []string
	}{
		"none": {st: fleet.WriterStatus{Sources: []fleet.SourceStatus{{Path: "/a", OK: true}}}},
		"a note and a config_warning aren't warnings": {st: fleet.WriterStatus{ConfigWarning: "--interval overrides",
			Sources: []fleet.SourceStatus{{Path: "/a", OK: true, Note: "an old cache entry"}}}},
		"each source's": {
			st: fleet.WriterStatus{Sources: []fleet.SourceStatus{
				{Path: "/a", OK: true, Warning: "left out 1 file"},
				{Path: "/b", OK: true},
				{Path: "/c\x1b]0;x\x07", OK: false, Warning: "mixes\ntransfer modes"},
			}},
			want: []string{"source /a: left out 1 file", "source /c]0;x: mixes transfer modes"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, sourceWarnings(tc.st.Sources))
		})
	}
	st := fleet.WriterStatus{ConfigWarning: "--interval 1h overrides the config's scan_interval 15m",
		Sources: []fleet.SourceStatus{{Path: "/a", OK: true, Warning: "left out 1 file"}}}
	assert.Equal(t, "source /a: left out 1 file; config warning: --interval 1h overrides the config's scan_interval 15m",
		healthyWriterWarning(st), "the log line has both")
}
