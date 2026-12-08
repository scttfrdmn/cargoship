package cmd

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// TestKeepCopy_EveryCommandWhoseRestoreRefusesTakesIt pins that each command
// whose restore can refuse with manifest.ErrTwoCopies, which names
// --keep-copy, takes the flag (#1972), as a repeatable path.
func TestKeepCopy_EveryCommandWhoseRestoreRefusesTakesIt(t *testing.T) {
	for name, c := range map[string]*cobra.Command{
		"restore": NewRestoreCmd(), "download": NewDownloadCmd(), "browse": NewBrowseCmd(),
		"restore jobs download": newRestoreJobsDownloadCmd(),
	} {
		f := c.Flags().Lookup("keep-copy")
		if assert.NotNil(t, f, name) {
			assert.Equal(t, "stringArray", f.Value.Type(), "%s: a path may hold a comma", name)
		}
	}
}

// TestPrintCopies pins what a restore says of the copies #1972 leaves out.
func TestPrintCopies(t *testing.T) {
	var w bytes.Buffer
	printCopies(&w, &manifest.RestoreStats{})
	assert.Empty(t, w.String())

	printCopies(&w, &manifest.RestoreStats{CopiesLeftOut: 3, Copies: []string{
		`c:\data\x.txt: left out for C:\Data\x.txt, which holds the same bytes`,
		`c:\data\y.txt: left out for C:\Data\y.txt, which --keep-copy names`,
	}})
	assert.Equal(t, "⚠️  Left out 3 copy(ies) of files a version records under two spellings of its source root, writing one copy of each:\n"+
		"     c:\\data\\x.txt: left out for C:\\Data\\x.txt, which holds the same bytes\n"+
		"     c:\\data\\y.txt: left out for C:\\Data\\y.txt, which --keep-copy names\n"+
		"     and 1 more\n", w.String())
}

// TestJobKeepCopies pins which --keep-copy a job's download passes (#1972):
// its own when it gives any, else the restore's, saved with the job, so the
// two can't name two copies of one file together.
func TestJobKeepCopies(t *testing.T) {
	saved := &restore.Job{KeepCopies: []string{`C:\Data\x.txt`}}
	assert.Equal(t, []string{`C:\Data\x.txt`}, jobKeepCopies(saved, nil))
	assert.Equal(t, []string{`c:\data\x.txt`}, jobKeepCopies(saved, []string{`c:\data\x.txt`}))
	assert.Empty(t, jobKeepCopies(&restore.Job{}, nil))
	require.Equal(t, []string{`c:\data\x.txt`}, jobKeepCopies(&restore.Job{}, []string{`c:\data\x.txt`}))
}
