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

func TestResumedMixedRootsRule(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		name  string
		s     *resume.UploadSettings
		allow bool
		want  mixedRootsRule
	}{
		{"no settings", nil, false, mixedRootsUnrecorded},
		{"a state saved before v0.52.0", &resume.UploadSettings{}, false, mixedRootsUnrecorded},
		{"started with --allow-mixed-roots", &resume.UploadSettings{AllowMixedRoots: &yes}, false, mixedRootsAllowed},
		{"started without it", &resume.UploadSettings{AllowMixedRoots: &no}, false, mixedRootsRefused},
		{"started without it, resumed with it", &resume.UploadSettings{AllowMixedRoots: &no}, true, mixedRootsAllowed},
		{"a state saved before v0.52.0, resumed with it", &resume.UploadSettings{}, true, mixedRootsAllowed},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, resumedMixedRootsRule(c.s, c.allow))
		})
	}
	assert.Equal(t, mixedRootsAllowed, mixedRootsRuleOf(true))
	assert.Equal(t, mixedRootsRefused, mixedRootsRuleOf(false))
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
				err := refuseMixedChain(&w, c.prev, c.chain, mixedRootsRefused, incrementalWay{})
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
			err := refuseMixedChain(&bytes.Buffer{}, v2, chain, mixedRootsRefused, c.way)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "%v", err)
			assert.ErrorContains(t, err, c.own)
			assert.ErrorContains(t, err, "--allow-mixed-roots")
		})
	}

	for _, c := range []struct {
		name string
		rule mixedRootsRule
		why  string
	}{
		{"allowed", mixedRootsAllowed, "anyway (--allow-mixed-roots)"},
		{"unrecorded", mixedRootsUnrecorded, "saved before v0.52.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var w bytes.Buffer
			require.NoError(t, refuseMixedChain(&w, v2, chain, c.rule, incrementalWay{}))
			assert.Contains(t, w.String(), "records 2 source roots", "the readers' warning")
			assert.Contains(t, w.String(), c.why)
		})
	}

	t.Run("one root", func(t *testing.T) {
		var w bytes.Buffer
		require.NoError(t, refuseMixedChain(&w, same, []*manifest.Manifest{same, v1}, mixedRootsRefused, incrementalWay{}))
		assert.Empty(t, w.String())
	})
}

func TestRefuseMixedRoot_Rules(t *testing.T) {
	v1, _, _, _ := mixedChainManifests()
	byCommand := incrementalWay{resumed: "20261207-r", by: resumeByCommand}
	for _, c := range []struct {
		name    string
		rule    mixedRootsRule
		way     incrementalWay
		refused bool
		says    string
	}{
		{"a new upload", mixedRootsRefused, incrementalWay{}, true, "--prev-manifest is upload"},
		{"a resume of an upload run without the flag", mixedRootsRefused, byCommand, true,
			"started without --allow-mixed-roots"},
		{"a resume of an upload run with the flag", mixedRootsAllowed, byCommand, false, "⚠️  --allow-mixed-roots:"},
		{"a resume of a state saved before v0.52.0", mixedRootsUnrecorded, byCommand, false, "saved before v0.52.0"},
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
	require.NoError(t, refuseMixedRoot(&w, v1, "/data/A", mixedRootsRefused, incrementalWay{}))
	assert.Empty(t, w.String(), "one root")
}
