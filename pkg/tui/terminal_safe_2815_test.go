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
// a newline that starts what passes for another entry, ESC's clear screen,
// the C1 CSI, a bidi override, DEL, a carriage return and a tab. A terminal
// acts on each, or a TUI draws it as a line of its own, rather than showing
// it. A test adds BEL, which ends a title-setting OSC.
const evil2815 = "x\n  · y\x1b[2J\u009b2J\u202eabc\x7f\r\tz"

// escaped2815 is evil2815 as termsafe.Line writes it, on one line.
const escaped2815 = `x\n  · y\x1b[2J\u009b2J\u202eabc\u007f\r\tz`

// assertTerminalSafe2815 checks that view holds none of the characters
// evil2815 acts on the terminal with. lipgloss writes no color to a test's
// output, which isn't a terminal, so the view holds no ESC of its own.
func assertTerminalSafe2815(t *testing.T, view string) {
	t.Helper()
	for _, c := range []string{"\x1b", "\u009b", "\u202e", "\x7f", "\r", "\a", "\t"} {
		assert.NotContains(t, view, c)
	}
}

// assertSameLines2815 checks that view, drawn with evil2815 planted, has as
// many lines as plain, drawn with a plain name in its place: no planted
// value adds a line, which could pass for another entry or row.
func assertSameLines2815(t *testing.T, plain, view string) {
	t.Helper()
	assert.Equal(t, strings.Count(plain, "\n"), strings.Count(view, "\n"),
		"a planted name drew a line of its own:\n%s", view)
}

// browser2815 is a browser over a manifest that names name as its upload
// ID, a file's path, content hash and DVC stage, and its git commit, with
// the filters set to them and the file selected.
func browser2815(name string) (*BrowserModel, fileItem) {
	m := &manifest.Manifest{
		Version:     "2.0",
		UploadID:    "id-" + name,
		TotalFiles:  1,
		GitMetadata: &manifest.GitMetadata{Commit: name},
		Files: []manifest.FileEntry{{
			Path:        "notes/" + name + ".txt",
			Size:        1,
			ModTime:     time.Now(),
			ContentHash: "\x1b]0;t\a\n",
			DVCMetadata: &manifest.DVCMetadata{Stage: "st-" + name},
		}},
	}
	if name == "plain" {
		m.Files[0].ContentHash = "abcdef"
	}
	bm := NewBrowserModel(m)
	bm.width, bm.height = 400, 40
	bm.list = bm.buildList(bm.allItems())
	bm.activeDVCStage = m.Files[0].DVCMetadata.Stage
	bm.activeGitCommit = m.GitMetadata.Commit
	bm.activeSearch = name
	bm.selected[m.Files[0].Path] = true
	return bm, fileItem{entry: &m.Files[0], selected: true}
}

// TestBrowser_ShowsAManifestsNamesAsText pins #2815 in the browse TUI: a
// manifest anyone who may write under the prefix stores names its upload
// ID, file paths, content hashes, DVC stages and git commit. None of them
// can act on the terminal, nor, with a newline, draw a line of its own: a
// path like a.txt\n  · /home/u/.ssh/authorized_keys showed a second file in
// the restore list the user approves (#2829's review).
func TestBrowser_ShowsAManifestsNamesAsText(t *testing.T) {
	bm, item := browser2815(evil2815)
	plain, _ := browser2815("plain")

	list := bm.viewList()
	assertTerminalSafe2815(t, list)
	assertSameLines2815(t, plain.viewList(), list)
	assert.Contains(t, list, "id-"+escaped2815)
	assert.Contains(t, list, "notes/"+escaped2815+".txt")
	assert.Contains(t, list, "dvc:st-"+escaped2815)
	assert.Contains(t, list, "search:"+escaped2815)
	assert.Contains(t, list, "commit:"+escaped2815[:len(`x\n  · y`)])

	for _, s := range []string{item.Title(), item.Description()} {
		assertTerminalSafe2815(t, s)
		assert.NotContains(t, s, "\n")
	}
	assert.Contains(t, item.Description(), "stage:st-"+escaped2815)

	confirm := bm.viewConfirm()
	assertTerminalSafe2815(t, confirm)
	assertSameLines2815(t, plain.viewConfirm(), confirm)
	assert.Contains(t, confirm, "  · notes/"+escaped2815+".txt\n")
}

// dashboard2815 is a dashboard whose sources name name: the upload ID,
// dataset, source and destination a manifest or a resume state names, a
// writer's ID, host, version and error from its heartbeat, the errors a
// listing returns, the price notes, and the target.
func dashboard2815(name string) *Dashboard {
	an := fakeAnalyzer{result: &AnalyzeResult{
		Objects: 1, Bytes: 1,
		DiscountsApplied: []string{"d-" + name},
		Prices:           "p-" + name,
		PriceNotes:       []string{"n-" + name},
	}}
	d := NewDashboard(context.Background(), nil, fakeInventory{}, an, fakeFleet{}, "s3://b/"+name, DashboardOverview, time.Second, nil)
	listErr := errors.New("listing s3://b/" + name)
	d.Update(dataMsg{
		uploads: []*resume.UploadState{{
			UploadID: "u-" + name, SourceDir: "/s/" + name,
			Bucket: "b", Prefix: name, StartTime: time.Now(),
		}},
		manifests: []ManifestSummary{{
			UploadID: "m-" + name, DatasetID: "ds-" + name,
			Source: "/src/" + name, Created: time.Now(),
		}},
		invErr: listErr,
		writers: []WriterSummary{{
			WriterID: "w-" + name, Hostname: "h-" + name,
			CargoshipVersion: "v-" + name, LastError: "e-" + name,
			UpdatedAt: time.Now(),
		}},
		fleetErr: listErr,
		err:      listErr,
	})
	d.Update(analyzeMsg{result: an.result})
	return d
}

// TestDashboard_ShowsTheNamesItListsAsText pins #2815 in the dashboard:
// each name it lists is shown as text in every view, and none draws a line
// of its own: a heartbeat's error, a resume state's source or a manifest's
// source painted a row that passed for another writer or upload, and an
// error line a line of its own (#2829's review).
func TestDashboard_ShowsTheNamesItListsAsText(t *testing.T) {
	d := dashboard2815(evil2815)
	plain := dashboard2815("plain")

	for view := DashboardOverview; view <= DashboardFleet; view++ {
		d.currentView, plain.currentView = view, view
		out := d.View()
		assertTerminalSafe2815(t, out)
		assertSameLines2815(t, plain.View(), out)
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

	listErr := errors.New("listing s3://b/" + evil2815)
	d.Update(analyzeMsg{err: listErr})
	plain.Update(analyzeMsg{err: errors.New("listing s3://b/plain")})
	d.currentView, plain.currentView = DashboardAnalyze, DashboardAnalyze
	out := d.View()
	assertTerminalSafe2815(t, out)
	assertSameLines2815(t, plain.View(), out)
	assert.Contains(t, out, "analysis failed: listing s3://b/"+escaped2815)

	// Each table cell is escaped, on one line, before the table cuts it to
	// its width.
	for _, rows := range [][]string{
		d.uploadTable.Rows()[0], d.inventoryTable.Rows()[0], d.fleetTable.Rows()[0],
	} {
		for _, cell := range rows {
			assertTerminalSafe2815(t, cell)
			assert.NotContains(t, cell, "\n")
		}
		assert.True(t, strings.Contains(strings.Join(rows, " "), escaped2815), "%q", rows)
	}
}
