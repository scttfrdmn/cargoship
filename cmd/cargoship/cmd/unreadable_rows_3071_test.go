package cmd

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUnreadableRows_AnIDReadFromS3StaysOnItsLine pins #3071's first half.
// balance, dataset prune, list, versions and the version a restore or a
// browse picks, and lifecycle's tagging name the uploads whose manifests
// they couldn't read, and the uploads that read a vacated chunk, by IDs read
// from a listing or a manifest, which anyone who may store objects under the
// prefix can plant with a newline in them. Each is written on the line that
// names it, as #3054's delete writes its own: escaped in a warning on a
// terminal-safe stderr and in an error, which stderr, always filtered,
// shows, and as it is on a writer that isn't.
func TestUnreadableRows_AnIDReadFromS3StaysOnItsLine(t *testing.T) {
	id := func(p string) string { return p + "-" + fakeRow2879 }
	esc := func(p string) string { return p + "-" + escaped2879 }
	unreadable := []unreadableManifest{{UploadID: id("bad"), Err: errors.New("read " + fakeRow2879)}}
	summary := esc("bad") + " (read " + escaped2879 + ")"

	warnings := []struct {
		site  string
		print func(w io.Writer)
		rows  []string // as a terminal-safe stderr shows them
	}{
		{"balance's vacated chunks, with a manifest it can't read", func(w io.Writer) {
			_, warning := vacatedChunksToDelete(w, []string{"ds/uploads/u1/files/a"}, nil, unreadable, nil, "u1", "ds")
			_, _ = io.WriteString(w, "Warning: "+warning+"\n")
		}, []string{"could not be read (" + summary + "), so"}},
		{"balance's vacated chunks, which another upload reads", func(w io.Writer) {
			holder := &manifest.Manifest{UploadID: id("v2"), DatasetID: "u1", Prefix: "ds",
				Files: []manifest.FileEntry{{Path: "base", S3Key: "ds/uploads/u1/files/base"}}}
			_, warning := vacatedChunksToDelete(w, []string{"ds/uploads/u1/files/base"}, []*manifest.Manifest{holder}, nil,
				nil, "u1", "ds")
			_, _ = io.WriteString(w, "Warning: "+warning+"\n")
		}, []string{"upload(s) " + esc("v2") + " still read"}},
		{"dataset versions' warning", func(w io.Writer) { warnVersionsUnreadable(w, unreadable) },
			[]string{"missing below: " + summary + "\n"}},
		{"a version named, read beside one that can't be", func(w io.Writer) {
			_, _ = checkUnreadableSelection(w, unreadable, "ds", true, "with --version",
				&manifest.Manifest{UploadID: id("sel"), VersionOrdinal: 2}, nil)
		}, []string{"could not be read: " + summary + "\n", "(upload " + esc("sel") + "), as named"}},
	}
	for _, tc := range warnings {
		t.Run(tc.site, func(t *testing.T) {
			var out bytes.Buffer
			tw := termsafe.Writer(&out)
			tc.print(tw)
			require.NoError(t, termsafe.Flush(tw))
			assertOneRow2879(t, out.String(), escaped2879, tc.site)
			assert.NotContains(t, out.String(), fakeRow2879, "each ID escaped")
			for _, row := range tc.rows {
				assert.Contains(t, out.String(), row)
			}

			out.Reset()
			tc.print(&out)
			assert.Contains(t, out.String(), fakeRow2879, "a writer that isn't terminal-safe keeps the ID's bytes")
		})
	}

	refusals := []struct {
		site   string
		refuse func() error
		rows   []string // as stderr shows them
	}{
		{"dataset prune's refusal", func() error { return pruneUnreadableError(unreadable) },
			[]string{"determined safely (" + summary + ")"}},
		{"dataset prune's re-listing", func() error { return unreadableDuringPruneError(unreadable, "the delete") },
			[]string{"unreadable during prune (" + summary + "); aborting before the delete"}},
		{"dataset list's refusal", func() error { return listDatasetsUnreadableError(unreadable) },
			[]string{"newest version (" + summary + "); fix"}},
		{"the newest version, beside one that can't be read", func() error {
			_, err := checkUnreadableSelection(io.Discard, unreadable, "ds", false, "with --version",
				&manifest.Manifest{UploadID: "v1", VersionOrdinal: 1}, nil)
			return err
		}, []string{"its newest version (" + summary + "); fix"}},
		{"a version named that wasn't found", func() error {
			_, err := checkUnreadableSelection(io.Discard, unreadable, "ds", true, "with --version", nil,
				errors.New(`dataset "ds" has no version 4`))
			return err
		}, []string{"it may be one of them (" + summary + ")"}},
		{"lifecycle's tagging", func() error { return tagExistingError(&tagExistingReport{}, unreadable) },
			[]string{"were not tagged: " + summary}},
	}
	for _, tc := range refusals {
		t.Run(tc.site, func(t *testing.T) {
			err := func() error {
				defer termsafe.Filter(os.Stderr)()
				return tc.refuse()
			}()
			require.Error(t, err)
			msg := err.Error()
			assertOneRow2879(t, msg, escaped2879, tc.site)
			assert.NotContains(t, msg, fakeRow2879, "each ID escaped")
			for _, row := range tc.rows {
				assert.Contains(t, msg, row)
			}
			assert.Contains(t, tc.refuse().Error(), fakeRow2879, "an unfiltered stderr keeps the ID's bytes")
		})
	}
}
