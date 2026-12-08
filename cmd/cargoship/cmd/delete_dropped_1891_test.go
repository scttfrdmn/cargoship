package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// dropVersion is a version of dataset at /src for #1891's plans: a sync's,
// recording track as whether it tracks deletes (nil, as before v0.52.0), with
// a stored entry of each of files.
func dropVersion(id, dataset string, ordinal int, parent, replaces string, track *bool, files ...string) *manifest.Manifest {
	m := &manifest.Manifest{UploadID: id, DatasetID: dataset, VersionOrdinal: ordinal, PreviousManifestID: parent,
		ReplacesManifestID: replaces, TrackDeletes: track, SourcePath: "/src",
		CreatedAt: time.Date(2026, 12, 7, 0, ordinal, 0, 0, time.UTC)}
	for _, f := range files {
		m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + f, S3Key: "uploads/" + id + "/files/" + f})
	}
	return m
}

// TestPlanDeleteDrops pins how #1891 plans a delete as dataset prune plans a
// pruned version: the deleted version is the only one pruned, and every
// other version of its dataset is kept. It names the files only the deleted
// version holds and no version recorded deleted, and refuses when every
// other version records that its sync doesn't track deletes.
func TestPlanDeleteDrops(t *testing.T) {
	no, yes := new(bool), new(bool)
	*yes = true
	for _, c := range []struct {
		name     string
		target   *manifest.Manifest
		others   []*manifest.Manifest
		files    []string // nil: nothing to name
		promised bool
		keepLast int
	}{
		{name: "a later full version left a file out",
			target:   dropVersion("v1", "d1", 1, "", "", no, "a", "b"),
			others:   []*manifest.Manifest{dropVersion("v2", "d1", 2, "", "v1", no, "a")},
			files:    []string{"/src/b"},
			promised: true, keepLast: 1},
		{name: "a version of another dataset that holds the file keeps nothing",
			target: dropVersion("v1", "d1", 1, "", "", no, "a", "b"),
			others: []*manifest.Manifest{dropVersion("v2", "d1", 2, "", "v1", no, "a"),
				dropVersion("w1", "d2", 1, "", "", no, "b")},
			files:    []string{"/src/b"},
			promised: true, keepLast: 1},
		{name: "a later full version holds every file",
			target: dropVersion("v1", "d1", 1, "", "", no, "a", "b"),
			others: []*manifest.Manifest{dropVersion("v2", "d1", 2, "", "v1", no, "a", "b")}},
		{name: "the dataset's only version",
			target: dropVersion("v1", "d1", 1, "", "", no, "a", "b")},
		{name: "a later version recorded the file deleted",
			target: dropVersion("v1", "d1", 1, "", "", yes, "a", "b"),
			others: []*manifest.Manifest{func() *manifest.Manifest {
				m := dropVersion("v2", "d1", 2, "", "v1", yes, "a")
				m.DeletedPaths = []string{"/src/b"}
				return m
			}()}},
		{name: "versions written before v0.52.0 promise nothing, so it only names them",
			target: dropVersion("v1", "d1", 1, "", "", nil, "a", "b"),
			others: []*manifest.Manifest{dropVersion("v2", "d1", 2, "", "", nil, "a")},
			files:  []string{"/src/b"}, keepLast: 1},
		{name: "the newest version's new file; no prune removes it alone",
			target:   dropVersion("v2", "d1", 2, "v1", "", no, "c"),
			others:   []*manifest.Manifest{dropVersion("v1", "d1", 1, "", "", no, "a")},
			files:    []string{"/src/c"},
			promised: true},
		{name: "a version whose own chain doesn't resolve drops nothing a restore reads",
			target: dropVersion("v2", "d1", 2, "gone", "", no, "c"),
			others: []*manifest.Manifest{dropVersion("v1", "d1", 1, "", "", no, "a")}},
		{name: "a version whose chain links into another dataset drops nothing a restore reads",
			target: dropVersion("x2", "d1", 2, "y1", "", no, "c"),
			others: []*manifest.Manifest{dropVersion("x1", "d1", 1, "", "", no, "a"), dropVersion("y1", "d2", 1, "", "", no, "b")}},
		{name: "a version whose chain doesn't resolve keeps nothing",
			target: dropVersion("v1", "d1", 1, "", "", no, "a", "b"),
			others: []*manifest.Manifest{dropVersion("v2", "d1", 2, "", "v1", no, "a"),
				dropVersion("v3", "d1", 3, "gone", "", no, "b")},
			files:    []string{"/src/b"},
			promised: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			finals := append([]*manifest.Manifest{c.target}, c.others...)
			d, err := planDeleteDrops(t.Context(), c.target, c.target.UploadID, finals)
			require.NoError(t, err)
			if c.files == nil {
				assert.Nil(t, d)
				assert.NoError(t, d.refusal("s3://b/p", false))
				return
			}
			require.NotNil(t, d)
			assert.Equal(t, c.files, d.files)
			assert.Equal(t, c.promised, d.promised)
			assert.Equal(t, c.keepLast, d.keepLast)

			var out bytes.Buffer
			d.report(&out, false)
			assert.Contains(t, out.String(), strings.Join(c.files, ", "))
			err = d.refusal("s3://b/p", false)
			if !c.promised {
				assert.NoError(t, err, "the dataset promises nothing")
				assert.NotContains(t, out.String(), "refused")
				return
			}
			require.Error(t, err)
			assert.Contains(t, out.String(), "refused without --allow-dropping-files")
			assert.Contains(t, err.Error(), "refusing to delete "+c.target.UploadID)
			assert.Contains(t, err.Error(), strings.Join(c.files, ", "))
			assert.Contains(t, err.Error(), "--allow-dropping-files to delete it anyway")
			assert.NotContains(t, err.Error(), "/src/a", "another version holds a")
			if c.keepLast > 0 {
				assert.Contains(t, err.Error(), "cargoship dataset prune s3://b/p --dataset-id d1 --keep-last 1 --allow-dropping-files")
			} else {
				assert.NotContains(t, err.Error(), "dataset prune s3://")
			}
			assert.NoError(t, d.refusal("s3://b/p", true), "--allow-dropping-files")
		})
	}
}

// TestPrefixURL pins the URL the refusal names for dataset prune.
func TestPrefixURL(t *testing.T) {
	assert.Equal(t, "s3://b/p/q", prefixURL("b", "/p/q/"))
	assert.Equal(t, "s3://b", prefixURL("b", ""))
}
