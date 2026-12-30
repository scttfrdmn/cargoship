package cmd

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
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
			require.Len(t, deleteStamps(context.Background(), g.finals, "v3"), 1)
			plan := checkDeleteStamps(context.Background(), nil, "b", "p", "v3", g)
			require.Len(t, plan.undated, 1)
			assert.NoError(t, plan.refusal("v3", g.finals, true), "--allow-undated-replacement")
			err := plan.refusal("v3", g.finals, false)
			require.Error(t, err)
			msg := err.Error()
			for _, w := range []string{
				"refusing to delete v3, so nothing was deleted: ",
				"count version 4 (upload v4) from 2026-03-11T00:30:00Z, the time of version 3 (upload v3), which it " +
					"records it replaced, and which this delete removes",
				"its own time, 2000-01-01T00:00:00Z",
				"Delete can't store it: " + tc.why,
				"Re-run with --allow-undated-replacement to delete it without storing that time: --as-of then " +
					"counts version 4 (upload v4) from its own time, 2000-01-01T00:00:00Z, which may be behind",
			} {
				assert.Contains(t, msg, w)
			}
			assert.NotContains(t, msg, "To delete it with that time stored", "nothing a re-run changes stores it")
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
	stampPlan{store: deleteStamps(context.Background(), []*manifest.Manifest{v3, v4}, "v3")}.print(&out, "v3")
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
		require.NoError(t, storeDeleteStamps(context.Background(), &out, &out, nil, "b", "p", "v3", stampPlan{}, again,
			false))
		assert.Empty(t, out.String())
	})
	v4 := version3053(t, "ds", "v4", 4, "", "v3", "2000-01-01T00:00:00Z", "")
	v4.Encryption = &manifest.EncryptionMetadata{ManifestEncrypted: true}
	again := &deleteGuard{finals: []*manifest.Manifest{v3, v4},
		sources: map[string]manifest.ManifestSource{"v4": {Key: "p/uploads/v4/manifest.json.gz"}}}
	shown := stampPlan{store: deleteStamps(context.Background(), again.finals, "v3")}
	t.Run("one it can't store, sealed meanwhile", func(t *testing.T) {
		var out bytes.Buffer
		err := storeDeleteStamps(context.Background(), &out, &out, nil, "b", "p", "v3", shown, again, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to delete v3, so nothing was deleted: ")
		assert.Contains(t, err.Error(), "its manifest is encrypted")
		assert.Empty(t, out.String(), "nothing is stored")
	})
	t.Run("one it can't store, with --allow-undated-replacement", func(t *testing.T) {
		var out, warn bytes.Buffer
		require.NoError(t, storeDeleteStamps(context.Background(), &out, &warn, nil, "b", "p", "v3", shown, again, true))
		assert.Empty(t, out.String(), "nothing is stored")
		assert.Contains(t, warn.String(), "--allow-undated-replacement: this delete leaves upload v4 (version 4) "+
			"counted from its own time, 2000-01-01T00:00:00Z, not from 2026-03-11T00:30:00Z")
	})
	t.Run("one the summary showed undated, with the flag", func(t *testing.T) {
		var out, warn bytes.Buffer
		undated := stampPlan{undated: []undatedStamp{{deleteStamp: shown.store[0], why: assert.AnError}}}
		require.NoError(t, storeDeleteStamps(context.Background(), &out, &warn, nil, "b", "p", "v3", undated, again,
			true))
		assert.Empty(t, out.String()+warn.String(), "warned of before the prompt")
	})
	t.Run("one the summary didn't show, or showed at another time", func(t *testing.T) {
		v4b := version3053(t, "ds", "v4b", 4, "", "v3", "1999-01-01T00:00:00Z", "")
		g := &deleteGuard{finals: []*manifest.Manifest{v3, v4, v4b}}
		earlier := shown.store[0]
		earlier.at = earlier.at.Add(-time.Hour)
		err := storeDeleteStamps(context.Background(), io.Discard, io.Discard, nil, "b", "p", "v3",
			stampPlan{store: []deleteStamp{earlier}}, g, true)
		require.Error(t, err, "--allow-undated-replacement doesn't let it store what wasn't shown")
		msg := err.Error()
		assert.Contains(t, msg, "refusing to delete v3, so nothing was deleted: found re-checking just before the delete")
		assert.Contains(t, msg, "upload v4, stored again recording that --as-of counts it from 2026-03-11T00:30:00Z, "+
			"where the summary showed 2026-03-10T23:30:00Z")
		assert.Contains(t, msg, "upload v4b, stored again recording that --as-of counts it from 2026-03-11T00:30:00Z, "+
			"which the summary didn't show")
		assert.Contains(t, msg, "To delete it, run delete again, which checks the versions as they are now, and shows them")
	})
	t.Run("one a replan after the prompt finds", func(t *testing.T) {
		// The #3076 review, rounds 4 and 5: v4 can't be stored after the
		// prompt, so v5, which replaced it, needs a stamp the summary didn't
		// show. With --allow-undated-replacement it is left undated too, and
		// named; nothing is stored.
		v5 := version3053(t, "ds", "v5", 5, "", "v4", "2000-01-02T00:00:00Z", "")
		g := &deleteGuard{finals: []*manifest.Manifest{v3, v4, v5}, sources: again.sources}
		plan := stampPlan{store: deleteStamps(context.Background(), g.finals, "v3")}
		require.Len(t, plan.store, 1, "the summary shows v4's stamp only")
		var out, warn bytes.Buffer
		require.NoError(t, storeDeleteStamps(context.Background(), &out, &warn, nil, "b", "p", "v3", plan, g, true))
		assert.Contains(t, warn.String(), "this delete leaves upload v4 (version 4) counted from its own time, "+
			"2000-01-01T00:00:00Z", "v4 is named undated, as before")
		assert.Contains(t, warn.String(), "this delete leaves upload v5 (version 5) counted from its own time, "+
			"2000-01-02T00:00:00Z, not from 2026-03-11T00:30:00Z")
		assert.Contains(t, warn.String(), "the summary didn't show this stamp, so delete stores nothing for it")
		assert.Empty(t, out.String(), "nothing is stored")

		err := storeDeleteStamps(context.Background(), io.Discard, io.Discard, nil, "b", "p", "v3", plan, g, false)
		require.Error(t, err, "without the flag, v4 stops the delete, as before")
		assert.Contains(t, err.Error(), "its manifest is encrypted")
		assert.NotContains(t, err.Error(), "upload v5")
	})
	t.Run("one a replan after the prompt finds at another time", func(t *testing.T) {
		// v4b, a full version that replaced v4 too, was shown at another
		// time: the plan after v4 fails moves it, so it is left undated.
		v4b := version3053(t, "ds", "v4b", 5, "", "v4", "2000-01-02T00:00:00Z", "")
		g := &deleteGuard{finals: []*manifest.Manifest{v3, v4, v4b}, sources: again.sources}
		plan := stampPlan{store: deleteStamps(context.Background(), g.finals, "v3")}
		plan.store = append(plan.store, deleteStamp{m: v4b, at: v3.CreatedAt.Add(-time.Hour)})
		var out, warn bytes.Buffer
		require.NoError(t, storeDeleteStamps(context.Background(), &out, &warn, nil, "b", "p", "v3", plan, g, true))
		assert.Contains(t, warn.String(), "this delete leaves upload v4b (version 5) counted from its own time")
		assert.Contains(t, warn.String(), "the summary showed this stamp at 2026-03-10T23:30:00Z, so delete stores "+
			"nothing for it")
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
	assert.Contains(t, msg, " To delete it with that time stored, run delete again, which checks the versions as they "+
		"are now. Re-run with --allow-undated-replacement")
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

// TestDeleteStamps_ATimeTheDeleteWouldLower pins the #3076 review, round 1,
// finding 3's rule: a delete stamps each full version whose time, as
// manifest.EffectiveTimes counts it, the delete lowers, and only the nearest
// one on a line, which the versions after it count from.
func TestDeleteStamps_ATimeTheDeleteWouldLower(t *testing.T) {
	const (
		march = "2026-03-11T00:30:00Z"
		y2000 = "2000-01-01T00:00:00Z"
	)
	v3 := func(t *testing.T) *manifest.Manifest { return version3053(t, "ds", "v3", 3, "", "", march, "") }
	for _, tc := range []struct {
		name   string
		finals func(t *testing.T) []*manifest.Manifest
		want   map[string]string
	}{
		{"a full version that replaced a version built on it", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v3(t), version3053(t, "ds", "v3i", 4, "v3", "", y2000, ""),
				version3053(t, "ds", "v4", 5, "", "v3i", "2000-01-02T00:00:00Z", "")}
		}, map[string]string{"v4": march}},
		{"the first of two full versions in a row", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{v3(t), version3053(t, "ds", "v4", 4, "", "v3", y2000, ""),
				version3053(t, "ds", "v5", 5, "", "v4", "2000-01-02T00:00:00Z", "")}
		}, map[string]string{"v4": march}},
		{"not the next full version, past an incremental, once the first is stamped", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{version3053(t, "ds", "v2", 2, "", "", "2026-03-12T00:00:00Z", ""),
				version3053(t, "ds", "v3", 3, "", "", march, ""),
				version3053(t, "ds", "v4", 4, "", "v3", "2026-03-10T00:00:00Z", ""),
				version3053(t, "ds", "v4i", 5, "v4", "", y2000, ""),
				version3053(t, "ds", "v5", 6, "", "v4i", "2000-01-02T00:00:00Z", "")}
		}, map[string]string{"v4": march}},
		{"at the time the version deleted counted from", func(t *testing.T) []*manifest.Manifest {
			return []*manifest.Manifest{version3053(t, "ds", "v2", 2, "", "", "2027-01-01T00:00:00Z", ""),
				version3053(t, "ds", "v3", 3, "v2", "", march, ""),
				version3053(t, "ds", "v3i", 4, "v3", "", y2000, ""),
				version3053(t, "ds", "v4", 5, "", "v3i", y2000, "")}
		}, map[string]string{"v4": "2027-01-01T00:00:00Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			for _, s := range deleteStamps(context.Background(), tc.finals(t), "v3") {
				got[s.m.UploadID] = s.at.UTC().Format(time.RFC3339)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestDeleteStamps_PlannedWithoutTheUndated pins the #3076 review, round 3:
// the plan counts no stamp a delete leaves undated for the versions after
// it, so v5, a full version that replaced v4, needs its own stamp once v4,
// which replaced v3, is left undated, and each undated version's time is the
// one it counts from with none of the undated versions' stamps stored.
func TestDeleteStamps_PlannedWithoutTheUndated(t *testing.T) {
	v3 := version3053(t, "ds", "v3", 3, "", "", "2026-03-11T00:30:00Z", "")
	v4 := version3053(t, "ds", "v4", 4, "", "v3", "2000-01-01T00:00:00Z", "")
	v5 := version3053(t, "ds", "v5", 5, "", "v4", "2000-01-02T00:00:00Z", "")
	finals := []*manifest.Manifest{v3, v4, v5}
	times := func(stamps []deleteStamp) map[string]string {
		got := map[string]string{}
		for _, s := range stamps {
			got[s.m.UploadID] = s.at.UTC().Format(time.RFC3339) + " from " + s.from.UTC().Format(time.RFC3339)
		}
		return got
	}
	assert.Equal(t, map[string]string{"v4": "2026-03-11T00:30:00Z from 2000-01-01T00:00:00Z"},
		times(planStamps(context.Background(), finals, "v3", nil)), "v5 counts from v4's stamp")
	assert.Equal(t, map[string]string{
		"v4": "2026-03-11T00:30:00Z from 2000-01-01T00:00:00Z",
		"v5": "2026-03-11T00:30:00Z from 2000-01-02T00:00:00Z",
	}, times(planStamps(context.Background(), finals, "v3", map[string]bool{"v4": true})), "v4 left undated")

	// v4 sealed and v5 read from a rooted key: neither can be stored, which
	// the plan finds before any request, and each is named with its time.
	v4.Encryption = &manifest.EncryptionMetadata{ManifestEncrypted: true}
	g := &deleteGuard{finals: finals, sources: map[string]manifest.ManifestSource{"v4": {Key: "p/uploads/v4/manifest.json.gz"}}}
	plan := checkDeleteStamps(context.Background(), nil, "b", "p", "v3", g)
	assert.Empty(t, plan.store)
	require.Len(t, plan.undated, 2)
	err := plan.refusal("v3", finals, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--as-of then counts version 4 (upload v4) from its own time, 2000-01-01T00:00:00Z")
	assert.Contains(t, err.Error(), "Nor can it store version 5 (upload v5), which counts from 2026-03-11T00:30:00Z "+
		"while upload v3 is there, and with --allow-undated-replacement from its own time, 2000-01-02T00:00:00Z")
	var warn bytes.Buffer
	plan.warn(&warn, "v3")
	assert.Contains(t, warn.String(), "leaves upload v4 (version 4) counted from its own time, 2000-01-01T00:00:00Z")
	assert.Contains(t, warn.String(), "leaves upload v5 (version 5) counted from its own time, 2000-01-02T00:00:00Z")
}

// TestDeleteStampRefusal_EscapesWhatS3Gave pins the #3076 review, round 6,
// finding 2: the refusal quotes why the stamp can't be stored, which may
// hold a key or an ETag a listing or a read gave verbatim, and printed it
// raw on stderr. It is now escaped as one line, and still unwraps to why.
func TestDeleteStampRefusal_EscapesWhatS3Gave(t *testing.T) {
	v4 := version3053(t, "ds", "v4", 4, "", "v3", "2000-01-01T00:00:00Z", "")
	key := "p/uploads/v4/\x1b[2Jmanifest.json\nversion 9 (upload v9) is stored"
	cause := &unstampable{why: "its manifest isn't the one delete checked (listed at " + key + " with ETag \"e\x07\")",
		then: "run delete again"}
	err := deleteStampRefusal("v3", deleteStamp{m: v4, at: v4.CreatedAt.Add(time.Hour), from: v4.CreatedAt},
		[]*manifest.Manifest{v4}, nil, cause)
	require.Error(t, err)
	msg := err.Error()
	assert.NotContains(t, msg, "\x1b", "no raw ESC")
	assert.NotContains(t, msg, "\x07", "no raw BEL")
	assert.NotContains(t, msg, "\n", "one line")
	assert.Contains(t, msg, termsafe.Line(key), "the key, escaped")
	var u *unstampable
	require.ErrorAs(t, err, &u, "it still unwraps to why")
	assert.Same(t, cause, u)

	// The #3076 review, round 7: and the upload ID a version continues
	// through, which a listing gave (deleteStamp.how).
	via := "v3i\x1b]0;owned\x07\nversion 9"
	v4i := version3053(t, "ds", "v4", 4, "", via, "2000-01-01T00:00:00Z", "")
	err = deleteStampRefusal("v3", deleteStamp{m: v4i, at: v4i.CreatedAt.Add(time.Hour), from: v4i.CreatedAt},
		[]*manifest.Manifest{v4i}, nil, &unstampable{why: "its manifest is encrypted"})
	require.Error(t, err)
	msg = err.Error()
	assert.NotContains(t, msg, "\x1b", "no raw ESC")
	assert.NotContains(t, msg, "\x07", "no raw BEL")
	assert.NotContains(t, msg, "\n", "one line")
	assert.Contains(t, msg, "which it continues through upload "+termsafe.Line(via))
}
