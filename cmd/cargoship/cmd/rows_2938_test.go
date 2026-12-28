package cmd

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRootNotes_ANewlineInANameStaysInItsRow pins #2938, the rows #2915
// (#2879) didn't reach: #1713's warning of a chain of two source roots, and
// of a file outside the root a version records, and #2017's note and
// restore plan of a file under two spellings of a Windows root, printed each
// name as it is, so a newline in one faked a row of its own. Each is now
// written on one line, escaped, where the output is terminal-safe (stderr,
// and stdout on a terminal), and as it is to piped stdout, which is data
// (#2815).
func TestRootNotes_ANewlineInANameStaysInItsRow(t *testing.T) {
	mod := time.Date(2026, time.March, 1, 10, 0, 0, 0, time.UTC)
	copies := manifest.CopiesUnderRootSpellings(&manifest.Manifest{SourcePath: `C:\Data`, Files: []manifest.FileEntry{
		{Path: `C:\Data\` + fakeRow2879, Size: 4, ModTime: mod, Checksum: "s1", S3Key: "k1"},
		{Path: `c:\data\` + fakeRow2879, Size: 4, ModTime: mod, Checksum: "s2", S3Key: "k2"},
	}})
	require.Len(t, copies, 1)

	for _, tc := range []struct {
		site  string
		print func(w io.Writer)
	}{
		{"the mixed-roots warning's root rows", func(w io.Writer) {
			mr := mixedRoots{roots: []manifest.ChainRoot{
				{SourcePath: "/b", UploadIDs: []string{"u2"}},
				{SourcePath: "/" + fakeRow2879, UploadIDs: []string{"u1"}},
			}}
			_, _ = io.WriteString(w, mr.warning(w, "u2"))
		}},
		{"the mixed-roots warning's first file outside the root", func(w io.Writer) {
			mr := mixedRoots{outside: manifest.OutsideRoot{SourcePath: "/r", Files: 2, First: "/elsewhere/" + fakeRow2879}}
			_, _ = io.WriteString(w, mr.warning(w, "u1"))
		}},
		{"the root-spelling copies note", func(w io.Writer) {
			_, _ = io.WriteString(w, spelledCopiesNote(w, "u1", copies))
		}},
		{"a restore plan's copies left out", func(w io.Writer) {
			copiesPlan{leftOut: []string{`C:\Data\` + fakeRow2879 + `: left out for c:\data\x.txt, which --keep-copy names`}}.print(w)
		}},
	} {
		t.Run(tc.site, func(t *testing.T) {
			var out bytes.Buffer
			tc.print(termsafe.Writer(&out))
			assertOneRow2879(t, out.String(), escaped2879, tc.site)

			out.Reset()
			tc.print(&out)
			assert.Contains(t, out.String(), fakeRow2879, "piped stdout keeps the name's bytes")
		})
	}
}
