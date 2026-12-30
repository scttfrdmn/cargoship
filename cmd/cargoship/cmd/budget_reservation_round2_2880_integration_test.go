//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// #2880 review, round 2: what the commands' holds do against the emulator.

// refusingProxy is the emulator behind a proxy that answers each request
// refuse reports with S3's AccessDenied, and passes on the rest.
func refusingProxy(t *testing.T, refuse func(r *http.Request) bool) string {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse(r) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
				`<Message>cargoship-test 2880: refused</Message></Error>`))
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// randomSource is a source of n files of size bytes each, of random bytes,
// which compress to no less.
func randomSource(t *testing.T, n, size int) string {
	t.Helper()
	src := t.TempDir()
	for i := range n {
		buf := make([]byte, size)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		copy(buf, fmt.Sprintf("cargoship-test 2880 %04d\n", i))
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%04d.dat", i)), buf, 0o600))
	}
	return src
}

// isChunkWrite reports whether r writes a chunk.
func isChunkWrite(r *http.Request) bool {
	return (r.Method == http.MethodPut || r.Method == http.MethodPost) && strings.Contains(r.URL.Path, "/chunk-")
}

// leaveReservation makes a reservation for upload id, of a run that stored
// data and stopped with no record of it, in the test's budget store under
// project, as a stopped run leaves it.
func leaveReservation(t *testing.T, project, id, location string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	hold, err := enforceBudgetCaps(context.Background(), io.Discard, mgr, project, "STANDARD", testRegion,
		budgetLoad{sizeGB: 0.001, objects: 1, location: location})
	require.NoError(t, err)
	nameBudgetHold(io.Discard, hold, id)
	ranBudgetHold(io.Discard, hold, storedRun, "")
	endBudgetHold(io.Discard, hold)
	require.Contains(t, heldUploads(t, storeOf(t)), id)
}

func TestWriters_ARunThatLeavesNothingInS3ReleasesItsReservation(t *testing.T) {
	e := newUploadEmulator(t)
	stamp := func(name string) string { return fmt.Sprintf("%s-%d", name, time.Now().UnixNano()) }
	// #2880 review, round 7: S3 refused each chunk write, with a 403 to
	// every attempt, so it stored nothing of them.
	t.Run("every chunk write refused: the run stored nothing", func(t *testing.T) {
		useBudgetStore(t)
		runBudgetCmd(t, "set", "resv", "--cost", "1000")
		useEndpoint(t, refusingProxy(t, isChunkWrite))
		err := e.gatedUploadOf(t, budgetSource(t), stamp("resv-none"), "--project", "resv", "--direct-upload=false")
		require.Error(t, err)
		requireReleased(t, "an upload whose every chunk write S3 refused")
	})
	t.Run("every chunk stored, then the cleanup deleted them", func(t *testing.T) {
		useBudgetStore(t)
		runBudgetCmd(t, "set", "resv", "--cost", "1000")
		var chunks atomic.Int32
		useEndpoint(t, refusingProxy(t, func(r *http.Request) bool {
			if isChunkWrite(r) {
				chunks.Add(1)
			}
			return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ)
		}))
		prefix := stamp("resv-cleaned")
		out, err := e.createUpload(t, randomSource(t, 12, 1<<20), "--prefix", prefix, "--project", "resv", "--chunk-size-mb", "5")
		require.Error(t, err, out)
		require.Positive(t, chunks.Load(), "chunks were stored")
		_, objects := e.storedUnder(t, prefix)
		require.Zero(t, objects, "and the cleanup deleted them")
		requireReleased(t, "an upload whose cleanup deleted what it stored")
	})
	// #2880 review, round 7: a PUT S3 refused stored nothing, so a run
	// whose only stored chunk its cleanup deleted leaves nothing in S3. One
	// whose answer was lost leaves its reservation (round 6), which
	// TestARunWhoseOnlyPutWentUnanswered_LeavesItsReservation pins.
	t.Run("one chunk stored, the others refused, then the cleanup deleted it", func(t *testing.T) {
		useBudgetStore(t)
		runBudgetCmd(t, "set", "resv", "--cost", "1000")
		var mu sync.Mutex
		first := ""
		useEndpoint(t, refusingProxy(t, func(r *http.Request) bool {
			if !isChunkWrite(r) {
				return false
			}
			mu.Lock()
			defer mu.Unlock()
			if first == "" {
				first = r.URL.Path
			}
			return r.URL.Path != first
		}))
		prefix := stamp("resv-unanswered")
		out, err := e.createUpload(t, randomSource(t, 12, 1<<20), "--prefix", prefix, "--project", "resv", "--chunk-size-mb", "5")
		require.Error(t, err, out)
		require.NotEmpty(t, first, "a chunk was stored")
		_, objects := e.storedUnder(t, prefix)
		require.Zero(t, objects, "and the cleanup deleted it")
		requireReleased(t, "an upload whose cleanup deleted what it stored, the rest refused")
		assert.NotContains(t, out, "budget reservation stays")
	})
}

// #3018 review, round 5: the left reservation records where the upload is
// stored, as a run's since v0.57.0 does, and the resume's gate, which
// records the same, replaces it. One that records no location, as a
// v0.56.0 run's, it keeps, and counts: it can't tell that data is there.
func TestCreateUploadResume_WithNoLocalStateReplacesItsOwnLeftReservation(t *testing.T) {
	e := newUploadEmulator(t)
	for _, tc := range []struct {
		name     string
		located  bool
		replaced bool
	}{
		{"at its location", true, true},
		{"with no location, as v0.56.0's", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useBudgetStore(t)
			runBudgetCmd(t, "set", "resv", "--cost", "1000")
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resv-nostate-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261227-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "resv")
			require.NoError(t, resume.DeleteState(id), "this host has no state of it: the partial manifest in S3 is all")
			location := ""
			if tc.located {
				location = cost.UploadLocation(e.bucket, prefix)
			}
			leaveReservation(t, "resv", id, location)
			runBudgetCmd(t, "set", "resv", "--cost", "0.000001")

			out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--project", "resv")
			var be *cost.BudgetExceededError
			require.ErrorAs(t, err, &be, out)
			if tc.replaced {
				assert.NotContains(t, err.Error(), "upload "+id+" was left at", "the resume's gate replaces its own upload's reservation")
				assert.NotContains(t, err.Error(), "upload in flight", "and counts no other")
			} else {
				assert.Contains(t, err.Error(), "upload "+id+" was left at", "kept, and counted")
				assert.Contains(t, err.Error(), "1 upload in flight", "and no other")
			}
		})
	}
}

// TestGhostshipCycles_AFailedCyclesDataStaysCounted pins #2880 review,
// round 3: a writer's failed cycles' chunks stay in S3, each an upload of
// its own that the writer can't delete, so the later cycles keep each
// failed cycle's reservation counted, where round 2 replaced it and left
// its data counted by no record.
func TestGhostshipCycles_AFailedCyclesDataStaysCounted(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "resv", "--cost", "1000")
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	abs, err := filepath.Abs(budgetSource(t))
	require.NoError(t, err)
	// The final manifest's write is refused: each cycle stores its chunks,
	// then fails, and keeps them, as a fleet writer's role deletes nothing.
	refused := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(refusingProxy(t, func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ)
	})), Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")}, func(o *s3.Options) { o.UsePathStyle = true })
	p := syncRunParams{s3Client: refused, bucket: e.bucket, prefix: "writers/resv", sourcePath: abs, region: testRegion,
		writerID: "resv", projectID: "resv", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
		costMgr: mgr}
	var failed []string
	for i := range 3 {
		_, err := runOneSync(context.Background(), p)
		require.Error(t, err, "cycle %d", i)
		held := heldUploads(t, storeOf(t))
		require.Len(t, held, i+1, "cycle %d: each failed cycle's reservation stays counted", i)
		require.Subset(t, held, failed, "cycle %d: the later cycles don't replace the failed ones'", i)
		failed = held
	}
	p.s3Client = e.s3
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	assert.ElementsMatch(t, failed, heldUploads(t, storeOf(t)),
		"the cycle that recorded its upload released its own, and the failed cycles' data is still in S3, still counted")
}

func TestCreateUpload_EachDirectoryLeavesOnlyItsOwnReservation(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "resv", "--cost", "1000")
	// The first directory's chunk and the second's first are stored; the
	// rest are refused, and --no-cleanup keeps what the second stored.
	var mu sync.Mutex
	allowed := map[string]bool{}
	useEndpoint(t, refusingProxy(t, func(r *http.Request) bool {
		if !isChunkWrite(r) {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		if !allowed[r.URL.Path] && len(allowed) < 2 {
			allowed[r.URL.Path] = true
		}
		return !allowed[r.URL.Path]
	}))
	small := writeSourceTree(t, map[string]string{"a.bin": "cargoship-test 2880 " + strings.Repeat("a", 64<<10)})
	big := randomSource(t, 12, 1<<20)
	prefix := fmt.Sprintf("resv-dirs-%d", time.Now().UnixNano())
	out, err := e.createUpload(t, small, big, "--prefix", prefix, "--project", "resv", "--chunk-size-mb", "5", "--no-cleanup")
	require.Error(t, err, out)
	held := heldLoads(t, storeOf(t))
	require.Len(t, held, 1, "the first directory's record counts it, so its reservation went: %v\n%s", held, out)
	for id, loads := range held {
		assert.NotEmpty(t, id, "named for the second directory's upload")
		assert.Equal(t, 1, loads, "with the second directory's load alone")
	}
}
