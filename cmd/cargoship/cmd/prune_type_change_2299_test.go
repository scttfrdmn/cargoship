package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDroppedFiles_ATypeChangeIsNamedAsTheCause (#2299): in a dataset whose
// syncs don't track deletes, a path that changed between a directory and a
// file leaves the older version's entries out of the kept view (#2195), so a
// prune that removes that version is refused for them. The refusal is kept,
// since those are the files' last copies, but it named only causes such as
// sync --force, mixed roots, cache expiry and forks, which sent the user to
// the wrong place. It names the type change, and the kept file that took
// each path's place; the other causes only for the files they explain.
func TestDroppedFiles_ATypeChangeIsNamedAsTheCause(t *testing.T) {
	const cause = "changed between a directory and a file in the source (#2195)"
	for _, tc := range []struct {
		name     string
		vs       []*manifest.Manifest
		named    []string // in the type-change sentence
		others   bool     // the other causes are named, for files they explain
		dropping []string // named as dropped
	}{
		{
			name: "a directory became a file",
			vs: []*manifest.Manifest{
				syncVersion(1, "", false, []string{"a", "d/x"}),
				syncVersion(2, "u1", false, []string{"d"}),
				syncVersion(3, "u2", false, []string{"e"}),
			},
			named:    []string{"d/x (under d, a file in a kept version)"},
			dropping: []string{"d/x"},
		},
		{
			name: "a directory deep above became a file",
			vs: []*manifest.Manifest{
				syncVersion(1, "", false, []string{"a", "d/e/x", "d/e/y"}),
				syncVersion(2, "u1", false, []string{"d"}),
				syncVersion(3, "u2", false, []string{"e"}),
			},
			named:    []string{"d/e/x (under d, a file in a kept version)", "d/e/y (under d, a file in a kept version)"},
			dropping: []string{"d/e/x", "d/e/y"},
		},
		{
			name: "a file became a directory",
			vs: []*manifest.Manifest{
				syncVersion(1, "", false, []string{"a", "data"}),
				syncVersion(2, "u1", false, []string{"data/x"}),
				syncVersion(3, "u2", false, []string{"e"}),
			},
			named:    []string{"data (a directory holding data/x in a kept version)"},
			dropping: []string{"data"},
		},
		{
			name: "a type change beside a file a full version left out",
			vs: []*manifest.Manifest{
				syncVersion(1, "", false, []string{"a", "b", "d/x"}),
				syncVersion(2, "", false, []string{"a", "d"}),
				syncVersion(3, "u2", false, []string{"e"}),
			},
			named:    []string{"d/x (under d, a file in a kept version)"},
			others:   true,
			dropping: []string{"b", "d/x"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pruneDrops(t, tc.vs, 2)
			require.Error(t, err, "the refusal is kept: these are the files' last copies")
			msg := err.Error()
			assert.Contains(t, msg, "refusing to prune")
			for _, d := range tc.dropping {
				assert.Contains(t, msg, d)
			}
			assert.Contains(t, msg, cause)
			for _, n := range tc.named {
				assert.Contains(t, msg, n)
			}
			if tc.others {
				assert.Contains(t, msg, "For the others: a full version leaves out")
				assert.Contains(t, msg, "sync --force")
			} else {
				assert.NotContains(t, msg, "sync --force", "no cause but the type change explains these")
				assert.NotContains(t, msg, "forked")
			}
			assert.Contains(t, msg, "--allow-dropping-files")
		})
	}
}

// TestDroppedFiles_AFileAFullVersionLeftOutNamesNoTypeChange (#2299): a
// refusal no type change explains reads as before.
func TestDroppedFiles_AFileAFullVersionLeftOutNamesNoTypeChange(t *testing.T) {
	_, err := pruneDrops(t, []*manifest.Manifest{
		syncVersion(1, "", false, []string{"a", "b", "d/x"}),
		syncVersion(2, "", false, []string{"a", "d/y"}),
		syncVersion(3, "u2", false, []string{"e"}),
	}, 2)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "#2195")
	assert.Contains(t, err.Error(), "A full version leaves out the files deleted locally. sync --force uploads one.")
}

// TestDroppedFiles_ATypeChangeNamesBothFilesInOneForm (#2299 review): the
// refusal named the dropped file by its recorded path, absolute, beside
// the kept file's place under the root, as "/src/d/x (under d, …)". Both
// are named by their place under the root.
func TestDroppedFiles_ATypeChangeNamesBothFilesInOneForm(t *testing.T) {
	under := func(m *manifest.Manifest) *manifest.Manifest {
		m.SourcePath = "/src"
		for i := range m.Files {
			m.Files[i].Path = "/src/" + m.Files[i].Path
		}
		return m
	}
	_, err := pruneDrops(t, []*manifest.Manifest{
		under(syncVersion(1, "", false, []string{"a", "d/x"})),
		under(syncVersion(2, "u1", false, []string{"d"})),
		under(syncVersion(3, "u2", false, []string{"e"})),
	}, 2)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no version recorded deleted: /src/d/x.", "the list names the recorded path, as before")
	assert.Contains(t, err.Error(), ": d/x (under d, a file in a kept version).")
	assert.NotContains(t, err.Error(), "/src/d/x (under")
}

// TestDroppedFiles_PathsArePrintable (#2299 review): a manifest's paths are
// whatever its writer recorded, and a fleet writer's credentials can write
// one, so a path that holds a terminal escape or a newline was printed as
// it is, in the refusal and in the drop warning. They are made printable
// (printable): a newline becomes a space, and an escape is dropped.
func TestDroppedFiles_PathsArePrintable(t *testing.T) {
	const dir = "d\x1b[2J"
	vs := func(td bool) []*manifest.Manifest {
		return []*manifest.Manifest{
			syncVersion(1, "", td, []string{"a", dir + "/x\ny"}),
			syncVersion(2, "u1", td, []string{dir}),
			syncVersion(3, "u2", td, []string{"e"}),
		}
	}
	_, err := pruneDrops(t, vs(false), 2)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "\x1b")
	assert.NotContains(t, err.Error(), "\n")
	assert.Contains(t, err.Error(), "deleted: d[2J/x y.")
	assert.Contains(t, err.Error(), "d[2J/x y (under d[2J, a file in a kept version)")

	out, err := pruneDrops(t, vs(true), 2)
	require.NoError(t, err)
	assert.Contains(t, out, "Drop: 1 file(s)")
	assert.NotContains(t, out, "\x1b")
	assert.Contains(t, out, "d[2J/x y.\n")
}
