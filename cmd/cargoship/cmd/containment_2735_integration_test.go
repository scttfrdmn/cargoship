//go:build integration

package cmd

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// outcome2735 is what a command does with a data object a manifest names:
// "own" (in a root it removes, deleted with it), "refused" (the command
// refuses, nothing changed), "taken" (deleted, and named), "kept" (left in
// place, and named), or "unlisted" (neither refused nor named: S3 stores
// nothing there).
type outcome2735 string

// pruneOutcome2735 is what dataset prune does with key when it prunes m, the
// one version of a dataset under prefix that names it (judgePrunedOutside).
func pruneOutcome2735(t *testing.T, e *uploadEmulator, prefix string, m *manifest.Manifest, key string,
	allow bool) outcome2735 {
	t.Helper()
	plan := &manifest.PrunePlan{Prune: []*manifest.Manifest{m}, KeepObjectKeys: map[string]bool{}}
	if !slices.ContainsFunc(prunedOutside(prefix, plan), func(o prunedObject) bool { return o.key == key }) {
		return "own"
	}
	j, err := judgePrunedOutside(context.Background(), e.s3, nil, e.bucket, prefix, "ds", "nothing was changed", plan,
		[]*manifest.Manifest{m}, allow)
	if err != nil {
		assert.ErrorContains(t, err, "refusing to prune dataset ds, so nothing was changed")
		return "refused"
	}
	is := func(objs []prunedObject) bool {
		return slices.ContainsFunc(objs, func(o prunedObject) bool { return o.key == key })
	}
	switch {
	case is(j.taken):
		return "taken"
	case is(j.kept):
		return "kept"
	}
	return "unlisted"
}

// deleteOutcome2735 is what delete does with key when it deletes m, upload
// own2735 under prefix, whose manifest names it (containedKeys,
// judgeOutside).
func deleteOutcome2735(t *testing.T, e *uploadEmulator, prefix string, m *manifest.Manifest, key string,
	allow bool) outcome2735 {
	t.Helper()
	cont := containedKeys(m, prefix, own2735, nil)
	if slices.Contains(cont.own, key) {
		return "own"
	}
	j, err := judgeOutside(context.Background(), e.s3, e.bucket, prefix, own2735, nil, cont, allow)
	require.NoError(t, err)
	if err := j.refusal(e.bucket, own2735); err != nil {
		assert.ErrorContains(t, err, "refusing to delete upload "+own2735+", so nothing was deleted")
		return "refused"
	}
	in := func(groups [][]string) bool {
		return slices.ContainsFunc(groups, func(g []string) bool { return slices.Contains(g, key) })
	}
	switch {
	case slices.Contains(j.taken, key):
		return "taken"
	case in(j.kept) || j.rooted[key] != "":
		return "kept"
	}
	return "unlisted"
}

// TestContainment_EachCommandJudgesAPlaceByItsOwnPolicy pins, for each
// place a data object a manifest names may be in (placeKey, #2735), what
// dataset prune and delete each do with it, without --allow-outside-objects
// and with it. Both place it by one rule; each keeps its own policy. Both
// take an object in no upload's root only with the flag, and neither ever
// takes another upload's. Prune leaves another upload's object in place and
// goes on, where delete refuses it without the flag (the #2769 review, round
// 7, finding 3, is prune's). An object in no upload's root that S3 doesn't
// store refuses delete, which judges what the manifest names before it
// lists what is stored, and not prune, which asks S3 (round 3, finding 3).
func TestContainment_EachCommandJudgesAPlaceByItsOwnPolicy(t *testing.T) {
	e := newUploadEmulator(t)
	for i, c := range []struct {
		name string
		// key is the key the manifest names, under prefix; stored are
		// the objects S3 holds besides.
		key    func(prefix string) string
		stored func(prefix string) []string
		// prune and delete are each command's outcome without
		// --allow-outside-objects, then with it.
		prune, delete [2]outcome2735
	}{
		{name: "its data key", key: func(p string) string { return manifest.UploadKey(p, own2735, "files/a.txt") },
			prune: [2]outcome2735{"own", "own"}, delete: [2]outcome2735{"own", "own"}},
		{name: "its data key's legacy slashed twin",
			key:   func(p string) string { return p + "//uploads/" + own2735 + "/files/a.txt" },
			prune: [2]outcome2735{"own", "own"}, delete: [2]outcome2735{"own", "own"}},
		{name: "another upload's data, its manifest stored there",
			key: func(p string) string { return manifest.UploadKey(p, other2735, "files/a.txt") },
			stored: func(p string) []string {
				return []string{manifest.UploadKey(p, other2735, manifest.ManifestFileNameGZ)}
			},
			prune: [2]outcome2735{"kept", "kept"}, delete: [2]outcome2735{"refused", "kept"}},
		{name: "another upload's manifest",
			key:   func(p string) string { return manifest.UploadKey(p, other2735, manifest.ManifestFileNameGZ) },
			prune: [2]outcome2735{"kept", "kept"}, delete: [2]outcome2735{"refused", "kept"}},
		{name: "a nested dataset's upload, its manifest stored there",
			key: func(p string) string { return p + "/q/uploads/" + other2735 + "/files/a.txt" },
			stored: func(p string) []string {
				return []string{p + "/q/uploads/" + other2735 + "/" + manifest.ManifestFileNameGZ}
			},
			prune: [2]outcome2735{"kept", "kept"}, delete: [2]outcome2735{"refused", "kept"}},
		{name: "an upload root outside the prefix's trees, holding no manifest",
			key:   func(p string) string { return p + "/q/uploads/" + other2735 + "/files/a.txt" },
			prune: [2]outcome2735{"kept", "kept"}, delete: [2]outcome2735{"kept", "kept"}},
		{name: "in no upload's root", key: func(p string) string { return p + "/notes/keep.txt" },
			prune: [2]outcome2735{"refused", "taken"}, delete: [2]outcome2735{"refused", "taken"}},
		{name: "in no upload's root, not stored", key: func(p string) string { return p + "/notes/gone.txt" },
			prune: [2]outcome2735{"unlisted", "unlisted"}, delete: [2]outcome2735{"refused", "taken"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			prefix := fmt.Sprintf("containment-2735-%d", i)
			key := c.key(prefix)
			m := direct2662(t, prefix, own2735, key)
			require.Equal(t, key, manifest.NewObjectKeys(m, m.Prefix).Key(key), "the entry names %s", key)
			if c.name != "in no upload's root, not stored" {
				e.putObject(t, key, "cargoship-test 2735\n")
			}
			if c.stored != nil {
				for _, k := range c.stored(prefix) {
					e.putObject(t, k, "cargoship-test 2735, another upload's\n")
				}
			}
			for f, allow := range []bool{false, true} {
				assert.Equal(t, c.prune[f], pruneOutcome2735(t, e, prefix, m, key, allow),
					"prune, --allow-outside-objects %v", allow)
				assert.Equal(t, c.delete[f], deleteOutcome2735(t, e, prefix, m, key, allow),
					"delete, --allow-outside-objects %v", allow)
			}
		})
	}
}
