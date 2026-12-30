//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_AFailedRecordNoReservationCountsSaysWhatRecordsIt pins
// #2956's log line for a cycle with no budget reservation, as under
// --ignore-budget: a record that fails leaves nothing counting the cycle,
// so the line names the command that records it, as a left reservation's
// note does (endBudgetHold).
func TestRunOneSync_AFailedRecordNoReservationCountsSaysWhatRecordsIt(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "w", "--cost", "1000")
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	// The store can't be read once the manager is loaded, so the record's
	// save, which reads it first, fails.
	require.NoError(t, os.WriteFile(os.Getenv("CARGOSHIP_BUDGET_STORE"), []byte("{not json"), 0o600))
	abs, err := filepath.Abs(budgetSource(t))
	require.NoError(t, err)
	const prefix = "writers/w-2956-unreserved"
	res, err := runOneSync(context.Background(), syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix,
		sourcePath: abs, region: testRegion, writerID: "w", projectID: "w", storageClass: "STANDARD", shardCount: 2,
		shardStrategy: "round-robin", costMgr: mgr, ignoreBudget: true})
	require.NoError(t, err)
	require.NotNil(t, res.Result)
	assert.Contains(t, res.CostNote, "the upload's cost was not saved to the budget store", "the record failed")
	assert.Contains(t, res.CostNote, "no budget reservation counts upload "+res.Result.UploadID+" either: "+
		cost.AdoptText("w", "s3://"+e.bucket+"/"+prefix, res.Result.UploadID, ""),
		"and, with no reservation of the cycle's, what records it, its dry run first (#3013)")
	assert.Contains(t, res.CostNote, "`cargoship budget reconcile w --location s3://"+e.bucket+"/"+prefix+" --adopt` is a dry run")
}

// agentBudgetCycles is a ghostship agent's cycles of src to prefix, as its
// loop runs them: one agentBudget for all of them, its manager loaded as the
// agent starts, and each cycle's from it (agentBudget.cycleManager).
func agentBudgetCycles(t *testing.T, e *uploadEmulator, src, prefix string) func(client *s3.Client) error {
	t.Helper()
	ctx := context.Background()
	b := newAgentBudget(ctx)
	t.Cleanup(b.stop)
	mgr, err := loadBudgetGate(b.ctx, io.Discard, "run")
	require.NoError(t, err)
	b.mgr = mgr
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	return func(client *s3.Client) error {
		p := syncRunParams{s3Client: client, bucket: e.bucket, prefix: prefix, sourcePath: abs, region: testRegion,
			writerID: "w-lost", projectID: "p", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
			budget: b}
		b.beginCycle()
		mgr, err := b.cycleManager(ctx, p, slog.New(slog.DiscardHandler))
		if err != nil {
			return err
		}
		p.costMgr = mgr
		_, err = runOneSync(ctx, p)
		return err
	}
}

// slowManifestReads puts an endpoint in front of the emulator that answers
// each read of upload id's final manifest under prefix delay late, and
// returns a client of it, and how many reads it slowed.
func slowManifestReads(t *testing.T, e *uploadEmulator, prefix, id string, delay time.Duration) (*s3.Client, *atomic.Int64) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	slowed := new(atomic.Int64)
	root := "/" + manifest.UploadKey(prefix, id, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, root) &&
			(strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ) ||
				strings.HasSuffix(r.URL.Path, "/"+manifest.EncryptedManifestFileNameGZ)) {
			slowed.Add(1)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(delay):
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(srv.URL) }), slowed
}

// TestAgentCycles_ASlowManifestReadDoesntEndTheBudgetStore pins the #2986
// review, round 2, 1. A cycle that builds on a version no record counts
// records it (#1934): it reads the ledger again, reads the version's
// manifest from the dataset's S3, and records it. The bound of a cycle's
// record (#2956) started before all three, so a manifest slow to read, with
// the budget store answering, ended the context the agent's manager was
// loaded under: the record's save failed, and the gate refused the cycle,
// saying the budget store didn't answer. The next cycle read the same
// manifest, to record the same version, and was refused again, so the agent
// never backed up again. The bound covers the budget store's calls, the
// ledger's read and the record, and not the manifest's read.
func TestAgentCycles_ASlowManifestReadDoesntEndTheBudgetStore(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("CARGOSHIP_BUDGET_STORE", fmt.Sprintf("s3://%s/budgets-2956-slow-%d", e.bucket, time.Now().UnixNano()))
	runBudgetCmd(t, "set", "p", "--volume", "1")
	src := writeSourceTree(t, lostCostFiles)
	prefix := fmt.Sprintf("slow-manifest-2956-%d", time.Now().UnixNano())
	cycle := agentBudgetCycles(t, e, src, prefix)
	v2 := e.loseAVersionsManifestResponse(t, src, prefix, cycle)

	shortRecordBound(t, 2*time.Second)
	client, slowed := slowManifestReads(t, e, prefix, v2, 3*time.Second)
	for i := range 2 {
		// A change, so the cycle's gate checks it.
		touchFile(t, src, "sub/b.txt", fmt.Sprintf("cargoship-test b, cycle %d after the slow read\n", i+1),
			time.Now().Add(-time.Hour))
		require.NoError(t, cycle(client), "cycle %d: a manifest slow to read, with the budget store answering, "+
			"refused the cycle", i+1)
		require.Positive(t, slowed.Load(), "the cycle read the version's manifest")
		e.assertRecordedOnce(t, prefix, v2, "p", cargoconfig.StorageClassStandard,
			int64(len("cargoship-test a, version two, longer\n")))
	}
	assert.Len(t, syncUploadIDs(t, e, prefix), 4, "each cycle stored its change")
}

// refuseStoreReads puts an endpoint in front of the emulator, for each
// client loaded after it (useEndpoint), that answers each request of the
// budget store under storePrefix with a quick 403 while refusing, as a store
// that refuses a load and then recovers. It returns the switch, and how many
// requests it refused.
func refuseStoreReads(t *testing.T, storePrefix string) (refuse func(bool), refused *atomic.Int64) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var armed atomic.Bool
	refused = new(atomic.Int64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if armed.Load() && strings.Contains(r.URL.Path+"?"+r.URL.RawQuery, storePrefix) {
			refused.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+
				`<Error><Code>AccessDenied</Code><Message>cargoship-test: one load refused</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return armed.Store, refused
}

// TestAgentCycles_AReloadThatFailsIsTriedAgain pins the #2986 review, round
// 3. Under --ignore-budget, a cycle loads the agent's manager again once a
// record's bound (#2956) ended the context it was loaded under. A store
// that refused that load, at once, returned no manager, and the agent kept
// it, under a live context: no later cycle loaded again, nor recorded, nor
// said so, for the agent's life, where a restarted agent records. A load
// again that returns no manager isn't kept: its cycle runs unrecorded,
// which its log says, with the command that records it, and the next cycle
// loads again, and records. The store's local mirror serves a load S3
// refuses (#1776), so the test removes it first, as on a box whose mirror
// is gone.
func TestAgentCycles_AReloadThatFailsIsTriedAgain(t *testing.T) {
	e := newUploadEmulator(t)
	def := budgetStoreHome(t, "")
	storePrefix := fmt.Sprintf("budgets-2956-reload-%d", time.Now().UnixNano())
	t.Setenv("CARGOSHIP_BUDGET_STORE", fmt.Sprintf("s3://%s/%s", e.bucket, storePrefix))
	refuse, refused := refuseStoreReads(t, storePrefix)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	src := writeSourceTree(t, lostCostFiles)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	prefix := fmt.Sprintf("reload-2956-%d", time.Now().UnixNano())

	ctx := context.Background()
	b := newAgentBudget(ctx)
	t.Cleanup(b.stop)
	require.NoError(t, b.start(io.Discard, true))
	require.NotNil(t, b.mgr, "the agent starts with the store's manager")
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix, sourcePath: abs, region: testRegion,
		writerID: "w-reload", projectID: "p", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
		budget: b, ignoreBudget: true}
	clock := useTestClock(b)
	cycle := func(i int) (id, said string) {
		t.Helper()
		touchFile(t, src, "sub/b.txt", fmt.Sprintf("cargoship-test b, cycle %d\n", i), time.Now().Add(-time.Hour))
		var log bytes.Buffer
		clock.cycle(b, reloadBackoffCap) // past the wait: the next cycle loads again
		mgr, err := b.cycleManager(ctx, p, slog.New(slog.NewTextHandler(&log, nil)))
		refuse(false) // the store recovers
		require.NoError(t, err, "cycle %d", i)
		c := p
		c.costMgr = mgr
		res, err := runOneSync(ctx, c)
		require.NoError(t, err, "cycle %d", i)
		require.NotNil(t, res.Result, "cycle %d stores its change", i)
		return res.Result.UploadID, log.String()
	}

	b.cancel() // as the bound of a record the store didn't answer does
	removeS3Mirrors(t, def)
	refuse(true)
	first, said := cycle(1)
	require.Positive(t, refused.Load(), "the store refused the load again")
	assert.Contains(t, said, "cost tracking skipped", "the cycle it didn't record says so")
	assert.Contains(t, said, "it is loaded again at the agent's first cycle that starts at or after ",
		"and when it is loaded again")
	assert.Contains(t, said, "so this cycle's cost isn't recorded; "+
		cost.AdoptText("p", cost.UploadLocation(e.bucket, prefix), "", ""),
		"with the command that records it, after its dry run (#3013)")
	assert.Empty(t, ledgerEntriesOf(t, first), "the cycle ran unrecorded")

	second, _ := cycle(2)
	assert.Len(t, ledgerEntriesOf(t, second), 1, "the next cycle loaded the store again, and recorded")
}

// TestAgentCycles_AStoreMadeAgainGatesTheNextCycle pins the #2986 review,
// round 5, 1. A gated agent's load again, after a record's bound, that
// found no budget store, as of a local store removed, waited as a load that
// failed does, and each cycle meanwhile ran with its check skipped: a store
// made again, and the budget set in it, gated and recorded no cycle until
// the wait ended, as late as an hour of cycles on. No store isn't a
// failure, so it sets no wait: the first cycle after the store is made
// again loads it, and is gated, and recorded.
func TestAgentCycles_AStoreMadeAgainGatesTheNextCycle(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	store := os.Getenv("CARGOSHIP_BUDGET_STORE")
	runBudgetCmd(t, "set", "p", "--cost", "1000")
	src := writeSourceTree(t, lostCostFiles)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	prefix := fmt.Sprintf("made-again-2986-%d", time.Now().UnixNano())

	ctx := context.Background()
	b := newAgentBudget(ctx)
	t.Cleanup(b.stop)
	require.NoError(t, b.start(io.Discard, false))
	require.NotNil(t, b.mgr, "the agent starts with the store's manager")
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: prefix, sourcePath: abs, region: testRegion,
		writerID: "w-made-again", projectID: "p", storageClass: "STANDARD", shardCount: 2,
		shardStrategy: "round-robin", budget: b}
	cycle := func(i int) (mgr *cost.Manager, id, said string) {
		t.Helper()
		touchFile(t, src, "sub/b.txt", fmt.Sprintf("cargoship-test b, cycle %d\n", i), time.Now().Add(-time.Hour))
		var log bytes.Buffer
		mgr, err := b.cycleManager(ctx, p, slog.New(slog.NewTextHandler(&log, nil)))
		require.NoError(t, err, "cycle %d runs: %s", i, log.String())
		c := p
		c.costMgr = mgr
		res, err := runOneSync(ctx, c)
		require.NoError(t, err, "cycle %d", i)
		require.NotNil(t, res.Result, "cycle %d stores its change", i)
		return mgr, res.Result.UploadID, log.String()
	}

	b.cancel() // as a record's bound does
	// The store goes, and no manager can be built without it, as a start
	// then runs with its check skipped.
	require.NoError(t, os.RemoveAll(filepath.Dir(store)))
	require.NoError(t, os.MkdirAll(filepath.Dir(store), 0o700))
	aws := map[string]string{}
	for _, k := range []string{"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE", "AWS_PROFILE"} {
		if v, ok := os.LookupEnv(k); ok {
			aws[k] = v
		}
	}
	unbuildableAWSConfig(t)
	mgr, _, said := cycle(1)
	assert.Nil(t, mgr)
	assert.Contains(t, said, "budget check skipped: there is no budget store", "as a start skips it")

	// The operator makes the store again, with the budget.
	for _, k := range []string{"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE", "AWS_PROFILE"} {
		if v, ok := aws[k]; ok {
			t.Setenv(k, v)
		} else {
			require.NoError(t, os.Unsetenv(k))
		}
	}
	cargoconfig.ClearGlobalCache()
	runBudgetCmd(t, "set", "p", "--cost", "1000")
	mgr, second, said := cycle(2)
	require.NotNil(t, mgr, "the first cycle after the store is made again loads it, and is gated: %s", said)
	assert.NotContains(t, said, "budget check skipped")
	assert.Len(t, ledgerEntriesOf(t, second), 1, "and recorded")
}
