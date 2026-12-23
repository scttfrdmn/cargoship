package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// evil2815 is a name a manifest, a listing or a heartbeat may hold (#2815):
// ESC's clear screen, the C1 CSI, a bidi override, DEL and a carriage
// return, each of which a terminal acts on rather than shows. A test adds
// BEL, which ends a title-setting OSC.
const evil2815 = "x\x1b[2J\u009b2J\u202eabc\x7f\r"

// escaped2815 is evil2815 as termsafe writes it.
const escaped2815 = `x\x1b[2J\u009b2J\u202eabc\u007f\r`

// assertTerminalSafe2815 checks that view holds none of the characters
// evil2815 acts on the terminal with. lipgloss writes no color to a test's
// output, which isn't a terminal, so the view holds no ESC of its own.
func assertTerminalSafe2815(t *testing.T, view string) {
	t.Helper()
	for _, c := range []string{"\x1b", "\u009b", "\u202e", "\x7f", "\r", "\a"} {
		assert.NotContains(t, view, c)
	}
}

// TestBrowser_ShowsAManifestsNamesAsText pins #2815 in the browse TUI: a
// manifest anyone who may write under the prefix stores names its upload
// ID, file paths, content hashes, DVC stages and git commit, and none of
// them can act on the terminal.
func TestBrowser_ShowsAManifestsNamesAsText(t *testing.T) {
	m := &manifest.Manifest{
		Version:     "2.0",
		UploadID:    "id-" + evil2815,
		TotalFiles:  1,
		GitMetadata: &manifest.GitMetadata{Commit: "\x1b]0;t\a"},
		Files: []manifest.FileEntry{{
			Path:        "notes/" + evil2815 + ".txt",
			Size:        1,
			ModTime:     time.Now(),
			ContentHash: "\x1b[2J\x1b[2J",
			DVCMetadata: &manifest.DVCMetadata{Stage: "st-" + evil2815},
		}},
	}
	bm := NewBrowserModel(m)
	bm.width, bm.height = 400, 40
	bm.list = bm.buildList(bm.allItems())
	bm.activeDVCStage = m.Files[0].DVCMetadata.Stage
	bm.activeGitCommit = m.GitMetadata.Commit
	bm.activeSearch = evil2815
	list := bm.viewList()
	assertTerminalSafe2815(t, list)
	assert.Contains(t, list, "id-"+escaped2815)
	assert.Contains(t, list, "notes/"+escaped2815+".txt")
	assert.Contains(t, list, "dvc:st-"+escaped2815)
	assert.Contains(t, list, "search:"+escaped2815)

	item := fileItem{entry: &m.Files[0], selected: true}
	assertTerminalSafe2815(t, item.Title())
	assertTerminalSafe2815(t, item.Description())
	assert.Contains(t, item.Description(), "stage:st-"+escaped2815)

	bm.selected[m.Files[0].Path] = true
	confirm := bm.viewConfirm()
	assertTerminalSafe2815(t, confirm)
	assert.Contains(t, confirm, "notes/"+escaped2815+".txt")
}

// TestDashboard_ShowsTheNamesItListsAsText pins #2815 in the dashboard: an
// upload ID, dataset, source or destination a manifest or a resume state
// names, a writer's ID, host, version and error from its heartbeat, the
// errors a listing returns, and the price notes are shown as text in every
// view.
func TestDashboard_ShowsTheNamesItListsAsText(t *testing.T) {
	an := fakeAnalyzer{result: &AnalyzeResult{
		Objects: 1, Bytes: 1,
		DiscountsApplied: []string{"d-" + evil2815},
		Prices:           "p-" + evil2815,
		PriceNotes:       []string{"n-" + evil2815},
	}}
	d := NewDashboard(context.Background(), nil, fakeInventory{}, an, fakeFleet{}, "s3://b/"+evil2815, DashboardOverview, time.Second, nil)
	listErr := errors.New("listing s3://b/" + evil2815)
	d.Update(dataMsg{
		uploads: []*resume.UploadState{{
			UploadID: "u-" + evil2815, SourceDir: "/s/" + evil2815,
			Bucket: "b", Prefix: evil2815, StartTime: time.Now(),
		}},
		manifests: []ManifestSummary{{
			UploadID: "m-" + evil2815, DatasetID: "ds-" + evil2815,
			Source: "/src/" + evil2815, Created: time.Now(),
		}},
		invErr: listErr,
		writers: []WriterSummary{{
			WriterID: "w-" + evil2815, Hostname: "h-" + evil2815,
			CargoshipVersion: "v-" + evil2815, LastError: "e-" + evil2815,
			UpdatedAt: time.Now(),
		}},
		fleetErr: listErr,
		err:      listErr,
	})
	d.Update(analyzeMsg{result: an.result})

	for view := DashboardOverview; view <= DashboardFleet; view++ {
		d.currentView = view
		out := d.View()
		assertTerminalSafe2815(t, out)
		switch view {
		case DashboardUploads:
			assert.Contains(t, out, "could not read upload state: listing s3://b/"+escaped2815)
		case DashboardInventory:
			assert.Contains(t, out, "completed uploads in s3://b/"+escaped2815)
			assert.Contains(t, out, "could not list manifests: listing s3://b/"+escaped2815)
		case DashboardAnalyze:
			assert.Contains(t, out, "bucket scan of s3://b/"+escaped2815)
			for _, s := range []string{"d-", "p-", "n-"} {
				assert.Contains(t, out, s+escaped2815)
			}
		case DashboardFleet:
			assert.Contains(t, out, "writers reporting under s3://b/"+escaped2815)
			assert.Contains(t, out, "could not list writers: listing s3://b/"+escaped2815)
		}
	}

	d.Update(analyzeMsg{err: listErr})
	d.currentView = DashboardAnalyze
	out := d.View()
	assertTerminalSafe2815(t, out)
	assert.Contains(t, out, "analysis failed: listing s3://b/"+escaped2815)

	// Each table cell is escaped, before the table cuts it to its width.
	for _, rows := range [][]string{
		d.uploadTable.Rows()[0], d.inventoryTable.Rows()[0], d.fleetTable.Rows()[0],
	} {
		for _, cell := range rows {
			assertTerminalSafe2815(t, cell)
		}
		assert.True(t, strings.Contains(strings.Join(rows, " "), escaped2815), "%q", rows)
	}
}
