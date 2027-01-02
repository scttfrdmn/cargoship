package manifest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uncChain1943 is a Windows writer's chain of a UNC root recorded in slash
// form, as Windows writers have recorded one since v0.45.0: v1 of
// //srv/share stores x.txt, and v2, of //SRV/share, as Windows keeps the
// case typed, stores y.txt. It is one root (#1826), merged as a sync's
// dataset is.
func uncChain1943(t *testing.T, mt time.Time) *Manifest {
	t.Helper()
	entry := func(p string) FileEntry {
		return FileEntry{Path: p, Size: 4, ModTime: mt, S3Key: "uploads/u/" + p[len(p)-5:], ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	chain := []*Manifest{
		{UploadID: "u2", PreviousManifestID: "u1", SourcePath: "//SRV/share", Files: []FileEntry{entry("//SRV/share/y.txt")}},
		{UploadID: "u1", SourcePath: "//srv/share", Files: []FileEntry{entry("//srv/share/x.txt")}},
	}
	require.Empty(t, MixedSourceRoots(chain), "a UNC root's case names no other directory (#1826)")
	return MergeChain(chain)
}

// TestComputeDelta_AUNCRootInSlashFormKeepsNoCase pins #1943 for the sync
// delta. It related the dataset's paths to its root as RelativeToSource
// does, which can't tell //SRV/share from a POSIX root, so it kept the
// root's case: x.txt, stored under //srv/share, was new to a scan of
// //SRV/share and uploaded again, and with --track-deletes //srv/share/x.txt
// was recorded deleted. It places each path as restore does (SourceRelative),
// and so does LeftOut, which matches as the delta does.
func TestComputeDelta_AUNCRootInSlashFormKeepsNoCase(t *testing.T) {
	mt := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	dataset := uncChain1943(t, mt)
	local := []FileInfo{{Path: "x.txt", Size: 4, ModTime: mt}, {Path: "y.txt", Size: 4, ModTime: mt}}
	d, err := ComputeDelta(local, dataset, &SyncOptions{TrackDeletes: true})
	require.NoError(t, err)
	assert.Empty(t, d.New, "x.txt is stored, under the root's other spelling")
	assert.Empty(t, d.Deleted)
	assert.Len(t, d.Same, 2)
	assert.Empty(t, LeftOut(local, dataset), "the scan holds every file of the dataset")
}
