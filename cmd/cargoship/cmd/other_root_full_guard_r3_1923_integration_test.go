//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRunOneSync_ACycleWithNoCountRecordsNoneTheDatasetRefuses pins #1928's
// review round 3 (I1), the reviewer's three cycles. Every cycle that went
// ahead recorded its count, a cycle with no changes included. Without
// track_deletes, a partly mounted source whose remaining file is unchanged
// is one, so (1) v1 holds 4 files and the cache no count, (2) 3 files go
// missing and the cycle with no changes records a count of 1, and (3) a
// change gets a 1-file full version through, checked against that count.
// With no manifest cache, (3) is refused, so a cache made the check weaker.
// A scan the dataset would refuse as a full version records no count now,
// nor the lock that marks one written, and the cycle says so in the
// heartbeat, so (3) is checked against the dataset. A record that can't be
// used, also checked against the dataset, isn't replaced by such a count
// either.
func TestRunOneSync_ACycleWithNoCountRecordsNoneTheDatasetRefuses(t *testing.T) {
	for _, c := range []struct {
		name     string
		unusable bool
	}{{name: "never recorded"}, {name: "a record that can't be used", unusable: true}} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			p, v1 := otherRootCycle1923(t, e) // (1)
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			p.manifestCache = store
			record := store.LastScanPath(cacheKeyFor(p))
			if c.unusable {
				require.NoError(t, os.WriteFile(record, []byte("{cargoship-test 1928 r3"), 0o600))
			}

			// (2) 3 files go missing: without track_deletes, no changes.
			for _, rel := range []string{"a.txt", "sub/b.txt", "c.txt"} {
				require.NoError(t, os.Remove(filepath.Join(p.sourcePath, filepath.FromSlash(rel))))
			}
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.True(t, res.NoChanges)
			t.Log(res.ScanWarning)
			assert.Contains(t, res.ScanWarning, "found 1 file, and 3 of the 4 files of the dataset as of upload "+v1+
				" aren't among them (75%, over the 50% cap). This writer has recorded no count of the files its cycles "+
				"found here, so none is recorded from this scan")
			assert.Contains(t, res.ScanWarning, "raise the cap with max_delete_percent on this watch path in the config "+
				"for one cycle")
			if c.unusable {
				data, err := os.ReadFile(record)
				require.NoError(t, err)
				assert.Equal(t, "{cargoship-test 1928 r3", string(data), "the record isn't replaced")
			} else {
				assert.NoFileExists(t, record, "no count is recorded")
				assert.NoFileExists(t, record+".lock", "nor the lock that marks one written")
			}

			// (3) a change: the full version is checked against the dataset.
			touchFile(t, p.sourcePath, "d.txt", "cargoship-test 1928 r3 d, v2\n", time.Now().Add(-time.Hour))
			_, err = runOneSync(ctx, p)
			var capErr *manifest.DeletionCapError
			require.ErrorAs(t, err, &capErr, "a full version without 3 of the dataset's 4 files: %v", err)
			t.Log(err)
			assert.Equal(t, v1, capErr.PreviousUploadID)
			assert.Equal(t, 4, capErr.PreviousFiles, "checked against the dataset")
			assert.Equal(t, 3, capErr.Deleted)
			assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no version is written")
		})
	}
}

// TestRunOneSync_ALockAloneMarksNoRecord pins #1928 review round 3's N1.
// UpdateLastScan creates the record's lock before it saves the record, and
// the lock alone marked a record written, so a crash or a full disk between
// the two left a key that read as an operator's reset, checked for an empty
// source only: a 1-of-4 full version in place of another root went through.
// Only a saved record marks the lock now.
func TestRunOneSync_ALockAloneMarksNoRecord(t *testing.T) {
	e := newUploadEmulator(t)
	p, v1 := otherRootCycle1923(t, e)
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	p.manifestCache = store
	lock := store.LastScanPath(cacheKeyFor(p)) + ".lock"
	require.NoError(t, os.WriteFile(lock, nil, 0o600), "as a crash between the lock and the save leaves")
	for _, rel := range []string{"a.txt", "sub/b.txt", "c.txt"} {
		require.NoError(t, os.Remove(filepath.Join(p.sourcePath, filepath.FromSlash(rel))))
	}
	touchFile(t, p.sourcePath, "d.txt", "cargoship-test 1928 r3 d, v2\n", time.Now().Add(-time.Hour))

	_, err = runOneSync(context.Background(), p)
	var capErr *manifest.DeletionCapError
	require.ErrorAs(t, err, &capErr, "a full version without 3 of the dataset's 4 files: %v", err)
	t.Log(err)
	assert.Equal(t, v1, capErr.PreviousUploadID)
	assert.Equal(t, 4, capErr.PreviousFiles, "checked against the dataset")
	assert.ErrorContains(t, err, "for this one cycle (100 turns it off), and put it back once the full version is "+
		"written: this writer has recorded no count")
	assert.Len(t, deletionTestVersions(t, e, p.prefix), 1, "no version is written")
}
