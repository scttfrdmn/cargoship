//go:build integration

package cmd

import (
	"context"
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
func TestRunOneSync_RefusesACacheRecordBelowTheFloor(t *testing.T) {
	for _, rec := range []struct {
		name string
		// plant saves the record, as this build writes it, of p's watch path,
		// whose first version is v1, and returns its file.
		plant func(t *testing.T, p syncRunParams, v1 *manifest.Manifest) string
	}{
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
		for _, force := range []bool{false, true} {
			name := rec.name
			if force {
				name += ", --force"
			}
			t.Run(name, func(t *testing.T) {
				e := newUploadEmulator(t)
				ctx := context.Background()
				src := tenFileTree(t)
				p := fleetCycleParams(t, e, src, fleetRoleS3(e.s3, "writers/w1", nil))
				_, err := runOneSync(ctx, p)
				require.NoError(t, err)
				vs := deletionTestVersions(t, e, p.prefix)
				require.Len(t, vs, 1)
				path := rec.plant(t, p, vs[0])
				asV057File(t, path)
				before, err := os.ReadFile(path) // #nosec G304 -- the test's own file
				require.NoError(t, err)
				touchFile(t, src, "f0.txt", "cargoship-test 3166, changed\n", time.Now().Add(-time.Hour))
				stored := e.keys(t, p.prefix+"/")

				p.force = force
				res, err := runOneSync(ctx, p)
				require.Error(t, err, "a cycle went on past a %s record v0.57.0 wrote: %+v", rec.name, res)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
				assert.ErrorIs(t, err, floor.ErrBelow)
				assert.Contains(t, err.Error(), path+": "+floor.Message, "the refusal names the record")
				assert.Equal(t, stored, e.keys(t, p.prefix+"/"), "nothing is uploaded")
				after, err := os.ReadFile(path) // #nosec G304 -- the test's own file
				require.NoError(t, err)
				assert.Equal(t, string(before), string(after), "the refused record is left as it was")
			})
		}
	}
}
