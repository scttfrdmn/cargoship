//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// asOfFullChain3005 syncs the chain of #3005 under prefix and dates it as
// the issue does: v1 to v3, of March 2026, then v4, a sync --force that
// records it replaced v3, and v5 built on v4, both recorded by a writer whose
// clock read 2000. It returns the versions' upload IDs, oldest first, and the
// dataset's ID.
func (e *uploadEmulator) asOfFullChain3005(t *testing.T, prefix string) (ids []string, dataset string) {
	t.Helper()
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3005 a\n", "b.txt": "cargoship-test 3005 b\n"})
	p := filepath.Join(src, "a.txt")
	for i := range 5 {
		if i > 0 {
			require.NoError(t, os.WriteFile(p, []byte(fmt.Sprintf("cargoship-test 3005 a, edit %d\n", i)), 0o600))
			mt := time.Now().Add(time.Duration(i) * 5 * time.Minute)
			require.NoError(t, os.Chtimes(p, mt, mt))
		}
		var args []string
		if i == 3 {
			args = append(args, "--force")
		}
		require.NoError(t, e.sync(t, src, prefix, args...))
	}
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 5)
	sort.Slice(vs, func(i, j int) bool { return vs[i].VersionOrdinal < vs[j].VersionOrdinal })
	for i, m := range vs {
		ids = append(ids, m.UploadID)
		require.Equal(t, i+1, m.VersionOrdinal)
	}
	require.Empty(t, vs[3].PreviousManifestID, "v4 is a full version")
	require.Equal(t, vs[2].UploadID, vs[3].ReplacesManifestID, "v4 records it replaced v3")
	require.Equal(t, vs[3].UploadID, vs[4].PreviousManifestID, "v5 builds on v4")
	for i, day := range []string{"2026-03-08T12:00:00Z", "2026-03-09T12:00:00Z", "2026-03-11T00:30:00Z",
		"2000-01-01T00:00:00Z", "2000-01-02T00:00:00Z"} {
		at, err := time.Parse(time.RFC3339, day)
		require.NoError(t, err)
		vs[i].CreatedAt = at
		require.NoError(t, vs[i].UploadToS3(ctx, e.s3, true))
	}
	dataset, err := manifest.DatasetIDOf(ctx, vs[0], nil)
	require.NoError(t, err)
	return ids, dataset
}

// asOf3005 is the version restore --dataset-id --as-of day picks, by its
// upload ID, or its error.
func (e *uploadEmulator) asOf3005(t *testing.T, prefix, dataset, day string) string {
	t.Helper()
	asOf, err := parseAsOf(day, time.UTC)
	require.NoError(t, err)
	m, err := resolveDatasetVersion(context.Background(), io.Discard, e.s3, nil, e.bucket, prefix, dataset, 0, asOf)
	if err != nil {
		return err.Error()
	}
	return m.UploadID
}

// TestPrune_AsOfAFullVersionAfterAPrune pins #3005: #2886 dates a full
// version by the version it records it replaced, which only works while that
// version is a member. A prune that removed it left the full version dated
// by its own clock, which was behind, so restore --as-of a date before the
// version it replaced picked the full version, or a version built on it.
//   - --keep-last 2 kept v4, the full version, as it was.
//   - --keep-last 1 compacted v5 with v4, and the compaction recorded the
//     newest CreatedAt of the two, from 2000.
//
// Now prune stores v4 again recording the time it counted from (not_before),
// and a compaction counts from the time the version counted from before the
// prune.
func TestPrune_AsOfAFullVersionAfterAPrune(t *testing.T) {
	e := newUploadEmulator(t)
	const none = "has no version at or before"

	t.Run("keep-last 2, then keep-last 1", func(t *testing.T) {
		const prefix = "prune-3005-keep2"
		ids, dataset := e.asOfFullChain3005(t, prefix)
		require.Equal(t, ids[1], e.asOf3005(t, prefix, dataset, "2026-03-10"), "before the prune")

		// The dry run names the stamp, and stores nothing.
		keys, body := e.keys(t, prefix), e.manifestBody(t, prefix, ids[3])
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
		require.NoError(t, err, "%s\n%s", stdout, stderr)
		assert.Contains(t, stdout, "  Stamp: upload "+ids[3]+" is stored again recording that --as-of counts it from "+
			"2026-03-11T00:30:00Z")
		assert.ElementsMatch(t, keys, e.keys(t, prefix))
		assert.Equal(t, body, e.manifestBody(t, prefix, ids[3]))

		out, err := e.pruneKeeping(t, prefix, dataset, 2)
		assert.Contains(t, out, "✅ Stored upload "+ids[3]+" again, recording that --as-of counts it from 2026-03-11T00:30:00Z.")
		require.NoError(t, err, out)
		assert.Contains(t, e.asOf3005(t, prefix, dataset, "2026-03-10"), none,
			"v4 and v5 hold v3's change of 2026-03-11")
		assert.Contains(t, e.asOf3005(t, prefix, dataset, "2001-01-01"), none)
		assert.Equal(t, ids[4], e.asOf3005(t, prefix, dataset, "2026-03-11"))

		v4 := e.manifestOf(t, prefix, ids[3])
		assert.Equal(t, "2026-03-11T00:30:00Z", v4.NotBefore.UTC().Format(time.RFC3339), "v3's time, recorded on v4")
		assert.Equal(t, "2000-01-01T00:00:00Z", v4.CreatedAt.UTC().Format(time.RFC3339), "v4's own time is kept")
		assert.Empty(t, v4.PreviousManifestID)
		assert.Nil(t, v4.Compaction, "v4 isn't compacted")

		// A prune after that compacts v5 with v4, and counts it from the
		// time v4 records.
		out, err = e.pruneKeeping(t, prefix, dataset, 1)
		require.NoError(t, err, out)
		assert.Contains(t, e.asOf3005(t, prefix, dataset, "2026-03-10"), none)
		assert.Equal(t, ids[4], e.asOf3005(t, prefix, dataset, "2026-03-11"))
	})

	t.Run("keep-last 1", func(t *testing.T) {
		const prefix = "prune-3005-keep1"
		ids, dataset := e.asOfFullChain3005(t, prefix)
		out, err := e.pruneKeeping(t, prefix, dataset, 1)
		require.NoError(t, err, out)
		assert.Contains(t, e.asOf3005(t, prefix, dataset, "2026-03-10"), none)
		assert.Contains(t, e.asOf3005(t, prefix, dataset, "2001-01-01"), none)
		assert.Equal(t, ids[4], e.asOf3005(t, prefix, dataset, "2026-03-11"))
		v5 := e.manifestOf(t, prefix, ids[4])
		require.NotNil(t, v5.Compaction, "v5 is compacted")
		assert.Equal(t, "2026-03-11T00:30:00Z", v5.Compaction.NewestCreatedAt.UTC().Format(time.RFC3339))
	})
}

// TestPrune_RefusesAStampItCantStore pins #3005's refusal: a kept version
// whose manifest prune can't store again with the time it counts from
// stops the prune before anything is deleted, in a dry run too, and the
// refusal names the version, says why, and gives a --keep-last that keeps
// the version it continues, which works.
func TestPrune_RefusesAStampItCantStore(t *testing.T) {
	e := newUploadEmulator(t)
	header := func(id string, set map[string]string) *raceStep {
		return &raceStep{every: true, match: isManifestHead(id),
			serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, r)
				maps.Copy(w.Header(), rec.Header())
				for k, v := range set {
					w.Header().Set(k, v)
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
			}}
	}
	until := time.Now().Add(240 * time.Hour).UTC().Format(time.RFC3339)
	for _, tc := range []struct {
		name   string
		step   func(v4 string) *raceStep
		dryRun bool // refused in a dry run too
		want   []string
	}{
		{"a legal hold", func(v4 string) *raceStep {
			return header(v4, map[string]string{"x-amz-object-lock-legal-hold": "ON"})
		}, true, []string{"legal hold", "once the legal hold is removed"}},
		{"retention", func(v4 string) *raceStep {
			return header(v4, map[string]string{"x-amz-object-lock-mode": "COMPLIANCE",
				"x-amz-object-lock-retain-until-date": until})
		}, true, []string{"retention (COMPLIANCE mode) until " + until}},
		{"a write S3 refuses", func(v4 string) *raceStep {
			return &raceStep{every: true, match: isManifestWrite(v4), status: http.StatusForbidden}
		}, false, []string{"storing its manifest again failed", "AccessDenied", "s3:PutObject on s3://"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "prune-3005-refused-" + strings.ReplaceAll(tc.name, " ", "-")
			ids, dataset := e.asOfFullChain3005(t, prefix)
			v4 := ids[3]
			before := e.keys(t, prefix)
			body := e.manifestBody(t, prefix, v4)
			step := tc.step(v4)
			raceProxy(t, step)

			check := func(t *testing.T, out string, err error, refusing string) {
				t.Helper()
				require.Error(t, err, out)
				msg := err.Error()
				t.Log(msg)
				assert.Contains(t, msg, refusing)
				assert.Contains(t, msg, fmt.Sprintf("kept version 4 (upload %s)", v4))
				assert.Contains(t, msg, "Prune can't store it: ")
				assert.Contains(t, msg, fmt.Sprintf("version 3 (upload %s), which it records it replaced", ids[2]))
				assert.Contains(t, msg, "2026-03-11T00:30:00Z")
				assert.Contains(t, msg, "--keep-last 3")
				for _, w := range tc.want {
					assert.Contains(t, msg, w)
				}
				assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is deleted")
				assert.Equal(t, body, e.manifestBody(t, prefix, v4), "v4's manifest is as it was")
			}
			_, _, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
			if tc.dryRun {
				check(t, "", err, "refusing to prune dataset "+dataset+", so nothing was changed")
			} else {
				require.NoError(t, err, "the dry run writes nothing, so S3 refuses nothing")
			}
			out, err := e.pruneKeeping(t, prefix, dataset, 2)
			if tc.dryRun {
				check(t, out, err, "refusing to prune dataset "+dataset+", so nothing was changed")
			} else {
				check(t, out, err, "stopped pruning dataset "+dataset+", and nothing is deleted")
			}

			// The --keep-last it names keeps v3, so v4 needs no stamp.
			out, err = e.pruneKeeping(t, prefix, dataset, 3)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "Stamp:")
			assert.Equal(t, body, e.manifestBody(t, prefix, v4))
			assert.Contains(t, e.asOf3005(t, prefix, dataset, "2026-03-10"), "has no version at or before",
				"v3, compacted, holds v2's files and its own change of 2026-03-11")
			assert.Equal(t, ids[4], e.asOf3005(t, prefix, dataset, "2026-03-11"))
			step.off.Store(true)
		})
	}
}
