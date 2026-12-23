package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"runtime"
	"slices"
	"strconv"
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
// other version records that its sync doesn't track deletes. Review round 2:
// a version whose chain passes through the deleted one, and an entry that
// names an object the delete removes, keep no file.
func TestPlanDeleteDrops(t *testing.T) {
	no, yes := new(bool), new(bool)
	*yes = true
	for _, c := range []struct {
		name     string
		target   *manifest.Manifest
		others   []*manifest.Manifest
		removes  []string // the target's files whose objects the delete names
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
		{name: "a version that builds on the deleted one keeps nothing through it",
			target: dropVersion("v1", "d1", 1, "", "", no, "a", "b"),
			others: []*manifest.Manifest{dropVersion("v2", "d1", 2, "v1", "", no, "c"),
				dropVersion("v3", "d1", 3, "", "v2", no, "a", "c")},
			files:    []string{"/src/b"},
			promised: true, keepLast: 2},
		{name: "an entry that names an object the delete removes keeps nothing",
			target: dropVersion("v1", "d1", 1, "", "", no, "a", "b"),
			others: []*manifest.Manifest{func() *manifest.Manifest {
				m := dropVersion("v2", "d1", 2, "", "", no, "a", "b")
				m.Files[1].S3Key = "uploads/v1/files/b" // compacted, naming v1's object (#1022)
				return m
			}()},
			removes:  []string{"b"},
			files:    []string{"/src/b"},
			promised: true, keepLast: 1},
		{name: "an entry that names an object the delete leaves keeps the file",
			target: dropVersion("v1", "d1", 1, "", "", no, "a", "b"),
			others: []*manifest.Manifest{func() *manifest.Manifest {
				m := dropVersion("v2", "d1", 2, "", "", no, "a", "b")
				m.Files[1].S3Key = "uploads/v1/files/b"
				return m
			}()},
			removes: []string{"a"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			finals := append([]*manifest.Manifest{c.target}, c.others...)
			var keys []string
			at := manifest.NewObjectKeys(c.target, "p")
			for _, f := range c.target.Files {
				if slices.Contains(c.removes, path.Base(f.Path)) {
					keys = append(keys, at.Key(f.S3Key))
				}
			}
			d, err := planDeleteDrops(t.Context(), c.target, c.target.UploadID, &deleteGuard{finals: finals}, "p", keys, nil)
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
			assert.Contains(t, err.Error(), "every other version of its dataset (dataset ID d1) records")
			assert.Contains(t, err.Error(), strings.Join(c.files, ", "))
			assert.Contains(t, err.Error(), "--allow-dropping-files to delete it anyway")
			assert.NotContains(t, err.Error(), "/src/a", "another version holds a")
			if c.keepLast > 0 {
				assert.Contains(t, err.Error(), fmt.Sprintf("cargoship dataset prune s3://b/p --dataset-id d1 --keep-last %d "+
					"--allow-dropping-files", c.keepLast))
			} else {
				assert.NotContains(t, err.Error(), "dataset prune s3://")
			}
			assert.NoError(t, d.refusal("s3://b/p", true), "--allow-dropping-files")
		})
	}
}

// TestPlanDeleteDrops_AChainThroughAnUnreadableManifest pins #1891 review
// round 2 (finding 4): under --allow-unreadable, a version whose chain runs
// through a manifest that couldn't be read drops what can't be told. The plan
// said nothing, as of a chain that doesn't resolve, which drops nothing a
// restore reads. It says so, and refuses nothing it can't tell.
func TestPlanDeleteDrops_AChainThroughAnUnreadableManifest(t *testing.T) {
	no := new(bool)
	target := dropVersion("v2", "d1", 2, "u1", "", no, "a", "b")
	g := &deleteGuard{finals: []*manifest.Manifest{target, dropVersion("v3", "d1", 3, "", "v2", no, "a")},
		unreadable: []unreadableManifest{{UploadID: "u1", Err: errors.New("access denied")}}}
	d, err := planDeleteDrops(t.Context(), target, "v2", g, "p", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, d)
	var out bytes.Buffer
	d.report(&out, false)
	assert.Contains(t, out.String(), "Which files deleting upload v2 takes out of its dataset can't be told")
	assert.Contains(t, out.String(), "runs through upload u1, whose manifest couldn't be read")
	assert.NoError(t, d.refusal("s3://b/p", false), "nothing it can't tell is refused")

	g.unreadable = []unreadableManifest{{UploadID: "u9", Err: errors.New("access denied")}}
	d, err = planDeleteDrops(t.Context(), target, "v2", g, "p", nil, nil)
	require.NoError(t, err)
	assert.Nil(t, d, "a chain broken elsewhere drops nothing a restore reads")
}

// TestPlanDeleteDrops_ACancelledPlan pins that a delete whose drops can't be
// planned stops before the prompt and after it, deleting nothing.
func TestPlanDeleteDrops_ACancelledPlan(t *testing.T) {
	no := new(bool)
	target := dropVersion("v1", "d1", 1, "", "", no, "a", "b")
	g := &deleteGuard{finals: []*manifest.Manifest{target, dropVersion("v2", "d1", 2, "", "v1", no, "a")}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	d, err := dropsBeforeThePrompt(ctx, &out, target, "v1", g, "p", nil, false, nil)
	assert.Nil(t, d)
	assert.ErrorIs(t, err, context.Canceled)
	assert.ErrorContains(t, err, "unable to tell which files the delete of upload v1 takes out of its dataset d1, so nothing was deleted")
	err = dropsAfterThePrompt(ctx, &out, target, "v1", g, "p", nil, nil, "s3://b/p", false, nil)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, out.String())
}

// TestDropsAfterThePrompt pins the re-check after the prompt (#1891): a
// refusal says it was found re-checking, and new drops the dataset makes no
// promise to keep are named (review round 2, finding 5), while the drops the
// prompt named aren't named again.
func TestDropsAfterThePrompt(t *testing.T) {
	no := new(bool)
	target := dropVersion("v1", "d1", 1, "", "", no, "a", "b")
	before := &deleteGuard{finals: []*manifest.Manifest{target}}
	full := &deleteGuard{finals: []*manifest.Manifest{target, dropVersion("v2", "d1", 2, "", "v1", no, "a")}}
	noPromise := &deleteGuard{finals: []*manifest.Manifest{target, dropVersion("v2", "d1", 2, "", "v1", nil, "a")}}

	var out bytes.Buffer
	prompt, err := dropsBeforeThePrompt(t.Context(), &out, target, "v1", before, "p", nil, false, nil)
	require.NoError(t, err)
	require.Nil(t, prompt, "its dataset's only version")
	assert.Empty(t, out.String())

	err = dropsAfterThePrompt(t.Context(), &out, target, "v1", full, "p", nil, prompt, "s3://b/p", false, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to delete v1")
	assert.Contains(t, err.Error(), "found re-checking just before the delete")
	assert.Contains(t, out.String(), "/src/b")

	for _, allow := range []bool{false, true} {
		g := noPromise
		if allow {
			g = full
		}
		out.Reset()
		require.NoError(t, dropsAfterThePrompt(t.Context(), &out, target, "v1", g, "p", nil, prompt, "s3://b/p", allow, nil))
		assert.Contains(t, out.String(), "Found re-checking just before the delete", "allow %v", allow)
		assert.Contains(t, out.String(), "/src/b", "allow %v: the new drop is named", allow)

		named, err := planDeleteDrops(t.Context(), target, "v1", g, "p", nil, nil)
		require.NoError(t, err)
		out.Reset()
		require.NoError(t, dropsAfterThePrompt(t.Context(), &out, target, "v1", g, "p", nil, named, "s3://b/p", allow, nil))
		assert.Empty(t, out.String(), "allow %v: the prompt named it", allow)
	}
}

// TestPlanDeleteDrops_ManyVersionsTakeMemoryInTheirEntries pins #1891
// review round 2 (finding 2): a delete keeps every other version of its
// dataset, and the plan merged each one's chain to tell what it holds, and
// again to name the --keep-last, so it took time and memory in the versions
// times the files. At 400 versions of a 20,000-file root, the plan of the
// newest version's delete, and of the oldest's, each now allocate in the
// entries the versions store.
func TestPlanDeleteDrops_ManyVersionsTakeMemoryInTheirEntries(t *testing.T) {
	const versions, files = 400, 20000
	no := new(bool)
	base := make([]string, files)
	for i := range base {
		base[i] = "f" + strconv.Itoa(i)
	}
	finals := []*manifest.Manifest{dropVersion("v1", "d1", 1, "", "", no, base...)}
	for i := 2; i <= versions; i++ {
		changed := make([]string, 10)
		for j := range changed {
			changed[j] = base[(i*10+j)%files]
		}
		if i == versions {
			changed = append(changed, "new0", "new1", "new2", "new3", "new4")
		}
		finals = append(finals, dropVersion("v"+strconv.Itoa(i), "d1", i, "v"+strconv.Itoa(i-1), "", no, changed...))
	}
	for _, c := range []struct {
		target int
		files  int
	}{
		{versions, 5}, // the newest: only its new files
		{1, files},    // the oldest: every other version builds on it, so none keeps a file
	} {
		m := finals[c.target-1]
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		d, err := planDeleteDrops(t.Context(), m, m.UploadID, &deleteGuard{finals: finals}, "p", nil, nil)
		took := time.Since(start)
		runtime.ReadMemStats(&after)
		require.NoError(t, err)
		require.NotNil(t, d)
		alloc := after.TotalAlloc - before.TotalAlloc
		t.Logf("delete of %s among %d versions of %d files: %v, %d MiB allocated", m.UploadID, versions, files, took, alloc>>20)
		assert.Len(t, d.files, c.files)
		if c.target == versions {
			assert.Equal(t, []string{"/src/new0", "/src/new1", "/src/new2", "/src/new3", "/src/new4"}, d.files)
			assert.Zero(t, d.keepLast, "no prune removes the newest version alone")
		} else {
			assert.Equal(t, versions-1, d.keepLast)
		}
		const limit = 256 << 20
		assert.Less(t, alloc, uint64(limit), "the delete of %s allocated %d MiB", m.UploadID, alloc>>20)
	}
}

// TestPrefixURL pins the URL the refusal names for dataset prune.
func TestPrefixURL(t *testing.T) {
	assert.Equal(t, "s3://b/p/q", prefixURL("b", "/p/q/"))
	assert.Equal(t, "s3://b", prefixURL("b", ""))
}
