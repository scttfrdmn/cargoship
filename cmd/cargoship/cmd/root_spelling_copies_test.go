package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// copies2017 is a version that holds x.txt under two spellings of its
// root, `C:\Data` and `c:\data`, of different bytes when differ, and y.txt
// once.
func copies2017(differ bool) *manifest.Manifest {
	mod := time.Date(2026, time.March, 1, 10, 0, 0, 0, time.UTC)
	other := "s1"
	if differ {
		other = "s2"
	}
	return &manifest.Manifest{SourcePath: `C:\Data`, Files: []manifest.FileEntry{
		{Path: `C:\Data\x.txt`, Size: 4, ModTime: mod, Checksum: "s1", S3Key: "k1"},
		{Path: `c:\data\x.txt`, Size: 4, ModTime: mod, Checksum: other, S3Key: "k2"},
		{Path: `C:\Data\y.txt`, Size: 2, ModTime: mod, Checksum: "s3", S3Key: "k3"},
	}}
}

// TestKeepCopyUsage pins #2017 review round 2's M1: a --keep-copy refusal
// (manifest.ErrKeepCopy) is a usage error, exit 2, however it is wrapped,
// and no other error is made one.
func TestKeepCopyUsage(t *testing.T) {
	bad := fmt.Errorf("restore failed: %w", fmt.Errorf("%w: --keep-copy %q names no copy", manifest.ErrKeepCopy, "c:/x"))
	err := keepCopyUsage(bad)
	assert.ErrorIs(t, err, ErrUsage)
	assert.ErrorIs(t, err, manifest.ErrKeepCopy)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.Equal(t, err, keepCopyUsage(err), "wrapped once")

	for _, other := range []error{nil, manifest.ErrTwoCopies, errors.New("restore failed")} {
		assert.Equal(t, other, keepCopyUsage(other))
	}
}

// TestPlanCopies pins what a restore decides of its copies before it
// requests or writes anything (#2017 review round 2's M2), and what its dry
// run says of them, in text and in --json.
func TestPlanCopies(t *testing.T) {
	all := []string{`C:\Data\x.txt`, `c:\data\x.txt`, `C:\Data\y.txt`}

	plan, err := planCopies(manifest.NewSelectiveExtractor(copies2017(true), nil, 0), all)
	require.NoError(t, err, "the refusal is the plan's")
	require.ErrorIs(t, plan.refusal, manifest.ErrTwoCopies)
	var w bytes.Buffer
	plan.print(&w)
	assert.True(t, strings.HasPrefix(w.String(), "⚠️  Would refuse: 1 file(s) that one version records under two spellings of "+
		"its source root, not recorded as the same bytes"), w.String())
	assert.NotContains(t, w.String(), "refusing to restore")
	out := map[string]any{}
	plan.addTo(out)
	assert.Equal(t, 0, out["copies_left_out"])
	assert.Equal(t, plan.refusalReason(), out["would_refuse"])

	plan, err = planCopies(manifest.NewSelectiveExtractor(copies2017(true), nil, 0).SetKeepCopies([]string{"c:/data/x.txt"}), all)
	require.NoError(t, err)
	require.NoError(t, plan.refusal)
	w.Reset()
	plan.print(&w)
	assert.Equal(t, "⚠️  Would write one copy of each, leaving out 1 copy(ies) of files a version records under two spellings "+
		"of its source root:\n     C:\\Data\\x.txt: left out for c:\\data\\x.txt, which --keep-copy names\n", w.String())
	out = map[string]any{}
	plan.addTo(out)
	assert.Equal(t, map[string]any{"copies_left_out": 1}, out)

	_, err = planCopies(manifest.NewSelectiveExtractor(copies2017(false), nil, 0).SetKeepCopies([]string{"c:/data/nope.txt"}), all)
	assert.ErrorIs(t, err, ErrUsage)
	assert.ErrorIs(t, err, manifest.ErrKeepCopy)

	plan, err = planCopies(manifest.NewSelectiveExtractor(copies2017(false), nil, 0), []string{`C:\Data\y.txt`})
	require.NoError(t, err)
	w.Reset()
	plan.print(&w)
	assert.Empty(t, w.String(), "a restore with no copies says nothing of them")

	many := copiesPlan{}
	for i := range maxListedCopies + 3 {
		many.leftOut = append(many.leftOut, fmt.Sprintf("c%d", i))
	}
	w.Reset()
	many.print(&w)
	assert.Equal(t, maxListedCopies+2, strings.Count(w.String(), "\n"), "capped")
	assert.True(t, strings.HasSuffix(w.String(), "     and 3 more\n"))
}

// TestSpelledCopiesNote pins list's and verify's note (#2017 review round
// 2's M3): one line for each file, capped as #1713's warning is shaped, and
// nothing when there are none; and list --json's root_spelling_copies.
func TestSpelledCopiesNote(t *testing.T) {
	assert.Empty(t, spelledCopiesNote(io.Discard, "u1", nil))

	copies := manifest.CopiesUnderRootSpellings(copies2017(true))
	require.Len(t, copies, 1)
	assert.Equal(t, "⚠️  Upload u1 records 1 file under two spellings of its source root, as a v0.51.1 dataset prune of a chain "+
		"whose root changed case writes a version (#1972):\n     "+copies[0].Note()+"\n", spelledCopiesNote(io.Discard, "u1", copies))
	assert.Equal(t, []spelledCopiesJSON{{Path: "x.txt", Copies: []string{`C:\Data\x.txt`, `c:\data\x.txt`}, RestoreRefused: true}},
		spelledCopiesAsJSON(copies))

	same := manifest.CopiesUnderRootSpellings(copies2017(false))
	assert.Equal(t, []spelledCopiesJSON{{Path: "x.txt", Copies: []string{`C:\Data\x.txt`, `c:\data\x.txt`}, RestoresCopy: `C:\Data\x.txt`}},
		spelledCopiesAsJSON(same))
	assert.Nil(t, spelledCopiesAsJSON(nil), "left out of list --json")

	many := make([]manifest.SpelledCopies, maxListedCopies+2)
	note := spelledCopiesNote(io.Discard, "u1", many)
	assert.Contains(t, note, "records 22 files under")
	assert.True(t, strings.HasSuffix(note, "     and 2 more\n"))
	assert.Equal(t, maxListedCopies+2, strings.Count(note, "\n"))
}
