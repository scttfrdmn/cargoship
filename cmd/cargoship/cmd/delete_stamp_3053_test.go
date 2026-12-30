package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// version3053 is a version of dataset ds, upload id, number n, building on
// prev, recording it replaced replaces, recorded at created, and counting from
// no earlier than notBefore ("" for none).
func version3053(t *testing.T, ds, id string, n int, prev, replaces, created, notBefore string) *manifest.Manifest {
	t.Helper()
	m := &manifest.Manifest{UploadID: id, DatasetID: ds, VersionOrdinal: n, PreviousManifestID: prev,
		ReplacesManifestID: replaces}
	var err error
	m.CreatedAt, err = time.Parse(time.RFC3339, created)
	require.NoError(t, err)
	if notBefore != "" {
		m.NotBefore, err = time.Parse(time.RFC3339, notBefore)
		require.NoError(t, err)
	}
	return m
}

// TestDeleteStamps_DatasetPrunesRule pins #3053's rule, dataset prune's
// (#3035): a delete stamps each full version that records it replaced the
// version deleted, of its dataset, whose time with that version there is
// later than the one it records, at that time; and no other version.
func TestDeleteStamps_DatasetPrunesRule(t *testing.T) {
	const (
		march = "2026-03-11T00:30:00Z"
		y2000 = "2000-01-01T00:00:00Z"
	)
	v2 := func(t *testing.T) *manifest.Manifest {
		return version3053(t, "ds", "v2", 2, "", "", "2026-03-12T00:00:00Z", "")
	}
	v3 := func(t *testing.T) *manifest.Manifest { return version3053(t, "ds", "v3", 3, "", "", march, "") }
	for _, tc := range []struct {
		name   string
		finals func(t *testing.T) []*manifest.Manifest
		want   map[string]string // upload ID → the time it is stamped at
	}{
		{"a full version behind the version it replaced", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v3(t), version3053(t, "ds", "v4", 4, "", "v3", y2000, "")}
		}, map[string]string{"v4": march}},
		{"at the time the version it replaced counts from", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v2(t), version3053(t, "ds", "v3", 3, "v2", "", march, ""),
				version3053(t, "ds", "v4", 4, "", "v3", y2000, "")}
		}, map[string]string{"v4": "2026-03-12T00:00:00Z"}},
		{"each full version that records it", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v3(t), version3053(t, "ds", "v4", 4, "", "v3", y2000, ""),
				version3053(t, "ds", "v4b", 4, "", "v3", "2001-01-01T00:00:00Z", "")}
		}, map[string]string{"v4": march, "v4b": march}},
		{"not a full version whose own time is later", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v3(t), version3053(t, "ds", "v4", 4, "", "v3", "2027-01-01T00:00:00Z", "")}
		}, nil},
		{"not one whose own time is the same", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v3(t), version3053(t, "ds", "v4", 4, "", "v3", march, "")}
		}, nil},
		{"not one that records the time already", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v3(t), version3053(t, "ds", "v4", 4, "", "v3", y2000, march)}
		}, nil},
		{"not a version that builds on it, a dependent", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v3(t), version3053(t, "ds", "v4", 4, "v3", "", y2000, "")}
		}, nil},
		{"not a version that builds on another", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v2(t), v3(t), version3053(t, "ds", "v4", 4, "v2", "v3", y2000, "")}
		}, nil},
		{"not another dataset's version", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v3(t), version3053(t, "other", "v4", 1, "", "v3", y2000, "")}
		}, nil},
		{"none when the version deleted wasn't read", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v2(t), version3053(t, "ds", "v4", 4, "", "v3", y2000, "")}
		}, nil},
		{"a legacy version with no dataset ID is its own dataset", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{version3053(t, "", "v3", 0, "", "", march, ""),
				version3053(t, "", "v4", 0, "", "v3", y2000, "")}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			for _, s := range deleteStamps(context.Background(), tc.finals(t), "v3") {
				got[s.m.UploadID] = s.at.UTC().Format(time.RFC3339)
			}
			if tc.want == nil {
				tc.want = map[string]string{}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestDeleteStamps_RefusedBeforeAnyWrite pins #3053's refusals that delete
// tells before it writes anything, in a dry run too, with no request to S3:
// a full version whose manifest is encrypted, which a stamp can't store
// again, and one read where a release before v0.44.0 stored it. The refusal
// names both versions, the time and why, and offers no way past.
func TestDeleteStamps_RefusedBeforeAnyWrite(t *testing.T) {
	v3 := version3053(t, "ds", "v3", 3, "", "", "2026-03-11T00:30:00Z", "")
	for _, tc := range []struct {
		name    string
		v4      func(m *manifest.Manifest)
		sources map[string]manifest.ManifestSource
		why     string
	}{
		{"its content records it encrypted", func(m *manifest.Manifest) {
			m.Encryption = &manifest.EncryptionMetadata{ManifestEncrypted: true}
		}, map[string]manifest.ManifestSource{"v4": {Key: "p/uploads/v4/manifest.json.gz"}},
			"its manifest is encrypted (--encrypt-manifest), and delete stores no encrypted manifest again"},
		{"it was read encrypted", func(*manifest.Manifest) {},
			map[string]manifest.ManifestSource{"v4": {Key: "p/uploads/v4/manifest.json.gz", Encrypted: true}},
			"its manifest is encrypted (--encrypt-manifest)"},
		{"it was read where a release before v0.44.0 stored it", func(*manifest.Manifest) {}, nil,
			"its manifest wasn't read from s3://b/p/uploads/v4/manifest.json.gz, where delete stores a manifest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v4 := version3053(t, "ds", "v4", 4, "", "v3", "2000-01-01T00:00:00Z", "")
			tc.v4(v4)
			g := &deleteGuard{finals: []*manifest.Manifest{v3, v4}, sources: tc.sources}
			stamps := deleteStamps(context.Background(), g.finals, "v3")
			require.Len(t, stamps, 1)
			err := checkDeleteStamps(context.Background(), nil, "b", "p", "v3", stamps, g)
			require.Error(t, err)
			msg := err.Error()
			for _, w := range []string{
				"refusing to delete v3, so nothing was deleted: ",
				"count version 4 (upload v4) from 2026-03-11T00:30:00Z, the time of version 3 (upload v3), which it " +
					"records it replaced, and which this delete removes",
				"its own time, 2000-01-01T00:00:00Z",
				"Delete can't store it: " + tc.why,
			} {
				assert.Contains(t, msg, w)
			}
			assert.NotContains(t, msg, "To delete it", "nothing a re-run changes stores it")
			assert.NotContains(t, msg, "prune", "the refusal is delete's")
		})
	}
}

// TestDeleteStamps_Printed pins the line of the delete's summary that
// names a stamp, and that an ID read from S3 stays on its line in the
// refusal (#2879).
func TestDeleteStamps_Printed(t *testing.T) {
	v3 := version3053(t, "ds", "v3", 3, "", "", "2026-03-11T00:30:00Z", "")
	v4 := version3053(t, "ds", "v4", 4, "", "v3", "2000-01-01T00:00:00Z", "")
	var out bytes.Buffer
	printDeleteStamps(&out, "v3", deleteStamps(context.Background(), []*manifest.Manifest{v3, v4}, "v3"))
	assert.Equal(t, "   Stamp:            upload v4 is stored again recording that --as-of counts it from "+
		"2026-03-11T00:30:00Z, the time of upload v3, which it records it replaced, and which this delete removes\n",
		out.String())

	err := deleteStampRefusal(fakeRow2879, deleteStamp{m: v4, at: v3.CreatedAt}, nil, []string{fakeRow2879}, assert.AnError)
	assert.NotContains(t, err.Error(), "\n", "every ID stays on its line")
	assert.NotContains(t, err.Error(), "\t")
}

// TestDeleteStamps_StoredAfterTheRecheck pins that the stamps delete stores
// after the re-check are those of the versions as re-checked, and that one
// it can tell it can't store stops the delete there, with no request to S3,
// naming what it stored before it.
func TestDeleteStamps_StoredAfterTheRecheck(t *testing.T) {
	v3 := version3053(t, "ds", "v3", 3, "", "", "2026-03-11T00:30:00Z", "")
	t.Run("none to store", func(t *testing.T) {
		var out bytes.Buffer
		again := &deleteGuard{finals: []*manifest.Manifest{v3}}
		require.NoError(t, storeDeleteStamps(context.Background(), &out, &out, nil, "b", "p", "v3", again))
		assert.Empty(t, out.String())
	})
	t.Run("a version written meanwhile that it can't store", func(t *testing.T) {
		v4 := version3053(t, "ds", "v4", 4, "", "v3", "2000-01-01T00:00:00Z", "")
		v4.Encryption = &manifest.EncryptionMetadata{ManifestEncrypted: true}
		var out bytes.Buffer
		again := &deleteGuard{finals: []*manifest.Manifest{v3, v4},
			sources: map[string]manifest.ManifestSource{"v4": {Key: "p/uploads/v4/manifest.json.gz"}}}
		err := storeDeleteStamps(context.Background(), &out, &out, nil, "b", "p", "v3", again)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to delete v3, so nothing was deleted: ")
		assert.Contains(t, err.Error(), "its manifest is encrypted")
		assert.Empty(t, out.String(), "nothing is stored")
	})
}

// TestDeleteStamps_RefusalAdvice pins what the refusal says lets a later
// delete store the stamp, and what stands of the stamps stored before it.
func TestDeleteStamps_RefusalAdvice(t *testing.T) {
	v3 := version3053(t, "ds", "v3", 3, "", "", "2026-03-11T00:30:00Z", "")
	v4 := version3053(t, "ds", "v4", 4, "", "v3", "2000-01-01T00:00:00Z", "")
	cause := &unstampable{why: "its manifest changed", then: runAgain("delete")}
	err := deleteStampRefusal("v3", deleteStamp{m: v4, at: v3.CreatedAt}, []*manifest.Manifest{v3, v4},
		[]string{"v4b"}, cause)
	msg := err.Error()
	assert.Contains(t, msg, "Delete can't store it: its manifest changed.")
	assert.Contains(t, msg, " What delete stored before it stands: v4b, each recording the time it counts from "+
		"while upload v3 is there.")
	assert.Contains(t, msg, " To delete it, run delete again, which checks the versions as they are now.")
	var u *unstampable
	assert.ErrorAs(t, err, &u, "the cause is kept")

	err = deleteStampRefusal("v3", deleteStamp{m: v4, at: v3.CreatedAt}, []*manifest.Manifest{v4}, nil, cause)
	assert.Contains(t, err.Error(), "the time of upload v3, which it records it replaced",
		"a version deleted that wasn't read as a version is named by its upload ID")

	assert.Equal(t, "run prune again to plan against the versions as they are now", runAgain("prune"),
		"prune's advice is as before")
}

// TestStampable_AManifestReadFromAnotherKey pins that a stamp is refused,
// before any request, for a manifest read from a key other than the one a
// stamp stores, naming the command that would store it.
func TestStampable_AManifestReadFromAnotherKey(t *testing.T) {
	for _, by := range []string{"prune", "delete"} {
		_, err := stampable(context.Background(), by, nil, "b", "p", "v4",
			manifest.ManifestSource{Key: "p//uploads/v4/manifest.json.gz"})
		var u *unstampable
		require.ErrorAs(t, err, &u)
		assert.Contains(t, err.Error(), "its manifest was read from s3://b/p//uploads/v4/manifest.json.gz, not from "+
			"s3://b/p/uploads/v4/manifest.json.gz, where "+by+" stores a manifest")
	}
}
