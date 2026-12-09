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
func TestRecordSites_RecordTheUploadsLocation(t *testing.T) {
	stamp := func(name string) string { return fmt.Sprintf("loc-%s-%d", name, time.Now().UnixNano()) }
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, e *uploadEmulator, src, prefix string) error
		// spelled is how the command is given the prefix, when not as it is.
		spelled func(prefix string) string
		// stored is where the command stores the upload, when not the prefix.
		stored func(prefix string) string
	}{
		{name: "upload", run: func(t *testing.T, e *uploadEmulator, src, prefix string) error {
			out, err := e.upload(t, src, prefix, "--project", "p")
			if err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		}},
		{name: "upload with no project, into the store", run: func(t *testing.T, e *uploadEmulator, src, prefix string) error {
			out, err := e.upload(t, src, prefix) // it records because a store exists (#1211)
			if err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		}},
		{name: "upload with a writer id", stored: func(p string) string { return pipeline.WriterPrefix(p, "w-loc") },
			run: func(t *testing.T, e *uploadEmulator, src, prefix string) error {
				out, err := e.upload(t, src, prefix, "--project", "p", "--writer-id", "w-loc")
				if err != nil {
					return fmt.Errorf("%w: %s", err, out)
				}
				return nil
			}},
		{name: "upload to a prefix spelled with slashes", spelled: func(p string) string { return p + "/" },
			run: func(t *testing.T, e *uploadEmulator, src, prefix string) error {
				out, err := e.upload(t, src, prefix, "--project", "p")
				if err != nil {
					return fmt.Errorf("%w: %s", err, out)
				}
				return nil
			}},
		{name: "create upload", run: func(t *testing.T, e *uploadEmulator, src, prefix string) error {
			out, err := e.createUpload(t, src, "--prefix", prefix, "--project", "p")
			if err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		}},
		{name: "migrate", run: func(t *testing.T, e *uploadEmulator, _, prefix string) error {
			key := fmt.Sprintf("legacy/loc-%d.tar.gz", time.Now().UnixNano())
			putLegacyArchive(t, e, key, migrateSource("loc"))
			out, err := e.runMigrate(t, key, prefix, "--project", "p")
			if err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		}},
		{name: "sync", run: func(t *testing.T, e *uploadEmulator, src, prefix string) error {
			return runSyncCmd(t, e, src, prefix, "--project", "p")
		}},
		{name: "sync with a writer id", stored: func(p string) string { return pipeline.WriterPrefix(p, "w-loc") },
			run: func(t *testing.T, e *uploadEmulator, src, prefix string) error {
				return runSyncCmd(t, e, src, prefix, "--project", "p", "--writer-id", "w-loc")
			}},
		{name: "a ghostship cycle", run: func(t *testing.T, e *uploadEmulator, src, prefix string) error {
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			abs, err := filepath.Abs(src)
			require.NoError(t, err)
			p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix, sourcePath: abs, region: testRegion,
				writerID: "w-loc", projectID: "p", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
				costMgr: mgr}
			res, err := runOneSync(context.Background(), p)
			if err != nil {
				return err
			}
			require.NotNil(t, res.Result)
			assert.Empty(t, res.CostNote)
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			runBudgetCmd(t, "set", "p", "--volume", "1")
			prefix := stamp(strings.ReplaceAll(tc.name, " ", "-"))
			given := prefix
			if tc.spelled != nil {
				given = tc.spelled(prefix)
			}
			require.NoError(t, tc.run(t, e, budgetSource(t), given))
			if tc.stored != nil {
				prefix = tc.stored(prefix)
			}
			e.assertRecordedWhereStored(t, prefix)
			e.assertPricedOnWhatS3Stores(t, prefix)
		})
	}
}
