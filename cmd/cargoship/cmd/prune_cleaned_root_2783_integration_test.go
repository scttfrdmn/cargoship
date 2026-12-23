//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chunkedOver2783 replaces m, the manifest of a version under prefix, with a
// chunked one, as anyone who may PutObject under the prefix can: that of a
// chunked upload of src to scratch, recording m's upload ID, dataset ID,
// version ordinal and time, so that it stays the version it replaces, its
// chunks stored again in m's root under prefix.
func (e *uploadEmulator) chunkedOver2783(t *testing.T, src, prefix, scratch string, m *manifest.Manifest) {
	t.Helper()
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+scratch, "--region", testRegion, "--ignore-budget",
		"--direct-upload=false")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, scratch)
	require.Len(t, ms, 1)
	c := ms[0]
	require.NotEmpty(t, c.Chunks)
	from, id := c.UploadID, m.UploadID
	for i := range c.Chunks {
		k := &c.Chunks[i]
		_, rest, ok := strings.Cut(k.S3Key, "uploads/"+from+"/")
		require.True(t, ok, "chunk key %q", k.S3Key)
		e.putObject(t, manifest.UploadKey(prefix, id, rest), string(e.object(t, manifest.UploadKey(scratch, from, rest))))
		k.S3Key = strings.Replace(k.S3Key, from, id, 1)
		if strings.HasPrefix(k.S3Key, scratch+"/") {
			k.S3Key = prefix + strings.TrimPrefix(k.S3Key, scratch)
		}
	}
	for i := range c.Shards {
		c.Shards[i].Prefix = manifest.UploadKey(prefix, id, fmt.Sprintf("shard-%d", c.Shards[i].ID))
		for j, k := range c.Shards[i].ChunkKeys {
			c.Shards[i].ChunkKeys[j] = strings.Replace(k, from, id, 1)
		}
	}
	c.UploadID, c.DatasetID, c.Prefix = id, m.DatasetID, prefix
	c.VersionOrdinal, c.CreatedAt = m.VersionOrdinal, m.CreatedAt
	require.NoError(t, c.UploadToS3(context.Background(), e.s3, true))
}

// twoVersions2783 uploads src to prefix in e twice, in mode (an upload
// flag), with the budget store recording both in project p: v1, which
// stored runs on, as asBeforeTheFix2052 lays one out, and v2, which stores
// each file again, recorded as a full version, so that `dataset prune
// --keep-last 1` deletes v1 whole and compacts nothing, whatever v1's
// manifest is made. It returns v1's manifest and the dataset's ID.
func (e *uploadEmulator) twoVersions2783(t *testing.T, src, prefix, mode string, stored func(id string)) (*manifest.Manifest,
	string) {
	t.Helper()
	ctx := context.Background()
	v1 := e.uploadedIDWith(t, src, prefix, mode, "--project", "p")
	if stored != nil {
		stored(v1)
	}
	for rel := range files2052 {
		touchFile(t, src, rel, "cargoship-test 2783 "+rel+", v2\n", time.Now().Add(time.Minute))
	}
	out, err := e.upload(t, src, prefix, mode, "--project", "p", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	v2 := ms[slices.IndexFunc(ms, func(m *manifest.Manifest) bool { return m.UploadID != v1 })]
	v2.SyncType, v2.PreviousManifestID = "full", ""
	require.NoError(t, v2.UploadToS3(ctx, e.s3, true))
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	ds, err := manifest.DatasetIDOf(ctx, m1, nil)
	require.NoError(t, err)
	return m1, ds
}

// storedOnDelete2783 points the commands at a proxy of the emulator that,
// at the first DeleteObjects, stores key in e before it forwards it, as a
// writer may once a prune has planned what it deletes. It returns what
// storing it returned, or an error when no DeleteObjects came.
func storedOnDelete2783(t *testing.T, e *uploadEmulator, key string) func() error {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var seen atomic.Bool
	errs := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("delete") && seen.CompareAndSwap(false, true) {
			_, err := e.s3.PutObject(r.Context(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
				Body: strings.NewReader("cargoship-test 2783 late\n")})
			errs <- err
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return func() error {
		select {
		case err := <-errs:
			return err
		default:
			return errors.New("no DeleteObjects came")
		}
	}
}

// TestPrune_KeepsAPrunedVersionsEntryOpenOnWhatItsCleanedRootHolds pins
// #2783 and #2832. v1, a direct upload before #2052 under x//y, stored its
// files under the prefix as path.Join cleaned it, x/y/uploads/v1/files/, and
// v2 stores both again, so `dataset prune --keep-last 1` prunes v1. Its
// budget record counted only what v1's manifest binds there
// (withCleanedCopies(cleanedFilesOf(...))), and anyone who may PutObject
// under the prefix can replace that manifest. Each case below found nothing
// of v1 left, and closed its entry whole, while what its root there holds
// stays billed, named by no manifest once prune deletes v1's, which errs
// low:
//
//   - a chunked manifest over v1 binds none of its files there (#2783, the
//     shape of #2688 in prune), so the record didn't list the root at all;
//   - a direct manifest recording one of v1's files there, of the v0.31.0
//     to v0.43.x layout, its files in the root itself, outside files/, had
//     the record count that one alone (#2832, hole 1);
//   - an object stored in the root once prune has planned, outside files/,
//     was counted for none (#2832, hole 3).
//
// An object named like a manifest of v1 at x/y in that root is no proof the
// rest is that upload's: the entry counts it all, and prune names the
// reconcile that judges it there and the close by hand, as delete and
// scuttle do (#2782, #2804).
//
// The root is the upload's whole on each path where it may have stored there
// now, as delete binds it (#2782), so the entry stays open on what is left.
func TestPrune_KeepsAPrunedVersionsEntryOpenOnWhatItsCleanedRootHolds(t *testing.T) {
	for i, tc := range []struct {
		name                       string
		chunked, flat, late, plant bool
	}{
		{name: "a chunked manifest over the pruned version", chunked: true},
		{name: "a chunked manifest over it, its root holding an object named like a manifest", chunked: true, plant: true},
		{name: "a direct manifest recording one of its files there, of the v0.31.0 to v0.43.x layout", flat: true},
		{name: "an object stored in the root once prune has planned", late: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newUploadEmulator(t)
			deletionStore(t)
			top := fmt.Sprintf("prune-2783-%d-%d", i, time.Now().UnixNano())
			prefix := top + "//y"
			src := writeSourceTree(t, files2052)
			m1, ds := e.twoVersions2783(t, src, prefix, "--force-direct-upload", func(id string) { e.asBeforeTheFix2052(t, prefix, id) })
			v1 := m1.UploadID
			root := manifest.UploadKey(top+"/y", v1, "")
			files := e.keys(t, strings.TrimSuffix(root, "/"))
			require.Len(t, files, len(files2052))

			left := files // what prune leaves in v1's root there
			stored := func() error { return nil }
			switch {
			case tc.chunked:
				e.chunkedOver2783(t, src, prefix, top+"/scratch", m1)
				if tc.plant {
					e.putObject(t, root+manifest.ManifestFileName, "{}")
					left = e.keys(t, strings.TrimSuffix(root, "/"))
					require.Len(t, left, len(files)+1)
				}
			case tc.flat:
				for i := range m1.Files {
					f := &m1.Files[i]
					to := root + strings.TrimPrefix(f.S3Key, root+"files/")
					require.NotEqual(t, f.S3Key, to, "%s isn't in files/", f.S3Key)
					e.putObject(t, to, string(e.object(t, f.S3Key)))
					e.deleteKeys(t, f.S3Key)
					f.S3Key = to
				}
				files = e.keys(t, strings.TrimSuffix(root, "/"))
				m1.Version, m1.Files = "2.2", m1.Files[:1]
				m1.TotalFiles, m1.TotalBytes = 1, m1.Files[0].Size
				require.NoError(t, m1.UploadToS3(ctx, e.s3, true))
				left = slices.DeleteFunc(slices.Clone(files), func(k string) bool { return k == m1.Files[0].S3Key })
				require.Len(t, left, len(files)-1, "the manifest records one of them")
			case tc.late:
				late := root + "late.txt"
				stored = storedOnDelete2783(t, e, late)
				left = []string{late}
			}

			out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", ds, "--keep-last", "1",
				"--region", testRegion, "--force")
			require.NoError(t, err, out)
			t.Log(out)
			require.NoError(t, stored())
			assert.Equal(t, left, e.keys(t, strings.TrimSuffix(root, "/")), "what prune doesn't take there is left")
			if !tc.late {
				assert.Contains(t, out, fmt.Sprintf("Not deleted:      %d object(s) under s3://%s/%s", len(left), e.bucket, root))
				for _, k := range left {
					assert.Contains(t, out, "     - s3://"+e.bucket+"/"+k+"\n")
				}
			}
			cleanedAt := "s3://" + e.bucket + "/" + top + "/y"
			for _, n := range []string{
				fmt.Sprintf("It holds an object named like a manifest of upload %q stored at %s, so they may be that upload's",
					v1, cleanedAt),
				"If they are a copy of the upload, cargoship budget reconcile --location " + cleanedAt + " --apply finds it there.",
				"Or close this one by hand: cargoship budget entry close PROJECT --upload " + v1 + " --location s3://" +
					e.bucket + "/" + prefix + ` --class CLASS --at TIME --note "WHY" --apply.`,
			} {
				if tc.plant {
					assert.Contains(t, out, n)
				} else {
					assert.NotContains(t, out, n)
				}
			}
			entries := accrualEntryOf(t, v1)
			require.Len(t, entries, 1)
			if tc.flat {
				// The record counts a.txt deleted too, as its listing before
				// the deletion found it there: without it, no close was
				// recorded, and the entry stayed open on a.txt as well.
				require.Len(t, entries[0].Closes, 1, "%+v", entries[0].Closes)
				c := entries[0].Closes[0]
				assert.Equal(t, []int64{int64(len(e.object(t, left[0]))), 1}, []int64{c.RemainingBytes, c.RemainingObjects},
					"what is left is the file the manifest doesn't record")
			}
			for _, c := range entries[0].Closes {
				assert.False(t, c.Whole, "what v1's root there holds is still stored: %+v", c)
			}
			assert.Len(t, openEntriesOf(t, v1), 1, "and accrues")
		})
	}
}

// TestPrune_TheCleanedRootIsBoundOnlyWhereThePrunedVersionMayHaveStoredThere
// is #2782's round-4 pin for prune (#2783). A chunked version of today never
// stored under x/y, the prefix x//y cleaned, so a role whose s3:ListBucket
// covers x//y/* alone, which S3 denies listing x/y/uploads/<id>/, prunes it
// with its close recorded, as v0.54.0 did: the root isn't bound, and nothing
// is said of it.
func TestPrune_TheCleanedRootIsBoundOnlyWhereThePrunedVersionMayHaveStoredThere(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	top := fmt.Sprintf("prune-2783r4-%d", time.Now().UnixNano())
	prefix := top + "//y"
	src := writeSourceTree(t, files2052)
	m1, ds := e.twoVersions2783(t, src, prefix, "--direct-upload=false", nil)
	v1 := m1.UploadID
	root := manifest.UploadKey(top+"/y", v1, "")
	listingProxy2126(t, top+"/y/") // a role whose s3:ListBucket covers x//y/* alone

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", ds, "--keep-last", "1",
		"--region", testRegion, "--force")
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	assert.NotContains(t, out, root, "nothing is said of a root the version never stored in")
	assert.NotContains(t, out, "The budget store doesn't record this deletion")
	entries := accrualEntryOf(t, v1)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Closes, 1, "the record closes the entry, as v0.54.0 did")
	assert.True(t, entries[0].Closes[0].Whole, "%+v", entries[0].Closes[0])
	assert.Empty(t, openEntriesOf(t, v1))
}

// TestPrune_NamesNoFileAKeptVersionReadsAsLeftInThePrunedVersionsCleanedRoot
// is the #2854 review's finding 1. v1, a direct upload before #2052 under
// x//y, stored its files under x/y/uploads/v1/files/, and v2, which stores
// a.txt again, reads v1's b.txt there. `dataset prune --keep-last 1` prunes
// v1 and keeps b.txt, which v2 reads (KeepObjectKeys). #2783 named it as Not
// deleted, "may be another upload's", which it isn't, so it isn't named as
// left there, in a dry run or the prune, nor before prune refuses to compact
// an incremental v2, whose compacted manifest can't name b.txt there. Round
// 2: it is counted as what v2 names (Still named), as the record counts it
// on v1's entry.
//
// The record counts it left on v1's entry, as it did before #2783 (#1473;
// #2110, item 1): v2's entry counts what v2 stored, a.txt, and no entry
// counts b.txt but v1's, which stays open on it until a prune deletes it
// with the last version that reads it. Closed whole, b.txt stays billed and
// counted by no entry, which errs low.
func TestPrune_NamesNoFileAKeptVersionReadsAsLeftInThePrunedVersionsCleanedRoot(t *testing.T) {
	for i, tc := range []struct {
		name string
		full bool // v2 is recorded as a full version, which prune doesn't compact
	}{
		{name: "an incremental, which prune refuses to compact"},
		{name: "a full version", full: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newUploadEmulator(t)
			deletionStore(t)
			top := fmt.Sprintf("prune-2854-%d-%d", i, time.Now().UnixNano())
			prefix := top + "//y"
			src := writeSourceTree(t, files2052)
			v1 := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
			e.asBeforeTheFix2052(t, prefix, v1)
			touchFile(t, src, "a.txt", "cargoship-test 2854 a, v2\n", time.Now().Add(time.Minute))
			out, err := e.upload(t, src, prefix, "--force-direct-upload", "--project", "p", "--incremental", "--prev-manifest",
				e.prevManifestFile(t, prefix, v1))
			require.NoError(t, err, out)
			v2 := e.newUploadID(t, prefix, v1)
			root := manifest.UploadKey(top+"/y", v1, "")
			read := root + "files/b.txt"
			require.Equal(t, []string{root + "files/a.txt", read}, e.keys(t, strings.TrimSuffix(root, "/")))
			m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
			require.NoError(t, err)
			if tc.full {
				// v2 records v1's b.txt where v1 stored it, as a version
				// compacted by an earlier release does.
				m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
				require.NoError(t, err)
				b := slices.IndexFunc(m1.Files, func(f manifest.FileEntry) bool { return f.S3Key == read })
				require.GreaterOrEqual(t, b, 0, "v1 records b.txt there: %+v", m1.Files)
				m2.Files = append(m2.Files, m1.Files[b])
				m2.TotalFiles, m2.TotalBytes = m2.TotalFiles+1, m2.TotalBytes+m1.Files[b].Size
				m2.SyncType, m2.PreviousManifestID = "full", ""
				require.NoError(t, m2.UploadToS3(ctx, e.s3, true))
			}
			ds, err := manifest.DatasetIDOf(ctx, m1, nil)
			require.NoError(t, err)
			args := []string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id", ds, "--keep-last", "1", "--region", testRegion}

			for _, run := range []string{"--dry-run", "--force"} {
				out, err := runOut(t, NewDatasetCmd(), append(args, run)...)
				t.Log(out)
				if tc.full {
					require.NoError(t, err, out)
				} else {
					require.Error(t, err, out)
					assert.Contains(t, err.Error(), "so it isn't compacted", "%s: prune refuses, as before #2783", run)
				}
				assert.NotContains(t, out, "Not deleted:", "%s: v1's root there holds nothing prune leaves but what v2 reads", run)
				assert.NotContains(t, out, "     - s3://"+e.bucket+"/"+read+"\n", "%s: b.txt isn't named as left there", run)
				if tc.full || run == "--dry-run" { // an incremental is refused before prune asks
					assert.Contains(t, out, fmt.Sprintf("   Still named:      1 object(s) (%d B) in s3://%s/%s stay, named by "+
						"upload %s;", len(files2052["b.txt"]), e.bucket, root, v2), "%s: but as what v2 reads (round 2)", run)
				}
			}
			if !tc.full {
				assert.Equal(t, []string{root + "files/a.txt", read}, e.keys(t, strings.TrimSuffix(root, "/")), "nothing is deleted")
				assert.Empty(t, closesOf(t, v1)[cargoconfig.StorageClassStandard], "nor recorded")
				return
			}
			assert.Equal(t, []string{read}, e.keys(t, strings.TrimSuffix(root, "/")), "prune keeps the file v2 reads")
			closes := closesOf(t, v1)[cargoconfig.StorageClassStandard]
			require.Len(t, closes, 1, "v1 is closed in part: %+v", closes)
			c := closes[0]
			assert.False(t, c.Whole, "b.txt is still stored")
			assert.Equal(t, []int64{int64(len(files2052["b.txt"])), 1}, []int64{c.RemainingBytes, c.RemainingObjects},
				"what is left of v1 is b.txt")
			assert.Len(t, openEntriesOf(t, v1), 1, "and accrues")
			assert.Empty(t, closesOf(t, v2)[cargoconfig.StorageClassStandard], "nothing of v2's is deleted")
			assertReconciled(t)
		})
	}
}

// TestPrune_NamesWhatAnotherManifestNamesInThePrunedVersionsCleanedRoot is
// the #2854 review's round 2. v1, a direct upload before #2052 under x//y,
// stored its files under x/y/uploads/v1/files/, and v2 stores both again,
// so `dataset prune --keep-last 1` prunes v1. Anyone who may PutObject
// under the prefix can then write v2's manifest over, to read v1's a.txt
// there in place of its own, so prune keeps a.txt (KeepObjectKeys). Round 1
// left every object a kept version reads, or another manifest names, out of
// Not deleted, and the record counts it on v1's entry all the same, so such
// a manifest hid what holds the entry open. Each is counted, by the uploads
// that name it, on a line of its own, in a dry run and before prune asks.
//
// A manifest of another dataset that names a.txt there doesn't name it:
// the key is read under the prefix as typed, as #2088 review H1 binds a key
// in another upload's root under the prefix cleaned. So prune deletes it,
// and closes v1's entry whole, as on main.
func TestPrune_NamesWhatAnotherManifestNamesInThePrunedVersionsCleanedRoot(t *testing.T) {
	for i, tc := range []struct {
		name  string
		other bool // a manifest of another dataset names a.txt, not v2's
	}{
		{name: "the kept version's manifest written over to read it"},
		{name: "another dataset's manifest", other: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newUploadEmulator(t)
			deletionStore(t)
			top := fmt.Sprintf("prune-2854r2-%d-%d", i, time.Now().UnixNano())
			prefix := top + "//y"
			src := writeSourceTree(t, files2052)
			m1, ds := e.twoVersions2783(t, src, prefix, "--force-direct-upload", func(id string) {
				e.asBeforeTheFix2052(t, prefix, id)
			})
			v1 := m1.UploadID
			root := manifest.UploadKey(top+"/y", v1, "")
			named := root + "files/a.txt"
			a := slices.IndexFunc(m1.Files, func(f manifest.FileEntry) bool { return f.S3Key == named })
			require.GreaterOrEqual(t, a, 0, "v1 records a.txt there: %+v", m1.Files)
			var by string // the upload whose manifest names a.txt
			if tc.other {
				planted := *m1
				id, err := manifest.NewUploadID(time.Now())
				require.NoError(t, err)
				planted.UploadID, planted.DatasetID, by = id, id, id
				planted.Files = []manifest.FileEntry{m1.Files[a]}
				planted.TotalFiles, planted.TotalBytes = 1, m1.Files[a].Size
				require.NoError(t, planted.UploadToS3(ctx, e.s3, true))
			} else {
				ms := e.manifestsUnder(t, prefix)
				require.Len(t, ms, 2)
				m2 := ms[slices.IndexFunc(ms, func(m *manifest.Manifest) bool { return m.UploadID != v1 })]
				i := slices.IndexFunc(m2.Files, func(f manifest.FileEntry) bool { return f.Path == m1.Files[a].Path })
				require.GreaterOrEqual(t, i, 0, "v2 records a.txt: %+v", m2.Files)
				m2.TotalBytes += m1.Files[a].Size - m2.Files[i].Size
				m2.Files[i], by = m1.Files[a], m2.UploadID
				require.NoError(t, m2.UploadToS3(ctx, e.s3, true))
			}
			args := []string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id", ds, "--keep-last", "1", "--region", testRegion}

			line := fmt.Sprintf("   Still named:      1 object(s) (%d B) in s3://%s/%s stay, named by upload %s; with a budget "+
				"store, they count on upload %s's entry while they stay\n", len(files2052["a.txt"]), e.bucket, root, by, v1)
			for _, run := range []string{"--dry-run", "--force"} {
				out, err := runOut(t, NewDatasetCmd(), append(args, run)...)
				require.NoError(t, err, out)
				t.Log(out)
				if tc.other {
					assert.NotContains(t, out, "Still named:", "%s: nothing in v1's root there is named elsewhere", run)
				} else {
					assert.Contains(t, out, line, "%s: what v2 reads in v1's root there is said", run)
				}
				assert.NotContains(t, out, "Not deleted:", "%s: and named once", run)
			}
			closes := closesOf(t, v1)[cargoconfig.StorageClassStandard]
			require.Len(t, closes, 1, "%+v", closes)
			c := closes[0]
			if tc.other {
				assert.Empty(t, e.keys(t, strings.TrimSuffix(root, "/")), "prune deletes a.txt, which no kept version reads")
				assert.True(t, c.Whole, "%+v", c)
				return
			}
			assert.Equal(t, []string{named}, e.keys(t, strings.TrimSuffix(root, "/")), "prune keeps what v2 reads")
			assert.False(t, c.Whole, "a.txt is still stored")
			assert.Equal(t, []int64{int64(len(files2052["a.txt"])), 1}, []int64{c.RemainingBytes, c.RemainingObjects},
				"what is left of v1 is a.txt")
			assert.Len(t, openEntriesOf(t, v1), 1, "and accrues")
		})
	}
}
