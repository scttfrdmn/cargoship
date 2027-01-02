//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// raceStep is one thing raceProxy does, at the first request match picks
// (every one, with every): run calls a command before the emulator gets the
// request, or, with after, once it answers and before the answer goes back;
// status answers the request itself instead, with that status; serve answers
// it however it likes, next being the emulator.
type raceStep struct {
	match  func(*http.Request) bool
	run    func(*http.Request)
	after  bool
	status int
	serve  func(w http.ResponseWriter, r *http.Request, next http.Handler)
	every  bool
	fired  atomic.Bool
	off    atomic.Bool // set once the test is done with it
}

// raceProxy fronts the emulator for the commands a test runs, and takes the
// first of steps that picks each request.
func raceProxy(t *testing.T, steps ...*raceStep) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, s := range steps {
			if s.off.Load() || !s.match(r) || (!s.every && !s.fired.CompareAndSwap(false, true)) {
				continue
			}
			switch {
			case s.serve != nil:
				s.serve(w, r, rp)
			case s.status != 0:
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(s.status)
				if r.Method != http.MethodHead {
					_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>`+
						`<Message>cargoship-test %d</Message></Error>`, s.status)
				}
			case !s.after:
				s.run(r)
				rp.ServeHTTP(w, r)
			default:
				rec := httptest.NewRecorder()
				rp.ServeHTTP(rec, r)
				s.run(r)
				maps.Copy(w.Header(), rec.Header())
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
			}
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// isManifestWrite picks a conditional write of upload id's manifest: the
// compaction's, then its undo's. Each is If-Match, but the compaction of a
// version read at the legacy key (#1012), which is If-None-Match at the
// normalized one (#1858 review round 5).
func isManifestWrite(id string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodPut && (r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "") &&
			r.Header.Get("X-Amz-Copy-Source") == "" && strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
	}
}

// isManifestHead picks the HEAD of upload id's manifest, by which the
// compaction checks a version it merged again once it is stored.
func isManifestHead(id string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
	}
}

// compactionRaceChain syncs n versions of 2 files of 16 KiB under prefix, as
// compactionRaceDataset does: each changes f000, so f001 stays in the first
// version's chunk, which every later version names, and a balance of the
// first version vacates and deletes. It returns the files as the last version
// holds them, the versions' upload IDs, oldest first, and the dataset's ID.
// Each sync is also given args.
func compactionRaceChain(t *testing.T, e *uploadEmulator, prefix string, n int, args ...string) (want map[string]string, ids []string, dataset string) {
	t.Helper()
	return changingChain(t, e, prefix, n, 1, args...)
}

// changingChain is compactionRaceChain with changed+1 files, f000 to
// f<changed>, each later version changing f000 to f<changed-1>: a later
// version lists changed files of its own, so a balance of it, from
// changed >= 2, moves some (#2629), and the last file stays in the first
// version's chunk.
func changingChain(t *testing.T, e *uploadEmulator, prefix string, n, changed int, args ...string) (want map[string]string, ids []string, dataset string) {
	t.Helper()
	sizes := make([]int, changed+1)
	for i := range sizes {
		sizes[i] = 16 * 1024
	}
	return sizedChain(t, e, prefix, n, sizes, args...)
}

// sizedChain is changingChain with len(sizes) files, f<i> holding sizes[i]
// random bytes after its version's tag, so changed is len(sizes)-1.
func sizedChain(t *testing.T, e *uploadEmulator, prefix string, n int, sizes []int, args ...string) (want map[string]string, ids []string, dataset string) {
	t.Helper()
	body := func(tag string, size int) string {
		b := make([]byte, size)
		_, err := rand.Read(b)
		require.NoError(t, err)
		return tag + string(b)
	}
	changed := len(sizes) - 1
	want = map[string]string{}
	for i := 0; i <= changed; i++ {
		want[fmt.Sprintf("f%03d.dat", i)] = body("v1", sizes[i])
	}
	src := writeSourceTree(t, want)
	require.NoError(t, e.sync(t, src, prefix, append([]string{"--shard-count", "4"}, args...)...))
	for v := 2; v <= n; v++ {
		mt := time.Now().Add(time.Duration(v) * 5 * time.Minute)
		for i := range changed {
			name := fmt.Sprintf("f%03d.dat", i)
			want[name] = body(fmt.Sprintf("v%d", v), sizes[i])
			p := filepath.Join(src, name)
			require.NoError(t, os.WriteFile(p, []byte(want[name]), 0o600))
			require.NoError(t, os.Chtimes(p, mt, mt))
		}
		require.NoError(t, e.sync(t, src, prefix, append([]string{"--shard-count", "4"}, args...)...))
	}
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, n)
	byParent := map[string]string{}
	for _, v := range vs {
		byParent[v.PreviousManifestID] = v.UploadID
	}
	for id := byParent[""]; id != ""; id = byParent[id] {
		ids = append(ids, id)
	}
	require.Len(t, ids, n, "the versions are one chain")
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	return want, ids, dataset
}

// pruneKeeping runs dataset prune --keep-last keep of dataset under prefix.
func (e *uploadEmulator) pruneKeeping(t *testing.T, prefix, dataset string, keep int) (string, error) {
	t.Helper()
	return runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
		"--dataset-id", dataset, "--keep-last", fmt.Sprint(keep), "--force", "--region", testRegion)
}

// pruneOut runs dataset prune --keep-last 1 of dataset under prefix, with
// args, and returns what it printed and its error.
func (e *uploadEmulator) pruneOut(t *testing.T, prefix, dataset string, args ...string) (string, error) {
	t.Helper()
	return runOut(t, NewDatasetCmd(), append([]string{"prune", "s3://" + e.bucket + "/" + prefix,
		"--dataset-id", dataset, "--keep-last", "1", "--region", testRegion}, args...)...)
}

// manifestOf reads upload id's stored manifest at the emulator.
func (e *uploadEmulator) manifestOf(t *testing.T, prefix, id string) *manifest.Manifest {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	return m
}

// backups returns the .pre-compact.bak objects under prefix.
func (e *uploadEmulator) backups(t *testing.T, prefix string) []string {
	t.Helper()
	var bak []string
	for _, k := range e.keys(t, prefix) {
		if strings.HasSuffix(k, preCompactBackupSuffix) {
			bak = append(bak, k)
		}
	}
	return bak
}

// TestPrune_APruneDuringTheCompactionLeavesItsVersionRestorable pins the
// #1858 review's I1. Two runs of the same prune: the second ran once the
// first had stored its compaction of v2, found v2 self-contained, removed
// v1's manifest and kept v1's chunk, which the compacted v2 names. The first
// then found v1's manifest gone, took that for a change, and undid its
// compaction: v2 built on v1 again, which no longer existed, no manifest
// named v1's chunk, and the backup was removed. v2's files no longer
// restored, and the first prune said a command such as balance had rewritten
// v1. Since round 3 the second prune keeps v1, as the first's backup, which
// doesn't yet record that its compaction is checked, builds on it; the first
// checks its compaction, records that, and prunes v1.
func TestPrune_APruneDuringTheCompactionLeavesItsVersionRestorable(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-prune"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	var secondOut string
	var secondErr error
	raceProxy(t, &raceStep{match: isManifestWrite(kept), after: true, run: func(*http.Request) {
		secondOut, secondErr = e.pruneKeeping(t, prefix, dataset, 1)
	}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, secondErr, "the second prune keeps v1, and exits 1:\n%s", secondOut)
	assert.Equal(t, ExitError, ExitCode(secondErr), "%v", secondErr)
	assert.Contains(t, secondOut, "Keep: version "+pruned)
	assert.Contains(t, secondOut, "Nothing to prune")
	require.NoError(t, err, "the first prune prunes v1:\n%s", out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	require.NotContains(t, versionsUnder(t, e, prefix), pruned)

	e.requireChunksStored(t, prefix, kept)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
	assert.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "the compaction stands")
	bak := e.backups(t, prefix)
	require.Len(t, bak, 1, "and its backup, as a compaction that stands keeps it")
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(bak[0])})
	require.NoError(t, err)
	assert.Equal(t, compactionChecked, head.Metadata[compactionMetaKey], "which records that its compaction is checked")
	assert.Equal(t, "gzip", aws.ToString(head.ContentEncoding), "and is still the manifest's copy")

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Nothing to prune")
}

// TestPrune_AVersionRemovedDuringTheCompactionKeepsIt pins the branch I1's
// fix adds, with v1's manifest removed straight after the compaction is
// stored: alone, as a prune removes it once it finds the compaction, and with
// the objects v1 stored, as a delete would. The compaction stands either way,
// as undoing it would chain v2 to a version that is gone. The second says the
// compacted version names objects that aren't stored, which no restore of v2
// then gets back.
func TestPrune_AVersionRemovedDuringTheCompactionKeepsIt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		objects bool
	}{
		{"its manifest alone", false},
		{"with the objects it stored", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "removed-ancestor"
			want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
			pruned, kept := ids[0], ids[1]
			var gone []string
			raceProxy(t, &raceStep{match: isManifestWrite(kept), after: true, run: func(*http.Request) {
				for _, k := range manifest.ManifestObjectKeys(prefix, pruned) {
					_, _ = e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
				}
				if !tc.objects {
					return
				}
				for _, k := range e.keysUnder(t, prefix, pruned) {
					_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
					require.NoError(t, err)
					gone = append(gone, k)
				}
			}})

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "the manifest of version "+pruned+", which compacting upload "+kept+" merges, was removed")
			assert.Contains(t, err.Error(), "so the compaction stands")
			assert.Contains(t, err.Error(), "nothing is deleted")
			assert.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "the compaction stands")
			bak := e.backups(t, prefix)
			require.Len(t, bak, 1)
			assert.Equal(t, compactionChecked, e.backupHead(t, bak[0]).Metadata[compactionMetaKey],
				"and its backup records that: it won't be undone")
			if !tc.objects {
				assert.Contains(t, err.Error(), "every object it names is stored")
				restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
				return
			}
			require.NotEmpty(t, gone)
			assert.Contains(t, err.Error(), "version "+kept+" names 1 data object(s) that aren't stored")
			assert.True(t, slices.ContainsFunc(gone, func(k string) bool { return strings.Contains(err.Error(), "s3://"+e.bucket+"/"+k) }),
				"the error names the object: %v", err)
		})
	}
}

// TestPrune_AnUncheckedCompactionKeepsItsBackup pins the #1858 review's
// unknown cases: the check of a version the compaction merged failed (here,
// S3 refused the HEAD), or the re-read of the compacted manifest did. Whether
// another command changed a version can't be told then, so nothing is undone
// on that evidence: the compaction and its backup are kept, nothing is
// deleted, and the error names the backup to store again if one was. The
// undo took the denied HEAD for a change, and the re-read's failure returned
// without a word of the backup. Run again, prune finds the compaction, checks
// that every object the kept version names is stored, and prunes.
func TestPrune_AnUncheckedCompactionKeepsItsBackup(t *testing.T) {
	for _, tc := range []struct {
		name string
		step func(kept, pruned string) *raceStep
		why  string
	}{
		{"the check of the version it builds on is denied", func(_, pruned string) *raceStep {
			return &raceStep{match: isManifestHead(pruned), status: http.StatusForbidden}
		}, "check s3://"},
		{"the re-read of the compacted manifest fails", func(kept, _ string) *raceStep {
			var written atomic.Bool
			write := isManifestWrite(kept)
			return &raceStep{every: true, status: http.StatusForbidden, match: func(r *http.Request) bool {
				if write(r) {
					written.Store(true)
					return false
				}
				return written.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/uploads/"+kept+"/manifest")
			}}
		}, "re-read compacted manifest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "unchecked-compaction"
			want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
			pruned, kept := ids[0], ids[1]
			before := e.keys(t, prefix)
			step := tc.step(kept, pruned)
			raceProxy(t, step)

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			step.off.Store(true)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			bak := e.requireBackupPending(t, prefix)
			assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+bak)
			assert.Contains(t, err.Error(), tc.why)
			assert.Contains(t, err.Error(), "the compaction and its backup")
			assert.Contains(t, err.Error(), "are kept")
			assert.Contains(t, err.Error(), "nothing is deleted")
			// #1852 follow-up: a balance of the compaction may have stored a
			// manifest at v2's key since, so the error says to check that
			// the compaction is still there, by its ETag, before storing the
			// backup over it.
			key := prefix + "/uploads/" + kept + "/" + manifest.ManifestFileNameGZ
			head, herr := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, herr)
			assert.Contains(t, err.Error(), "first check that the manifest at s3://"+e.bucket+"/"+key+" is still this compaction")
			assert.Contains(t, err.Error(), "aws s3api head-object --bucket "+e.bucket+" --key "+key+" --query ETag --output text")
			assert.Contains(t, err.Error(), "compare it to "+aws.ToString(head.ETag))
			assert.NotContains(t, err.Error(), "If one was rewritten while prune ran, store that backup")
			assert.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "the compaction is kept")
			after := e.keys(t, prefix)
			for _, k := range before {
				assert.Contains(t, after, k, "nothing is deleted")
			}
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)

			// The backup is the version as it was, so a prune keeps v1, which
			// it builds on, until it is copied elsewhere and deleted.
			out, err = e.pruneKeeping(t, prefix, dataset, 1)
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, out, "Keep: version "+pruned)
			require.Contains(t, versionsUnder(t, e, prefix), pruned)

			e.removeBackups(t, prefix)
			out, err = e.pruneKeeping(t, prefix, dataset, 1)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Pruned 1 version(s)")
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// TestPrune_ABalanceOfAGrandparentUndoesTheCompaction pins that every version
// a compaction merges is checked again, not only the one it builds on: with
// three versions, v3 is compacted from v3, v2 and v1, and names v1's chunk
// of f001, which a balance of v1 deletes once it is backed up. The
// compaction is undone.
func TestPrune_ABalanceOfAGrandparentUndoesTheCompaction(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-grandparent"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
	var balanceOut string
	var balanceErr error
	raceProxy(t, &raceStep{match: isBackupCopy, after: true, run: func(*http.Request) {
		balanceOut, balanceErr = e.balanceNow(prefix, ids[0])
	}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, balanceErr, balanceOut)
	require.Contains(t, balanceOut, "Deleted 1 of 1 vacated chunk(s)")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "the manifest of version "+ids[0]+", which compacting upload "+ids[2]+" merges, changed")
	assert.Contains(t, err.Error(), "so the compaction is undone")
	assert.Equal(t, ids[1], e.manifestOf(t, prefix, ids[2]).PreviousManifestID, "v3 builds on v2 again")
	e.requireChunksStored(t, prefix, ids[2])
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], want)

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], want)
}

// TestPrune_ABalanceAndAnotherPruneDuringTheCompaction pins the #1858
// review's I2. A balance of v1 ran once the first prune had backed up v2,
// and deleted v1's chunk, which the compacted v2 names. A second prune ran
// once the first had stored the compaction, trusted it, and removed v1's
// manifest and the chunks the balance wrote. The first then undid its
// compaction, and v2 built on a v1 that was gone: every file was lost.
// Since round 3 the second prune keeps v1, which the first's backup builds
// on, and the first's undo leaves v2 on v1 as the balance stored it.
func TestPrune_ABalanceAndAnotherPruneDuringTheCompaction(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-prune-prune"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	var balanceOut, secondOut string
	var balanceErr, secondErr error
	raceProxy(t,
		&raceStep{match: isBackupCopy, after: true, run: func(*http.Request) {
			balanceOut, balanceErr = e.balanceNow(prefix, pruned)
		}},
		&raceStep{match: isManifestWrite(kept), after: true, run: func(*http.Request) {
			secondOut, secondErr = e.pruneKeeping(t, prefix, dataset, 1)
		}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, balanceErr, balanceOut)
	require.Contains(t, balanceOut, "Deleted 1 of 1 vacated chunk(s)")

	require.Error(t, secondErr, "the second prune keeps v1, and exits 1:\n%s", secondOut)
	assert.Equal(t, ExitError, ExitCode(secondErr), "%v", secondErr)
	assert.Contains(t, secondOut, "Keep: version "+pruned)
	assert.Contains(t, secondOut, "Nothing to prune")
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "so the compaction is undone")

	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 builds on v1 as the balance left it")
	e.requireChunksStored(t, prefix, kept)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_DeletesNothingWhileAKeptVersionNamesAMissingObject pins the guard
// I2's fix adds, outside any race: a kept version that names an object that
// isn't stored (here v3's own chunk, removed by hand, as an interrupted
// delete leaves it) stops the prune, with the version and the object named.
// Prune deleted v1 and said it had pruned. Since #2438 it stops before it
// changes anything: it compacted v2 first, and then blamed another command
// for the missing chunk.
func TestPrune_DeletesNothingWhileAKeptVersionNamesAMissingObject(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-missing-object"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 3)
	var missing string
	for _, k := range e.keysUnder(t, prefix, ids[2]) {
		if strings.Contains(k, "/chunk-") {
			missing = k
		}
	}
	require.NotEmpty(t, missing, "v3 stores a chunk")
	_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(missing)})
	require.NoError(t, err)
	before := e.keys(t, prefix)

	out, err := e.pruneKeeping(t, prefix, dataset, 2)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "refusing to prune")
	assert.Contains(t, err.Error(), "version "+ids[2]+" names 1 data object(s) that aren't stored")
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+missing)
	assert.Contains(t, err.Error(), "were missing before prune changed anything")
	assert.Equal(t, before, e.keys(t, prefix), "nothing is written or deleted")
	assert.Equal(t, ids[0], e.manifestOf(t, prefix, ids[1]).PreviousManifestID, "v2 isn't compacted")
}

// beforeUndoWrite is a transport in front of the emulator that calls rewrite
// once, before it sends the first conditional write of upload id's manifest
// on.
type beforeUndoWrite struct {
	next    http.RoundTripper
	id      string
	rewrite func()
	done    atomic.Bool
}

func (b *beforeUndoWrite) RoundTrip(r *http.Request) (*http.Response, error) {
	if isManifestWrite(b.id)(r) && b.done.CompareAndSwap(false, true) {
		b.rewrite()
	}
	return b.next.RoundTrip(r)
}

// TestUndoIfAncestorChanged_KeepsAManifestRewrittenBeforeItsWrite pins that
// the undo is stored only over the compacted manifest it read back: another
// command's rewrite between that read and the undo's write stays, and the
// error says the undo failed and where the backup is. A plain write replaced
// it.
func TestUndoIfAncestorChanged_KeepsAManifestRewrittenBeforeItsWrite(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "undo-race"
	ancestor := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-anc", Bucket: e.bucket, Prefix: prefix}
	require.NoError(t, ancestor.UploadToS3(ctx, e.s3, true))
	target := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-tgt", Bucket: e.bucket, Prefix: prefix,
		PreviousManifestID: "u-anc"}
	original, err := target.ToJSON()
	require.NoError(t, err)
	compacted := *target
	compacted.PreviousManifestID = ""
	var sent manifest.SentObject
	require.NoError(t, compacted.UploadToS3(ctx, e.s3, true, manifest.RecordSent(&sent)))
	other := compacted
	other.SourcePath = "/cargoship-test-1858/another-command"
	hook := &beforeUndoWrite{next: http.DefaultTransport, id: "u-tgt", rewrite: func() {
		require.NoError(t, other.UploadToS3(ctx, e.s3, true))
	}}
	client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(substrateURL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
		func(o *s3.Options) { o.UsePathStyle = true; o.HTTPClient = &http.Client{Transport: hook} })

	reads := map[string]manifest.ManifestSource{"u-anc": {Bucket: e.bucket,
		Key: manifest.UploadKey(prefix, "u-anc", manifest.ManifestFileNameGZ), ETag: `"0123456789abcdef0123456789abcdef"`}}
	bakKey := sent.Key + preCompactBackupSuffix
	var warn strings.Builder
	marked := false
	err = undoIfAncestorChanged(ctx, &warn, client, e.bucket, prefix, bakKey, "u-tgt", "run-1", []*manifest.Manifest{ancestor}, reads, &sent,
		original, &compacted, func() { marked = true }, manifest.StoredSSE{}, manifest.StoredSSE{})
	require.True(t, hook.done.Load(), "the undo writes")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "undoing the compaction failed")
	assert.False(t, marked, "the backup, the version as it was, doesn't record a check: another prune keeps what it builds on")
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+bakKey)
	assert.Equal(t, other.SourcePath, e.manifestOf(t, prefix, "u-tgt").SourcePath, "the other command's manifest stays")
}
