package manifest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMarkCompactedAncestors_AFileNamedLikeAManifestAtTheTopOfARoot pins
// #2696, 3. A direct upload from v0.31.0 to v0.43.x stored each file at
// uploads/<id>/<path>, with no files/ directory, so a source file at the top
// of its tree named manifest.json is stored where an upload's manifest is,
// and the listing that tells whether a dataset is stored at the prefix
// cleaned takes it for one. The read of the compacted version's merged files
// is still refused, as no name tells the two apart, but the refusal said an
// upload's manifest is stored there, which it may not be. It names the
// object as one named like a manifest now, says it may be such a file, and,
// when the version itself names it as one of its files, which one.
func TestMarkCompactedAncestors_AFileNamedLikeAManifestAtTheTopOfARoot(t *testing.T) {
	const ancestor = "x/y/uploads/v1/files/data.bin"
	for _, tc := range []struct {
		name string
		// held is the object named like a manifest the listing finds.
		held string
		// own is the entry of the version stored at held, when it names one.
		own string
	}{
		{name: "another upload's file", held: "x/y/uploads/v5/" + ManifestFileName},
		{name: "a file of a root the version merged", held: "x/y/uploads/v1/" + ManifestFileName,
			own: "/src/" + ManifestFileName},
		{name: "a gzipped one", held: "x/y/uploads/v5/" + ManifestFileNameGZ},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := compacted2689()
			if tc.own != "" {
				m.Files = append(m.Files, fileOf2689(tc.own, tc.held))
			}
			markCompactedAncestors(context.Background(), &treeLister{keys: []string{ancestor, tc.held}}, "b", m.Prefix, m)
			require.False(t, m.Files[0].ancestorKey, "read where a dataset stored at x/y may own it")
			k := NewObjectKeys(m, "x//y")
			err := k.CompactedRootErr(k.Key(ancestor))
			require.Error(t, err, "read under the prefix as typed without a word")
			for _, want := range []string{
				"the files of upload v1 that version v2 names, under s3://b/x/y/uploads/v1/",
				"an object named like an upload's manifest is stored at s3://b/" + tc.held + ", ",
				"a dataset stored at the prefix x/y may own them",
				"it may instead be a file a direct upload from v0.31.0 to v0.43.x stored at the top of its source, " +
					"as such an upload stored each file at uploads/<id>/<path>, with no files/ directory",
				"Restore the version's other files by path",
			} {
				assert.Contains(t, err.Error(), want)
			}
			if tc.own == "" {
				assert.NotContains(t, err.Error(), "as its file")
				return
			}
			assert.Contains(t, err.Error(), `version v2 names it as its file "`+tc.own+`"`)
			last := m.Files[len(m.Files)-1]
			require.False(t, last.ancestorKey, "the object named like a manifest is read where a dataset may own it")
			require.Error(t, k.CompactedRootErr(k.Key(last.S3Key)), "the object named like a manifest is read without a word")
		})
	}
}
