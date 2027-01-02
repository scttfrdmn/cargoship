//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRunOneSync_RefusesACacheRecordBelowTheFloor pins #3166 review round
// 2: the records a writer's manifest cache keeps beside its entry, a pending
// version, the last scan and the versions it found rewritten, as v0.57.0
// wrote them, carry no format floor. A cycle refuses one, exit 1, naming it
// with the floor's message, before it uploads anything, and leaves it as it
// was, --force too: that writes over them. The entry's refusal was the only
// one: a pending version refused was a warning, and no version was looked
// for; a rewrites record refused was taken for data gone, and every file
// uploaded again as a full version; a last scan refused was no count, and
// written over.
//
// #3166 review round 3, finding 4: the entry too, which a cycle refused
// only where S3 denied it its manifests, and the cache stood in: one that
// read S3, as these do, or ran with --force, stored a version and wrote its
// entry over the refused one, and exited 0. And one a later release wrote
// is refused with the way on from it, to upgrade, and not to remove it;
// one a release before v0.58.0 wrote, with moving it aside, then a `sync
// --force`.
func TestRunOneSync_RefusesACacheRecordBelowTheFloor(t *testing.T) {
	for _, rec := range []struct {
		name string
		// plant saves the record, as this build writes it, of p's watch path,
		// whose first version is v1, and returns its file.
		plant func(t *testing.T, p syncRunParams, v1 *manifest.Manifest) string
	}{
		{"entry", func(t *testing.T, p syncRunParams, _ *manifest.Manifest) string {
			path := p.manifestCache.EntryPath(cacheKeyFor(p))
			require.FileExists(t, path, "the first cycle cached its version")
			return path
		}},
		{"pending", func(t *testing.T, p syncRunParams, v1 *manifest.Manifest) string {
			k := cacheKeyFor(p)
			sent := manifest.ObjectStamp{Key: manifest.UploadKey(p.prefix, "20261231-3166cccc00000001",
				manifest.ManifestFileNameGZ), Size: 512, ETag: `"0123"`}
			require.NoError(t, p.manifestCache.SavePending(k, manifestcache.Pending{Base: v1.UploadID, Sent: sent}, v1))
			return p.manifestCache.PendingPath(k)
		}},
		{"last scan", func(t *testing.T, p syncRunParams, _ *manifest.Manifest) string {
			path := p.manifestCache.LastScanPath(cacheKeyFor(p))
			require.FileExists(t, path, "the first cycle recorded its count")
			return path
		}},
		{"rewrites", func(t *testing.T, p syncRunParams, v1 *manifest.Manifest) string {
			k := cacheKeyFor(p)
			require.NoError(t, p.manifestCache.SaveRewrites(k, []manifestcache.Rewrite{{UploadID: v1.UploadID,
				Objects: []string{manifest.UploadKey(p.prefix, v1.UploadID, "shard-0/chunk-0.tar.zst")}, At: time.Now()}}))
			return p.manifestCache.RewritesPath(k)
		}},
	} {
		for _, c := range []struct {
			force   bool
			mark    string // the floor of the release that wrote it
			readsS3 bool   // the writer reads its manifests; else S3 denies it them, and the cache stands in
		}{
			{false, "", false}, {true, "", false}, {false, laterMark, false}, {true, laterMark, false},
			{false, "", true}, {true, "", true}, {false, laterMark, true}, {true, laterMark, true},
		} {
			force := c.force
			name := rec.name
			if force {
				name += ", --force"
			}
			if c.mark != "" {
				name += ", a later release's"
			}
			if c.readsS3 {
				name += ", S3 read"
			}
			t.Run(name, func(t *testing.T) {
				e := newUploadEmulator(t)
				ctx := context.Background()
				src := tenFileTree(t)
				client := fleetRoleS3(e.s3, "writers/w1", nil)
				if c.readsS3 {
					client = e.s3
				}
				p := fleetCycleParams(t, e, src, client)
				_, err := runOneSync(ctx, p)
				require.NoError(t, err)
				vs := deletionTestVersions(t, e, p.prefix)
				require.Len(t, vs, 1)
				path := rec.plant(t, p, vs[0])
				asFloorFile(t, path, c.mark)
				before, err := os.ReadFile(path) // #nosec G304 -- the test's own file
				require.NoError(t, err)
				touchFile(t, src, "f0.txt", "cargoship-test 3166, changed\n", time.Now().Add(-time.Hour))
				stored := e.keys(t, p.prefix+"/")

				p.force = force
				res, err := runOneSync(ctx, p)
				require.Error(t, err, "a cycle went on past a %s record the floor refuses: %+v", rec.name, res)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				assertCacheFloorWay(t, err, p, path, c.mark)
				assert.Equal(t, stored, e.keys(t, p.prefix+"/"), "nothing is uploaded")
				after, err := os.ReadFile(path) // #nosec G304 -- the test's own file
				require.NoError(t, err)
				assert.Equal(t, string(before), string(after), "the refused record is left as it was")
			})
		}
	}
}

// assertCacheFloorWay checks err, a cycle's refusal of path, a record of
// p's manifest cache that a release whose floor is mark wrote, for the way
// on from it (#3166 review round 3): to upgrade, from a later release's,
// and nothing that says to remove it; from v0.57.0's (mark ""), to move it
// aside, then to run `sync --force`.
func assertCacheFloorWay(t *testing.T, err error, p syncRunParams, path, mark string) {
	t.Helper()
	if mark != "" {
		assert.ErrorIs(t, err, floor.ErrNewer)
		assert.Contains(t, err.Error(), path+": its format_floor is ", "the refusal names the record")
		assert.Contains(t, err.Error(), "upgrade cargoship to read it")
		assert.NotContains(t, err.Error(), "move each file", "nothing says to move a later release's record")
		assert.NotContains(t, err.Error(), "remove", "nor to remove it")
		return
	}
	assert.ErrorIs(t, err, floor.ErrBelow)
	assert.Contains(t, err.Error(), path+": "+floor.Message, "the refusal names the record")
	assert.Contains(t, err.Error(), "To go on with this release, move each file named here out of the manifest "+
		"cache directory, "+p.manifestCache.Dir()+". If s3://") // #3166 review round 10: the uploads' step
	assert.Contains(t, err.Error(), ". Then run `")
	assert.Contains(t, err.Error(), "cargoship sync --force")
}

// TestRunOneSync_RefusesAnEntryAsWritten pins #3166 review round 3, finding
// 3, and #3170's review, finding 5. The entry an agent before v0.52.0 kept
// under the watch path as written (#1939) was moved to the key of the
// absolute path; round 3 refused it first, before it moved or uploaded
// anything. #3170 removed the move, and the look for it went with it, so a
// write-only writer found no entry under the absolute path's key, and
// started a new dataset of the path without a word. The cycle still looks,
// and refuses it, exit 1, with the floor's way on, and the file is as it
// was, where it was.
func TestRunOneSync_RefusesAnEntryAsWritten(t *testing.T) {
	for _, mark := range []string{"", laterMark} {
		name := "v0.57.0"
		if mark != "" {
			name = "a later release"
		}
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			src := tenFileTree(t)
			p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
			_, err := runOneSync(ctx, p)
			require.NoError(t, err)

			// The entry, as the agent that kept it under the path as written
			// stored it there, and none under the absolute path's key.
			k := cacheKeyFor(p)
			from := k
			from.SourcePath = "data"
			entry, asWritten := p.manifestCache.EntryPath(k), p.manifestCache.EntryPath(from)
			data, err := os.ReadFile(entry) // #nosec G304 -- the test's own file
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &fields))
			fields["key"], err = json.Marshal(from)
			require.NoError(t, err)
			data, err = json.Marshal(fields)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(asWritten, data, 0o600))
			require.NoError(t, os.Remove(entry))
			before := string(asFloorFile(t, asWritten, mark))
			touchFile(t, src, "f0.txt", "cargoship-test 3170, changed\n", time.Now().Add(-time.Hour))
			stored := e.keys(t, p.prefix+"/")

			p.cacheKeyAsWritten = "data"
			res, err := runOneSync(ctx, p)
			require.Error(t, err, "a cycle went on past the entry as written: %+v", res)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assertCacheFloorWay(t, err, p, asWritten, mark)
			after, err := os.ReadFile(asWritten) // #nosec G304 -- the test's own file
			require.NoError(t, err, "the entry is where it was")
			assert.Equal(t, before, string(after), "and as it was")
			assert.NoFileExists(t, entry, "nothing is written under the absolute path's key")
			assert.Equal(t, stored, e.keys(t, p.prefix+"/"), "nothing is uploaded")
		})
	}
}
