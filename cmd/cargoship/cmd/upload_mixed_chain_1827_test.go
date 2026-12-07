package cmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// mixedChainManifests is #1713's chain as manifests: v1 of /data/A (x.txt,
// y.txt), and v2 of /data/B on it (y.txt). compacted is v2 as a prune
// compacts it, and same is a v2 of /data/A on v1.
func mixedChainManifests() (v1, v2, compacted, same *manifest.Manifest) {
	file := func(path, key string) manifest.FileEntry { return manifest.FileEntry{Path: path, S3Key: key} }
	v1 = &manifest.Manifest{UploadID: "20261207-v1", SourcePath: "/data/A",
		Files: []manifest.FileEntry{file("/data/A/x.txt", "k1"), file("/data/A/y.txt", "k2")}}
	v2 = &manifest.Manifest{UploadID: "20261207-v2", SourcePath: "/data/B", PreviousManifestID: v1.UploadID,
		Files: []manifest.FileEntry{file("/data/B/y.txt", "k3")}}
	compacted = manifest.MergeChain([]*manifest.Manifest{v2, v1})
	compacted.PreviousManifestID = ""
	same = &manifest.Manifest{UploadID: "20261207-v2same", SourcePath: "/data/A", PreviousManifestID: v1.UploadID,
		Files: []manifest.FileEntry{file("/data/A/y.txt", "k3")}}
	return v1, v2, compacted, same
}

func TestChainMixedRoots(t *testing.T) {
	v1, v2, compacted, same := mixedChainManifests()
	// v3 of /data/B on the compacted v2: its versions agree on the root, and
	// the dataset they merge to holds A's files.
	v3 := &manifest.Manifest{UploadID: "20261207-v3", SourcePath: "/data/B", PreviousManifestID: compacted.UploadID,
		Files: []manifest.FileEntry{{Path: "/data/B/z.txt", S3Key: "k4"}}}
	for _, c := range []struct {
		name    string
		prev    *manifest.Manifest
		chain   []*manifest.Manifest
		roots   int
		outside int
	}{
		{"a chain of two roots", v2, []*manifest.Manifest{v2, v1}, 2, 0},
		{"a compacted chain of two roots", compacted, nil, 0, 2},
		{"a version on a compacted chain of two roots", v3, []*manifest.Manifest{v3, compacted}, 0, 2},
		{"a chain of one root", same, []*manifest.Manifest{same, v1}, 0, 0},
		{"one version", v1, nil, 0, 0},
		// A chain that couldn't all be read: the version itself is looked at.
		{"an unread chain", v2, nil, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			mr := chainMixedRoots(c.prev, c.chain)
			assert.Len(t, mr.roots, c.roots)
			assert.Equal(t, c.outside, mr.outside.Files)
			assert.Equal(t, c.roots > 0 || c.outside > 0, mr.any())
		})
	}
}

// TestResumedMixedRootsRule pins the rule a resume applies (#1827), and, for
// a state that records no --allow-mixed-roots, what it says of why (#1863
// review round 2): a cycle of `cargoship sync` or a ghostship agent, which
// takes no --allow-mixed-roots, records none whichever version saved it, so
// "saved before v0.52.0" was false for it, and named a flag sync doesn't take.
func TestResumedMixedRootsRule(t *testing.T) {
	yes, no := true, false
	state := func(s *resume.UploadSettings) *resume.UploadState {
		return &resume.UploadState{UploadID: "u", Settings: s}
	}
	upload := "this upload's resume state, saved before v0.52.0, doesn't record whether it was run with --allow-mixed-roots"
	for _, c := range []struct {
		name  string
		state *resume.UploadState
		allow bool
		want  mixedRootsRule
	}{
		{"no settings", state(nil), false, mixedRootsRule{allowed: true, unrecorded: upload}},
		{"an upload's state saved before v0.52.0", state(&resume.UploadSettings{}), false,
			mixedRootsRule{allowed: true, unrecorded: upload}},
		{"started with --allow-mixed-roots", state(&resume.UploadSettings{AllowMixedRoots: &yes}), false,
			mixedRootsRule{allowed: true}},
		{"started without it", state(&resume.UploadSettings{AllowMixedRoots: &no}), false, mixedRootsRule{}},
		{"started without it, resumed with it", state(&resume.UploadSettings{AllowMixedRoots: &no}), true,
			mixedRootsRule{allowed: true}},
		{"a state saved before v0.52.0, resumed with it", state(&resume.UploadSettings{}), true, mixedRootsRule{allowed: true}},
		{"a sync cycle", state(&resume.UploadSettings{Cycle: resume.CycleSync}), false,
			mixedRootsRule{allowed: true, unrecorded: "this upload was run by `cargoship sync`, which takes no --allow-mixed-roots"}},
		{"a ghostship cycle", state(&resume.UploadSettings{Cycle: resume.CycleGhostship}), false,
			mixedRootsRule{allowed: true,
				unrecorded: "this upload was run by a `cargoship ghostship run` cycle, which takes no --allow-mixed-roots"}},
		{"a cycle saved before cycles were recorded", state(&resume.UploadSettings{DeletedPaths: []string{"/data/gone"}}), false,
			mixedRootsRule{allowed: true, unrecorded: "this upload was run by `cargoship sync` or a `cargoship ghostship run` " +
				"cycle, which takes no --allow-mixed-roots"}},
		{"a sync cycle, resumed with it", state(&resume.UploadSettings{Cycle: resume.CycleSync}), true,
			mixedRootsRule{allowed: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, resumedMixedRootsRule(c.state, c.allow))
		})
	}
	assert.Equal(t, mixedRootsRule{allowed: true}, mixedRootsRuleOf(true))
	assert.Equal(t, mixedRootsRule{}, mixedRootsRuleOf(false))
}

func TestRefuseMixedChain(t *testing.T) {
	v1, v2, compacted, same := mixedChainManifests()
	chain := []*manifest.Manifest{v2, v1}

	t.Run("refused", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			prev  *manifest.Manifest
			chain []*manifest.Manifest
			names []string
		}{
			{"a chain of two roots", v2, chain, []string{"/data/A", "/data/B", v1.UploadID, v2.UploadID}},
			{"a compacted chain", compacted, nil, []string{"/data/B", "/data/A/x.txt", "2 files"}},
		} {
			t.Run(c.name, func(t *testing.T) {
				var w bytes.Buffer
				err := refuseMixedChain(&w, c.prev, c.chain, mixedRootsRuleOf(false), incrementalWay{})
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrUsage), "a usage error, exit 2: %v", err)
				assert.ErrorContains(t, err, c.prev.UploadID)
				for _, n := range c.names {
					assert.ErrorContains(t, err, n)
				}
				assert.ErrorContains(t, err, "--allow-mixed-roots", "the refusal names the flag")
				assert.ErrorContains(t, err, "without --incremental")
				assert.Empty(t, w.String())
			})
		}
	})

	for _, c := range []struct {
		name string
		way  incrementalWay
		own  string
	}{
		{"refused, upload --resume", incrementalWay{resumed: "20261207-r"}, "--force-restart without --incremental"},
		{"refused, cargoship resume", incrementalWay{resumed: "20261207-r", by: resumeByCommand}, "`cargoship upload --force-restart`"},
		{"refused, create upload --resume", incrementalWay{resumed: "20261207-r", by: resumeByCreate}, "without --resume"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := refuseMixedChain(&bytes.Buffer{}, v2, chain, mixedRootsRuleOf(false), c.way)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "%v", err)
			assert.ErrorContains(t, err, c.own)
			assert.ErrorContains(t, err, "--allow-mixed-roots")
		})
	}

	sync := resumedMixedRootsRule(&resume.UploadState{Settings: &resume.UploadSettings{Cycle: resume.CycleSync}}, false)
	for _, c := range []struct {
		name string
		rule mixedRootsRule
		why  string
		not  string // what it mustn't say
	}{
		{"allowed", mixedRootsRuleOf(true), "anyway (--allow-mixed-roots)", "saved before"},
		{"unrecorded", resumedMixedRootsRule(&resume.UploadState{}, false), "saved before v0.52.0", "cargoship sync"},
		{"a sync cycle", sync, "anyway (this upload was run by `cargoship sync`, which takes no --allow-mixed-roots)",
			"saved before"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var w bytes.Buffer
			require.NoError(t, refuseMixedChain(&w, v2, chain, c.rule, incrementalWay{}))
			assert.Contains(t, w.String(), "records 2 source roots", "the readers' warning")
			assert.Contains(t, w.String(), c.why)
			assert.NotContains(t, w.String(), c.not)
		})
	}

	t.Run("one root", func(t *testing.T) {
		var w bytes.Buffer
		require.NoError(t, refuseMixedChain(&w, same, []*manifest.Manifest{same, v1}, mixedRootsRuleOf(false), incrementalWay{}))
		assert.Empty(t, w.String())
	})
}

func TestRefuseMixedRoot_Rules(t *testing.T) {
	v1, _, _, _ := mixedChainManifests()
	byCommand := incrementalWay{resumed: "20261207-r", by: resumeByCommand}
	ghostship := &resume.UploadState{Settings: &resume.UploadSettings{Cycle: resume.CycleGhostship}}
	for _, c := range []struct {
		name    string
		rule    mixedRootsRule
		way     incrementalWay
		refused bool
		says    string
	}{
		{"a new upload", mixedRootsRuleOf(false), incrementalWay{}, true, "--prev-manifest is upload"},
		{"a resume of an upload run without the flag", mixedRootsRuleOf(false), byCommand, true,
			"started without --allow-mixed-roots"},
		{"a resume of an upload run with the flag", mixedRootsRuleOf(true), byCommand, false, "⚠️  --allow-mixed-roots:"},
		{"a resume of a state saved before v0.52.0", resumedMixedRootsRule(&resume.UploadState{}, false), byCommand, false,
			"of /data/A: this upload's resume state, saved before v0.52.0, doesn't record"},
		{"a resume of a ghostship cycle", resumedMixedRootsRule(ghostship, false), byCommand, false,
			"of /data/A: this upload was run by a `cargoship ghostship run` cycle, which takes no --allow-mixed-roots."},
	} {
		t.Run(c.name, func(t *testing.T) {
			var w bytes.Buffer
			err := refuseMixedRoot(&w, v1, "/data/B", c.rule, c.way)
			if c.refused {
				require.Error(t, err)
				assert.True(t, errors.Is(err, ErrUsage), "%v", err)
				for _, s := range []string{c.says, v1.UploadID, "/data/A", "/data/B", "--allow-mixed-roots"} {
					assert.ErrorContains(t, err, s)
				}
				assert.Empty(t, w.String())
				return
			}
			require.NoError(t, err)
			assert.Contains(t, w.String(), c.says)
			assert.Contains(t, w.String(), "two source roots")
		})
	}
	var w bytes.Buffer
	require.NoError(t, refuseMixedRoot(&w, v1, "/data/A", mixedRootsRuleOf(false), incrementalWay{}))
	assert.Empty(t, w.String(), "one root")
}
