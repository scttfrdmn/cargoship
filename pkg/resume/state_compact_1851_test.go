package resume

import (
	"bytes"
	"io"
	"os"
	"testing"
	"time"
)

// TestSaveState_IsCompact pins the encoding half of #1851: a run saves its
// state every 30 s, and indented, each access record of an --auto-tier
// upload took a line of its own, about 10 bytes a file more. The state is
// written as compact JSON, and loads back the same.
func TestSaveState_IsCompact(t *testing.T) {
	state := &UploadState{UploadID: "20261207-compact1851", StartTime: time.Now(), Bucket: "b",
		Settings: &UploadSettings{Tier: &TierSettings{HotDays: 30, AccessRecords: map[string]string{
			"a.dat": "1700000000 1600000000123456789 3 16777232:9", "d/b.dat": "1700000001 1600000000 4 16777232:10",
		}}}}
	if err := SaveState(state); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = RemoveStateAsAsked(state.UploadID, io.Discard) })
	dir, err := GetStateDir()
	if err != nil {
		t.Fatal(err)
	}
	path, err := statePath(dir, state.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // the test's own state file
	if err != nil {
		t.Fatal(err)
	}
	if bytes.ContainsAny(data, "\n\t") || bytes.Contains(data, []byte(`": `)) {
		t.Fatalf("the state file is indented:\n%s", data)
	}
	got, err := LoadState(state.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Settings == nil || got.Settings.Tier == nil || len(got.Settings.Tier.AccessRecords) != 2 ||
		got.Settings.Tier.AccessRecords["d/b.dat"] != "1700000001 1600000000 4 16777232:10" {
		t.Fatalf("loaded %+v", got.Settings)
	}
}
