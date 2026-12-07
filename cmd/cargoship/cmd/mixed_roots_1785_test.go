package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDownloadAllowMixedRoots_CoversASelection (#1785): since #1735 download
// refuses a selection with a file outside the version's source root, not
// only a download of every file, and --allow-mixed-roots lets either
// through. Its help began "Download every file of a version …".
func TestDownloadAllowMixedRoots_CoversASelection(t *testing.T) {
	f := NewDownloadCmd().Flags().Lookup("allow-mixed-roots")
	require.NotNil(t, f)
	assert.NotContains(t, f.Usage, "every file")
	assert.Contains(t, f.Usage, "Download files of a version")
}

// TestRefuseMixedRoot_AUNCRootInEitherSpelling (#1833 review): a Windows
// writer has recorded a UNC root in slash form since v0.45.0 (#1047), so an
// `upload --incremental --prev-manifest` of a manifest from before then
// builds on `\\srv\share\data` or `//srv/share/data`, one root. A POSIX
// root of the same letters is another. A ghostship writer on POSIX recorded
// a root configured as `//srv/share/data` so before v0.52.0, with its files
// cleaned, and that is /srv/share/data (#1833 round 3). here is the upload's
// root as filepath.Abs gives it: a Windows UNC root spelled with `\`.
func TestRefuseMixedRoot_AUNCRootInEitherSpelling(t *testing.T) {
	for _, c := range []struct {
		prev, file, here string
		mixed            bool
	}{
		{`\\srv\share\data`, `\\srv\share\data\x.txt`, `\\srv\share\data`, false},
		{"//srv/share/data", "//srv/share/data/x.txt", `\\srv\share\data`, false},
		{"/srv/share/data", "/srv/share/data/x.txt", `\\srv\share\data`, true},
		{"//srv/share/data", "//srv/share/data/x.txt", "/srv/share/data", true},
		{"//srv/share/data", "/srv/share/data/x.txt", "/srv/share/data", false},
	} {
		prev := &manifest.Manifest{UploadID: "u1", SourcePath: c.prev,
			Files: []manifest.FileEntry{{Path: c.file, S3Key: "uploads/u1/files/x.txt"}}}
		err := refuseMixedRoot(io.Discard, prev, c.here, mixedRootsRuleOf(false), incrementalWay{}) // #1827: a rule and a way
		if c.mixed {
			assert.True(t, errors.Is(err, ErrUsage), "%q on %q: %v", c.here, c.prev, err)
		} else {
			assert.NoError(t, err, "%q on %q", c.here, c.prev)
		}
	}
}

// TestMixedRootsOutsideRefusal_HasATroubleshootingRow (#1785): the refusal
// download and dvc export give for files outside a version's source root
// (#1735) has its own troubleshooting row. The page only said download
// refuses "the same way" as restore, whose message differs.
func TestMixedRootsOutsideRefusal_HasATroubleshootingRow(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "reference", "troubleshooting.md"))
	require.NoError(t, err)
	sel := manifest.OutsideRoot{SourcePath: "/B", Files: 2, First: "/A/x.txt"}
	for _, c := range []struct{ verb, what, said, row string }{
		{"download", "the files selected", "refusing to download upload u1: 2 of the files selected are outside the source root its version records",
			"`refusing to download upload …: N of the files selected are outside the source root its version records …`"},
		{"export", "its files", "refusing to export upload u1: 2 of its files are outside the source root its version records",
			"`refusing to export upload …: N of its files are outside the source root its version records …`"},
	} {
		err := mixedRoots{}.outsideRefusal(c.verb, "u1", c.what, sel, "hint")
		require.Error(t, err)
		assert.Contains(t, err.Error(), c.said, "the row quotes the message")
		assert.Contains(t, string(page), c.row)
	}
}
