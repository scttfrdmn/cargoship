//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// #3018: every writer's reservation records where its upload is stored from
// the gate on, so a run killed as it stores, which writes nothing more,
// leaves the URL every message of the reservation names.

// locationsAtFirstWrite is the emulator behind a proxy that, at the first
// write under an upload's uploads/ of a run, reads the locations of the
// budget gate's reservations, as a run killed then leaves them, and passes
// every request on. got returns them.
func locationsAtFirstWrite(t *testing.T) (endpoint string, got func() []string) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	var once sync.Once
	var locations []string
	var readErr error
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodPut || r.Method == http.MethodPost) && strings.Contains(r.URL.Path, "/uploads/") {
			once.Do(func() {
				mgr, err := loadCostManager(context.Background())
				var held []cost.GateReservation
				if err == nil {
					held, err = mgr.GateReservations("", true)
				}
				mu.Lock()
				defer mu.Unlock()
				readErr = err
				for _, h := range held {
					locations = append(locations, h.Location)
				}
			})
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		require.NoError(t, readErr)
		return locations
	}
}

func TestEachWriter_ReservesWithItsLocation(t *testing.T) {
	e := newUploadEmulator(t)
	stamp := func(name string) string { return fmt.Sprintf("%s-%d", name, time.Now().UnixNano()) }
	for _, c := range []struct {
		name string
		run  func(t *testing.T, prefix string) error
	}{
		{"upload", func(t *testing.T, prefix string) error {
			return e.gatedUploadOf(t, budgetSource(t), prefix, "--project", "resv")
		}},
		{"sync", func(t *testing.T, prefix string) error {
			return runSyncCmd(t, e, budgetSource(t), prefix, "--project", "resv")
		}},
		{"create upload", func(t *testing.T, prefix string) error {
			out, err := e.createUpload(t, budgetSource(t), "--prefix", prefix, "--project", "resv")
			if err != nil {
				return fmt.Errorf("%w\n%s", err, out)
			}
			return nil
		}},
		{"migrate", func(t *testing.T, prefix string) error {
			key := "legacy/" + stamp("loc3018") + ".tar.gz"
			putLegacyArchive(t, e, key, migrateSource("loc3018"))
			out, err := e.runMigrate(t, key, prefix, "--project", "resv")
			if err != nil {
				return fmt.Errorf("%w\n%s", err, out)
			}
			return nil
		}},
		{"a ghostship run cycle", func(t *testing.T, prefix string) error {
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			abs, err := filepath.Abs(budgetSource(t))
			require.NoError(t, err)
			// Through the proxy, as the commands' clients are (useEndpoint).
			client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(os.Getenv("AWS_ENDPOINT_URL")),
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")},
				func(o *s3.Options) { o.UsePathStyle = true })
			p := syncRunParams{s3Client: client, bucket: e.bucket, prefix: prefix, sourcePath: abs, region: testRegion,
				writerID: "resv", projectID: "resv", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
				costMgr: mgr}
			_, err = runOneSync(context.Background(), p)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			useBudgetStore(t)
			runBudgetCmd(t, "set", "resv", "--cost", "1000")
			endpoint, got := locationsAtFirstWrite(t)
			useEndpoint(t, endpoint)
			prefix := stamp("loc-3018")
			require.NoError(t, c.run(t, prefix))
			assert.Equal(t, []string{cost.UploadLocation(e.bucket, manifest.NormalizePrefix(prefix))}, got(),
				"its reservation names its location before its first write")
			requireReleased(t, c.name)
		})
	}
}
