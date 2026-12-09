//go:build integration

package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// assertRecordedWhereStored checks that the budget store holds an accrual
// entry, and that each one records the location its upload is stored
// under, prefix in the emulator bucket, in UploadLocation's form (#1472, the
// #1444 plan's PR 4): its objects are under that location's uploads/<id>/.
// A delete there then closes it, and reconcile checks it unasked.
func (e *uploadEmulator) assertRecordedWhereStored(t *testing.T, prefix string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	entries := mgr.AccrualLedger().Entries
	require.NotEmpty(t, entries, "the upload must be recorded")
	want := cost.UploadLocation(e.bucket, prefix)
	stored := e.keys(t, manifest.NormalizePrefix(prefix))
	for _, en := range entries {
		assert.Equal(t, want, en.Location, "upload %s's %s entry", en.UploadID, en.Class)
		under := manifest.UploadsPrefix(prefix) + en.UploadID + "/"
		assert.NotEmpty(t, firstWithPrefix(stored, under), "upload %s is stored under %s", en.UploadID, under)
	}
}

// firstWithPrefix is the first of keys that starts with prefix, or "".
func firstWithPrefix(keys []string, prefix string) string {
	for _, k := range keys {
		if strings.HasPrefix(k, prefix) {
			return k
		}
	}
	return ""
}

// TestRecordSites_RecordTheUploadsLocation: every command that records an
// upload's cost records where it is stored on its accrual entries: upload,
// create upload, migrate, sync and a ghostship cycle. (cargoship resume,
// upload --resume and create upload --resume: TestResumes_RecordTheWholeUpload.)
// They recorded none, so a delete couldn't tell which copy an entry stood
// for, and reconcile checked it only under a --location given. With
// --writer-id the location is the writer's prefix, writers/<id>/ under the
// one given, which a ghostship scuttle's deletion matches exactly. Each
// also records what S3 stores of the upload, which its storage is priced on
// (#1702): no record site set it.
//
// #2094's review: each site runs on a direct tree, whose objects are its
// files, so what S3 stores is the raw size, and on a chunked one, whose
// compressed chunks S3 stores below it, which is what tells a site that
// records the raw size from one that records what S3 stores. Every case ran
// direct, and a site recording result.TotalBytes passed. migrate always
// packs chunks.
func TestRecordSites_RecordTheUploadsLocation(t *testing.T) {
	stamp := func(name string) string { return fmt.Sprintf("loc-%s-%d", name, time.Now().UnixNano()) }
	uploadChunked := []string{"--direct-upload=false"}
	for _, tc := range []struct {
		name string
		// run runs the command with extra, the flags that pack chunks, when
		// the tree is chunked.
		run func(t *testing.T, e *uploadEmulator, src, prefix string, extra []string) error
		// chunked is the flags that pack the command's upload into chunks;
		// nil for one that always does.
		chunked []string
		// spelled is how the command is given the prefix, when not as it is.
		spelled func(prefix string) string
		// stored is where the command stores the upload, when not the prefix.
		stored func(prefix string) string
	}{
		{name: "upload", chunked: uploadChunked, run: func(t *testing.T, e *uploadEmulator, src, prefix string, extra []string) error {
			out, err := e.upload(t, src, prefix, append([]string{"--project", "p"}, extra...)...)
			if err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		}},
		{name: "upload with no project, into the store", chunked: uploadChunked,
			run: func(t *testing.T, e *uploadEmulator, src, prefix string, extra []string) error {
				out, err := e.upload(t, src, prefix, extra...) // it records because a store exists (#1211)
				if err != nil {
					return fmt.Errorf("%w: %s", err, out)
				}
				return nil
			}},
		{name: "upload with a writer id", chunked: uploadChunked, stored: func(p string) string { return pipeline.WriterPrefix(p, "w-loc") },
			run: func(t *testing.T, e *uploadEmulator, src, prefix string, extra []string) error {
				out, err := e.upload(t, src, prefix, append([]string{"--project", "p", "--writer-id", "w-loc"}, extra...)...)
				if err != nil {
					return fmt.Errorf("%w: %s", err, out)
				}
				return nil
			}},
		{name: "upload to a prefix spelled with slashes", chunked: uploadChunked, spelled: func(p string) string { return p + "/" },
			run: func(t *testing.T, e *uploadEmulator, src, prefix string, extra []string) error {
				out, err := e.upload(t, src, prefix, append([]string{"--project", "p"}, extra...)...)
				if err != nil {
					return fmt.Errorf("%w: %s", err, out)
				}
				return nil
			}},
		{name: "create upload", chunked: []string{"--shards", "2"},
			run: func(t *testing.T, e *uploadEmulator, src, prefix string, extra []string) error {
				out, err := e.createUpload(t, append([]string{src, "--prefix", prefix, "--project", "p"}, extra...)...)
				if err != nil {
					return fmt.Errorf("%w: %s", err, out)
				}
				return nil
			}},
		{name: "migrate", run: func(t *testing.T, e *uploadEmulator, _, prefix string, _ []string) error {
			key := fmt.Sprintf("legacy/loc-%d.tar.gz", time.Now().UnixNano())
			putLegacyArchive(t, e, key, migrateSource("loc"))
			out, err := e.runMigrate(t, key, prefix, "--project", "p")
			if err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		}},
		{name: "sync", chunked: []string{"--shard-count", "2"},
			run: func(t *testing.T, e *uploadEmulator, src, prefix string, extra []string) error {
				return runSyncCmd(t, e, src, prefix, append([]string{"--project", "p"}, extra...)...)
			}},
		{name: "sync with a writer id", chunked: []string{"--shard-count", "2"},
			stored: func(p string) string { return pipeline.WriterPrefix(p, "w-loc") },
			run: func(t *testing.T, e *uploadEmulator, src, prefix string, extra []string) error {
				return runSyncCmd(t, e, src, prefix, append([]string{"--project", "p", "--writer-id", "w-loc"}, extra...)...)
			}},
		{name: "a ghostship cycle", chunked: []string{"--shard-count"},
			run: func(t *testing.T, e *uploadEmulator, src, prefix string, extra []string) error {
				mgr, err := loadCostManager(context.Background())
				require.NoError(t, err)
				abs, err := filepath.Abs(src)
				require.NoError(t, err)
				p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix, sourcePath: abs, region: testRegion,
					writerID: "w-loc", projectID: "p", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
					costMgr: mgr, chunkFlags: extra} // a flag set on ghostship run's line packs chunks (#1647)
				res, err := runOneSync(context.Background(), p)
				if err != nil {
					return err
				}
				require.NotNil(t, res.Result)
				assert.Empty(t, res.CostNote)
				return nil
			}},
	} {
		for _, mode := range []string{"direct", "chunked"} {
			if mode == "direct" && tc.chunked == nil {
				continue
			}
			t.Run(tc.name+", "+mode, func(t *testing.T) {
				e := newUploadEmulator(t)
				useBudgetStore(t)
				runBudgetCmd(t, "set", "p", "--volume", "1")
				prefix := stamp(strings.ReplaceAll(tc.name, " ", "-"))
				given := prefix
				if tc.spelled != nil {
					given = tc.spelled(prefix)
				}
				var extra []string
				if mode == "chunked" {
					extra = tc.chunked
				}
				require.NoError(t, tc.run(t, e, budgetSource(t), given, extra))
				if tc.stored != nil {
					prefix = tc.stored(prefix)
				}
				e.assertRecordedWhereStored(t, prefix)
				e.assertPricedOnWhatS3Stores(t, prefix)
				assertStoredAgainstRaw(t, mode == "chunked")
			})
		}
	}
}

// assertStoredAgainstRaw checks that every accrual entry records a stored
// size (#1702): below its raw size when chunked, which the chunks' zstd
// compresses, and the raw size when direct, whose objects are its files.
func assertStoredAgainstRaw(t *testing.T, chunked bool) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	for _, en := range mgr.AccrualLedger().Entries {
		require.Positive(t, en.StoredBytes, "upload %s's %s entry records what S3 stores", en.UploadID, en.Class)
		if chunked {
			assert.Less(t, en.StoredBytes, en.RawBytes, "upload %s's %s entry: its chunks are compressed", en.UploadID, en.Class)
			continue
		}
		assert.Equal(t, en.RawBytes, en.StoredBytes, "upload %s's %s entry: its objects are its files", en.UploadID, en.Class)
	}
}
