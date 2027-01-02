package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

func newTestDashboard() *Dashboard {
	return NewDashboard(context.Background(), nil, nil, nil, nil, "", DashboardOverview, time.Second, nil)
}

// fakeInventory / fakeAnalyzer are in-memory providers for the S3-backed views.
type fakeInventory struct {
	manifests []ManifestSummary
	err       error
}

func (f fakeInventory) ListManifests(context.Context) ([]ManifestSummary, error) {
	return f.manifests, f.err
}

type fakeAnalyzer struct {
	result *AnalyzeResult
	err    error
}

func (f fakeAnalyzer) Analyze(context.Context) (*AnalyzeResult, error) { return f.result, f.err }

type fakeFleet struct {
	writers []WriterSummary
	err     error
}

func (f fakeFleet) ListWriters(context.Context) ([]WriterSummary, error) { return f.writers, f.err }

// TestDashboard_UpdateSwitchesViews checks the real key handling: number keys and
// tab move between the three views.
func TestDashboard_UpdateSwitchesViews(t *testing.T) {
	d := newTestDashboard()
	key := func(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

	if m, _ := d.Update(key("2")); m.(*Dashboard).currentView != DashboardCosts {
		t.Errorf("key 2 should select Costs, got %v", m.(*Dashboard).currentView)
	}
	if m, _ := d.Update(key("3")); m.(*Dashboard).currentView != DashboardUploads {
		t.Errorf("key 3 should select Uploads, got %v", m.(*Dashboard).currentView)
	}
	// tab wraps Uploads → Overview.
	if m, _ := d.Update(tea.KeyMsg{Type: tea.KeyTab}); m.(*Dashboard).currentView != DashboardOverview {
		t.Errorf("tab from Uploads should wrap to Overview, got %v", m.(*Dashboard).currentView)
	}
	// q quits.
	if _, cmd := d.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")}); cmd == nil {
		t.Error("q should return a quit command")
	}
}

// TestDashboard_UpdateDataMsg checks that a data snapshot populates the tables via
// the real mappers.
func TestDashboard_UpdateDataMsg(t *testing.T) {
	d := newTestDashboard()
	m, _ := d.Update(dataMsg{
		summary: &cost.CostSummary{TotalCost: 5, ByStorageClass: map[string]float64{"STANDARD": 5}},
		uploads: []*resume.UploadState{{UploadID: "u1", Bucket: "b", Prefix: "p", TotalBytes: 10, CompletedBytes: 5, StartTime: time.Now()}},
	})
	d = m.(*Dashboard)
	if got := len(d.costTable.Rows()); got != 2 { // STANDARD + TOTAL
		t.Errorf("cost rows = %d, want 2", got)
	}
	if got := len(d.uploadTable.Rows()); got != 1 {
		t.Errorf("upload rows = %d, want 1", got)
	}
}

// TestDashboard_CountsTheStatesItCantRead pins #1936's review, N1: a resume
// state file that can't be read isn't one of the dashboard's uploads, and
// ListStates no longer prints it over the screen (#1906), so the Uploads
// view counts it, and names the command that lists it.
func TestDashboard_CountsTheStatesItCantRead(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := resume.SaveState(&resume.UploadState{UploadID: "dash-1906-good", Bucket: "b", StartTime: time.Now(),
		Settings: &resume.UploadSettings{}}); err != nil {
		t.Fatal(err)
	}
	dir, err := resume.GetStateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dash-1906-bad"+resume.StateFileExtension), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	d := newTestDashboard()
	d.Update(d.fetch()())
	d.currentView = DashboardUploads
	out := d.View()
	if !strings.Contains(out, "1 unreadable resume state; see `cargoship resume list`") {
		t.Errorf("the Uploads view counts the state it can't read:\n%s", out)
	}
	if got := len(d.uploadTable.Rows()); got != 1 {
		t.Errorf("upload rows = %d, want the one it can read", got)
	}

	d.Update(dataMsg{})
	if strings.Contains(d.View(), "unreadable") {
		t.Error("with none, it says nothing of them")
	}
}

// TestDashboard_LabelsTheStatesTheFloorRefusedByTheFloor pins #3166 review
// round 3: a resume state the format floor refused, as a release before
// v0.58.0 saved it or a later release, was counted as one that can't be
// read. The Uploads view labels each by the floor now, and counts only the
// rest as unreadable.
func TestDashboard_LabelsTheStatesTheFloorRefusedByTheFloor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := resume.SaveState(&resume.UploadState{UploadID: "dash-3166-good", Bucket: "b", StartTime: time.Now(),
		Settings: &resume.UploadSettings{}}); err != nil {
		t.Fatal(err)
	}
	dir, err := resume.GetStateDir()
	if err != nil {
		t.Fatal(err)
	}
	for id, body := range map[string]string{
		"dash-3166-below": `{"upload_id":"dash-3166-below","bucket":"b"}`,
		"dash-3166-newer": `{"format_floor":"v0.59","upload_id":"dash-3166-newer","bucket":"b"}`,
		"dash-3166-bad":   "{not json",
	} {
		if err := os.WriteFile(filepath.Join(dir, id+resume.StateFileExtension), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	d := newTestDashboard()
	d.Update(d.fetch()())
	d.currentView = DashboardUploads
	out := d.View()
	for _, want := range []string{
		"1 resume state written by a release before v0.58.0 (upload dash-3166-below); `cargoship resume clean <id>` " +
			"removes it",
		"1 resume state written by a later release; upgrade cargoship to read it",
		"1 unreadable resume state; see `cargoship resume list`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the Uploads view says %q:\n%s", want, out)
		}
	}
	if got := len(d.uploadTable.Rows()); got != 1 {
		t.Errorf("upload rows = %d, want the one it can read", got)
	}
}

// TestDashboard_ViewHonestWhenEmpty confirms the View surfaces honest empty/
// unavailable states rather than fabricated numbers (nil cost provider, no data).
func TestDashboard_ViewHonestWhenEmpty(t *testing.T) {
	d := newTestDashboard()
	d.Update(dataMsg{}) // no data
	d.currentView = DashboardCosts
	if out := d.View(); !strings.Contains(out, "unavailable") {
		t.Errorf("Costs view with nil provider should say unavailable, got:\n%s", out)
	}
	d.currentView = DashboardUploads
	if out := d.View(); !strings.Contains(out, "no in-progress uploads") {
		t.Errorf("Uploads view with no data should say none, got:\n%s", out)
	}
}

// TestCostRows_Real maps a real cost summary into rows (per storage class + total).
func TestCostRows_Real(t *testing.T) {
	rows := costRows(&cost.CostSummary{
		TotalCost:      12.50,
		ByStorageClass: map[string]float64{"GLACIER": 2.50, "STANDARD": 10.00},
	})
	// 2 classes (sorted) + TOTAL.
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	if rows[0][0] != "GLACIER" || rows[1][0] != "STANDARD" {
		t.Errorf("classes not sorted: %v, %v", rows[0][0], rows[1][0])
	}
	if rows[2][0] != "TOTAL" || rows[2][1] != "$12.50" {
		t.Errorf("total row = %v, want [TOTAL $12.50]", rows[2])
	}
}

// TestCostRows_EmptyIsHonest guards the anti-theater property: no data yields a
// truthful "no data" row, never a fabricated figure.
func TestCostRows_EmptyIsHonest(t *testing.T) {
	for _, s := range []*cost.CostSummary{nil, {ByStorageClass: map[string]float64{}}} {
		rows := costRows(s)
		if len(rows) != 1 {
			t.Fatalf("empty summary should yield 1 row, got %d", len(rows))
		}
		if rows[0][0] == "" || rows[0][1] != "" {
			t.Errorf("empty row should be an honest label with no cost, got %v", rows[0])
		}
	}
}

// TestUploadRows_Real maps in-progress upload states into rows with real fields.
func TestUploadRows_Real(t *testing.T) {
	states := []*resume.UploadState{{
		UploadID:       "20260101-abc",
		SourceDir:      "/data/src",
		Bucket:         "bucket",
		Prefix:         "prefix",
		TotalBytes:     1000,
		CompletedBytes: 250,
		StartTime:      time.Now().Add(-90 * time.Second),
	}}
	rows := uploadRows(states)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	r := rows[0]
	if r[0] != "20260101-abc" || r[1] != "/data/src" || r[2] != "s3://bucket/prefix" {
		t.Errorf("fields not mapped: %v", r)
	}
	if r[3] != "25%" {
		t.Errorf("progress = %q, want 25%%", r[3])
	}
}

// TestUploadRows_EmptyIsHonest: no uploads → a truthful "none" row.
func TestUploadRows_EmptyIsHonest(t *testing.T) {
	rows := uploadRows(nil)
	if len(rows) != 1 || rows[0][0] == "" {
		t.Fatalf("empty uploads should yield one honest row, got %v", rows)
	}
}

// TestDashboard_S3TabsOnlyWithTarget: the Inventory/Analyze tabs (and keys 4/5)
// appear only when a bucket-backed provider is configured (#449).
func TestDashboard_S3TabsOnlyWithTarget(t *testing.T) {
	// No providers → three tabs, keys 4/5 are no-ops.
	d := newTestDashboard()
	if len(d.tabs) != 3 {
		t.Fatalf("no target should give 3 tabs, got %d", len(d.tabs))
	}
	if m, _ := d.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("4")}); m.(*Dashboard).currentView != DashboardOverview {
		t.Error("key 4 without a target should be a no-op")
	}
	if m, _ := d.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("6")}); m.(*Dashboard).currentView != DashboardOverview {
		t.Error("key 6 without a fleet provider should be a no-op")
	}

	// With providers → six tabs; key 4 selects Inventory, key 6 selects Fleet.
	dd := NewDashboard(context.Background(), nil, fakeInventory{}, fakeAnalyzer{}, fakeFleet{}, "s3://b/p", DashboardOverview, time.Second, nil)
	if len(dd.tabs) != 6 {
		t.Fatalf("a target should give 6 tabs, got %d", len(dd.tabs))
	}
	if m, _ := dd.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("4")}); m.(*Dashboard).currentView != DashboardInventory {
		t.Error("key 4 with a target should select Inventory")
	}
	if m, _ := dd.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("6")}); m.(*Dashboard).currentView != DashboardFleet {
		t.Error("key 6 with a fleet provider should select Fleet")
	}
}

// TestFleetRows maps writer summaries and stays honest when empty (#615).
func TestFleetRows(t *testing.T) {
	now := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	rows := fleetRows([]WriterSummary{
		{WriterID: "lab-nas-1", Hostname: "nas", Healthy: true, Sources: 2, ConfigVersion: 5, UpdatedAt: now.Add(-90 * time.Second)},
		// #1613 review: LastError is fleet status's LAST ERROR, which has the
		// config_error unless a source is failing. The row showed the
		// config_error ahead of the failing source.
		{WriterID: "lab-nas-2", Hostname: "nas2", Healthy: false, Sources: 1, ConfigVersion: 3,
			LastError: "open /data: permission denied", UpdatedAt: now.Add(-3 * time.Hour)},
		{WriterID: "lab-nas-3", Healthy: false, Sources: 1,
			LastError: "config pull refused, running config v3: bad sig", UpdatedAt: now},
	}, now)
	if len(rows) != 3 {
		t.Fatalf("want 3 rows, got %d", len(rows))
	}
	// Columns: Writer, Host, Age, Healthy, Src, Version, Cfg, Status.
	if rows[0][0] != "lab-nas-1" || rows[0][2] != "1m" || rows[0][3] != "yes" || rows[0][6] != "v5" || rows[0][7] != "-" {
		t.Errorf("healthy row not mapped: %v", rows[0])
	}
	if rows[1][3] != "NO" || rows[1][2] != "3h" || rows[1][7] != "open /data: permission denied" {
		t.Errorf("unhealthy row doesn't show its last error: %v", rows[1])
	}
	if rows[2][7] != "config pull refused, running config v3: bad sig" {
		t.Errorf("stale-config row doesn't show its last error: %v", rows[2])
	}
	empty := fleetRows(nil, now)
	if len(empty) != 1 || empty[0][0] == "" || empty[0][3] != "" {
		t.Fatalf("empty fleet should be one honest row, got %v", empty)
	}
}

// TestDashboard_FleetDataMsg feeds heartbeats via dataMsg and checks the table + view.
func TestDashboard_FleetDataMsg(t *testing.T) {
	d := NewDashboard(context.Background(), nil, fakeInventory{}, fakeAnalyzer{}, fakeFleet{}, "s3://b/p", DashboardFleet, time.Second, nil)
	d.Update(dataMsg{writers: []WriterSummary{
		{WriterID: "w1", Hostname: "h1", Healthy: true, Sources: 1, UpdatedAt: time.Now()},
	}})
	if got := len(d.fleetTable.Rows()); got != 1 {
		t.Fatalf("fleet table should have 1 row, got %d", got)
	}
	if out := d.View(); !strings.Contains(out, "w1") || !strings.Contains(out, "Fleet — writers reporting") {
		t.Errorf("Fleet view should show the writer, got:\n%s", out)
	}
}

// TestDashboard_InventoryRows maps completed-upload summaries and stays honest when empty.
func TestInventoryRows(t *testing.T) {
	// Columns: UploadID, Dataset, Ver, Source, Files, Size, Created (#603).
	rows := inventoryRows([]ManifestSummary{
		{UploadID: "20260101-b", DatasetID: "20260101-a", Version: 2, Source: "/data", Files: 1234, Bytes: 5 << 20, Created: time.Now()},
	})
	if len(rows) != 1 || rows[0][0] != "20260101-b" || rows[0][1] != "20260101-a" || rows[0][2] != "v2" || rows[0][4] != "1234" {
		t.Fatalf("inventory row not mapped (dataset/version columns): %v", rows)
	}
	// A legacy upload with no recorded ordinal shows "—" in the Ver column.
	legacy := inventoryRows([]ManifestSummary{{UploadID: "old", DatasetID: "old", Version: 0}})
	if legacy[0][2] != "—" {
		t.Fatalf("legacy version should render as em dash, got %q", legacy[0][2])
	}
	empty := inventoryRows(nil)
	if len(empty) != 1 || empty[0][0] == "" || empty[0][4] != "" {
		t.Fatalf("empty inventory should be one honest row, got %v", empty)
	}
}

// TestDashboard_AnalyzeOnDemand: pressing 'a' runs the analyzer and the result renders.
func TestDashboard_AnalyzeOnDemand(t *testing.T) {
	an := fakeAnalyzer{result: &AnalyzeResult{Objects: 100, Bytes: 2 << 20, CurrentMonthly: 3, ProjectedMonthly: 1, Savings: 2}}
	d := NewDashboard(context.Background(), nil, fakeInventory{}, an, fakeFleet{}, "s3://b/p", DashboardAnalyze, time.Second, nil)

	// Before analyzing: honest "press a" prompt, no fabricated numbers.
	if out := d.View(); !strings.Contains(out, "press a to analyze") {
		t.Errorf("Analyze view should prompt before running, got:\n%s", out)
	}
	// Press 'a' → returns the analyze command; run it and feed the message back.
	m, cmd := d.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	d = m.(*Dashboard)
	if cmd == nil {
		t.Fatal("'a' should trigger an analyze command")
	}
	d.Update(cmd()) // execute the command, deliver analyzeMsg
	if d.analysis == nil || d.analysis.Objects != 100 {
		t.Fatalf("analyze result not stored: %+v", d.analysis)
	}
	if out := d.View(); !strings.Contains(out, "Potential savings") {
		t.Errorf("Analyze view should render the result, got:\n%s", out)
	}
}

// TestBudgetFloat exercises the budget-status accessor's presence/type handling.
func TestBudgetFloat(t *testing.T) {
	m := map[string]interface{}{"current_spend": 4.5, "period_type": "monthly"}
	if v, ok := budgetFloat(m, "current_spend"); !ok || v != 4.5 {
		t.Errorf("current_spend = %v,%v want 4.5,true", v, ok)
	}
	if _, ok := budgetFloat(m, "period_type"); ok {
		t.Error("non-float value should report ok=false")
	}
	if _, ok := budgetFloat(nil, "x"); ok {
		t.Error("nil map should report ok=false")
	}
}
