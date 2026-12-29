//go:build integration

package cmd

import (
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
		"`cargoship budget reconcile w --location s3://"+e.bucket+"/"+prefix+" --adopt --apply` records it",
		"and, with no reservation of the cycle's, what records it")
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
