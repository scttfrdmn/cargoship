package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dryRunCase is a refusalCase, with SetNewestNameWins when newest.
type dryRunCase struct {
	refusalCase
	newest bool
}

// extractor is c's restore, as refusalCase's.
func (c dryRunCase) extractor() (*SelectiveExtractor, []string) {
	se, targets := c.refusalCase.extractor()
	return se.SetNewestNameWins(c.newest), targets
}

// dryRunCases are the restores #2128 refuses as a whole, and more, for
// #2146's dry run: names that differ only in Unicode normalization, an
// older version's name with --newest-name-wins, a file there under
// --overwrite, and one there under a name that differs in case, which
// Lstat finds on a destination that ignores case and nowhere else.
var dryRunCases = func() []dryRunCase {
	var cases []dryRunCase
	for _, c := range refusalCases {
		cases = append(cases, dryRunCase{refusalCase: c})
	}
	return append(cases,
		dryRunCase{refusalCase: refusalCase{name: "two names one version holds that differ in normalization (#981)",
			files: []FileEntry{{Path: "/src/caf\u00e9.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/cafe\u0301.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}}},
		dryRunCase{refusalCase: refusalCase{name: "an older version's name, with --newest-name-wins",
			files: []FileEntry{{Path: "/src/Readme.md", S3Key: "c0", chainDepth: 1, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/README.md", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}},
			newest: true},
		dryRunCase{refusalCase: refusalCase{name: "a file already there, under --overwrite", there: []string{"ok.txt"},
			policy: ExistingOverwrite, files: []FileEntry{{Path: "/src/ok.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}}},
		dryRunCase{refusalCase: refusalCase{name: "a file there under a name that differs in case", there: []string{"OK.txt"},
			files: []FileEntry{{Path: "/src/ok.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}}}},
		dryRunCase{refusalCase: refusalCase{name: "a file there, and two names that differ in case", there: []string{"a.txt"},
			files: []FileEntry{{Path: "/src/a.txt", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/x.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/X.txt", S3Key: "c2", ObjectETag: "e", Mode: new(uint32(0o644))}}}},
	)
}()

// probeAnswersOf2146 are the answers a restore's probes of whether its
// destination ignores case and Unicode normalization can give, a
// destination's that ignores neither first. No case holds a name of the
// 8.3 form, so whether its volume makes short names doesn't matter.
var probeAnswersOf2146 = [][2]bool{{false, false}, {false, true}, {true, false}, {true, true}}

// TestDryRunRefusal_AsTheRestoreRefusesForEachAnswer pins #2146. A dry run
// writes nothing at the destination (#2112), so it can't probe it, and it
// said nothing of the refusals #2128 makes before any retrieval: a restore
// into a directory that holds one of its files, under the default policy,
// looked as if it would go through. DryRunRefusal now decides as
// RestoreRefusal does for each answer the probes can give. A refusal made
// for every answer is the restore's, with the error it is made with on a
// destination that ignores neither case nor normalization; one made for
// some is a *ConditionalRefusal; none is nil. It writes nothing at the
// destination.
func TestDryRunRefusal_AsTheRestoreRefusesForEachAnswer(t *testing.T) {
	var refused, conditional int
	for _, c := range dryRunCases {
		t.Run(c.name, func(t *testing.T) {
			dest := c.destWith(t)
			before := names(t, dest)
			se, targets := c.extractor()
			got := se.DryRunRefusal(targets, dest)
			assert.Equal(t, before, names(t, dest), "a dry run writes nothing there")

			var under []error // RestoreRefusal's refusal for each answer
			for _, a := range probeAnswersOf2146 {
				se, targets := c.extractor()
				se.caseProbe = func(*os.Root) (bool, error) { return a[0], nil }
				se.normProbe = func(*os.Root) (bool, error) { return a[1], nil }
				under = append(under, se.RestoreRefusal(t.Context(), targets, c.destWith(t)))
			}
			n := 0
			for _, err := range under {
				if err != nil {
					n++
				}
			}
			var cond *ConditionalRefusal
			switch {
			case n == len(under):
				refused++
				require.Error(t, got, "refused for every answer: %v", under)
				assert.False(t, errors.As(got, &cond), "a refusal for every answer is the restore's: %v", got)
				assert.EqualError(t, got, under[0].Error(), "as RestoreRefusal refuses it")
			case n > 0:
				conditional++
				require.ErrorAs(t, got, &cond, "refused for some answers: %v", under)
				assert.Contains(t, under, cond.Err, "as RestoreRefusal refuses it for some answer")
			default:
				assert.NoError(t, got, "refused for no answer")
			}
		})
	}
	assert.GreaterOrEqual(t, refused, 2, "--flatten's and the default policy's, whatever the probes answer")
	assert.GreaterOrEqual(t, conditional, 3, "case's, normalization's and an older version's name's")
}

// TestDryRunRefusal_SaysTheAnswersItIsMadeFor pins what #2146's dry run
// says of a refusal the restore makes only for some answers of its probes:
// the answers, and the refusal, as the restore makes it for them.
func TestDryRunRefusal_SaysTheAnswersItIsMadeFor(t *testing.T) {
	for _, tc := range []struct {
		name, file, other string
		depth             int
		want              error
		ifSays            string
	}{
		{"names that differ in case", "/src/x.txt", "/src/X.txt", 0, ErrOutputCollision, "the destination ignores case"},
		{"names that differ in normalization", "/src/caf\u00e9.txt", "/src/cafe\u0301.txt", 0, ErrOutputCollision,
			"the destination ignores Unicode normalization"},
		{"an older version's name", "/src/Readme.md", "/src/README.md", 1, ErrSupersededNames, "the destination ignores case"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := refusalCase{files: []FileEntry{{Path: tc.file, S3Key: "c0", chainDepth: tc.depth, ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: tc.other, S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}}}
			se, targets := c.extractor()
			var cond *ConditionalRefusal
			require.ErrorAs(t, se.DryRunRefusal(targets, t.TempDir()), &cond)
			assert.Equal(t, tc.ifSays, cond.If)
			assert.ErrorIs(t, cond.Err, tc.want)
			assert.Equal(t, "if "+cond.If+", "+cond.Err.Error(), cond.Error())
		})
	}
}

// TestDryRunRefusal_MakesNoDestination pins #2146's dry run of a restore
// to a directory that isn't there. RestoreRefusal creates it, as the
// restore does, and probes it; a dry run doesn't. The restore creates it
// empty, so no file is already there, and the refusals the files alone
// make, as --flatten's, are found as RestoreRefusal finds them. A
// destination that is a file refuses the restore, as RestoreRefusal
// refuses it (#2146 review, N3: the dry run said "open destination
// directory: openat …", and the restore "create destination directory:
// mkdir …").
func TestDryRunRefusal_MakesNoDestination(t *testing.T) {
	collide, none := refusalCases[0], refusalCases[len(refusalCases)-1]
	top := t.TempDir()
	dest := filepath.Join(top, "a", "b")

	se, targets := collide.extractor()
	got := se.DryRunRefusal(targets, dest)
	assert.ErrorIs(t, got, ErrOutputCollision)
	se, targets = collide.extractor()
	assert.EqualError(t, got, se.RestoreRefusal(t.Context(), targets, dest).Error())
	assert.Empty(t, names(t, top), "a dry run makes no directory")

	se, targets = none.extractor()
	assert.NoError(t, se.DryRunRefusal(targets, dest))
	assert.Empty(t, names(t, top))

	file := filepath.Join(top, "file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	se, targets = none.extractor()
	got = se.DryRunRefusal(targets, file)
	require.Error(t, got, "the restore can't make a directory there")
	assert.ErrorContains(t, got, "create destination directory: mkdir ")
	se, targets = none.extractor()
	assert.EqualError(t, got, se.RestoreRefusal(t.Context(), targets, file).Error(), "as RestoreRefusal refuses it")
	assert.Equal(t, []string{"file"}, names(t, top))
}
