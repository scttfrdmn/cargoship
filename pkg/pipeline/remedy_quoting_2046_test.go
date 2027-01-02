package pipeline

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/testutil"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

func init() { testutil.ServeShellWords() }

// TestRemedies_ReadBackThroughTheShell_2046 pins #2046 for the resume
// refusals' remedies: each `cargoship …` command they name, pasted into
// each shell a user of this platform runs (sh, bash and zsh on Unix,
// PowerShell on Windows), gets the values it names as one argument each,
// as they are: the source, the destination, the upload's URL and its ID,
// with spaces, apostrophes, typographic quotes, %, ^, & and non-ASCII in
// them. Before, the stray-prefix refusal quoted the source for a POSIX
// shell alone, and it and the others left the destination, the URL and the
// ID as they were, so a shell split them into other words. The refusal of
// a prefix that isn't canonical (#3167) took the stray-prefix refusal's
// place.
func TestRemedies_ReadBackThroughTheShell_2046(t *testing.T) {
	const id = "it's 100% ^&"
	source := filepath.Join(t.TempDir(), "it's here 100% ^&’ café")
	url := "s3://b/my data/it’s/uploads/" + id
	stray := "my data/it's//"
	gone := []string{"resume", "clean", id}
	tests := []struct {
		name string
		err  error
		want [][]string
	}{
		{"a prefix that isn't canonical (#2132, #3167)", &NonCanonicalPrefixError{UploadID: id, Bucket: "b", Prefix: stray,
			Record: "its local resume state", Source: source},
			[][]string{{"upload", source, "s3://b/" + manifest.NormalizePrefix(stray)}, gone}},
		{"none of the stored files there (#1959)", &NoStoredFilesError{UploadID: id, Root: source, Upload: url, Stored: 2},
			[][]string{gone, {"delete", url}}},
		{"over the cap of files gone (#2204)", &StoredFilesGoneError{UploadID: id, Root: source, Upload: url, Stored: 2,
			Gone: []string{filepath.Join(source, "a")}, MaxPercent: 10},
			[][]string{gone, {"delete", url}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if c, _ := manifest.CanonicalPrefix(stray); c == stray {
				t.Fatalf("%q is a canonical prefix", stray)
			}
			msg := tt.err.Error()
			cmds := testutil.Backticked(msg, "cargoship ")
			if len(cmds) != len(tt.want) {
				t.Fatalf("%d commands, not %d, in %s", len(cmds), len(tt.want), msg)
			}
			for _, sh := range testutil.Shells(t) {
				for i, c := range cmds {
					if got := testutil.ShellWords(t, sh, strings.TrimPrefix(c, "cargoship ")); !slices.Equal(got, tt.want[i]) {
						t.Errorf("%s reads `%s` as %q, not %q", filepath.Base(sh), c, got, tt.want[i])
					}
				}
			}
		})
	}
}
