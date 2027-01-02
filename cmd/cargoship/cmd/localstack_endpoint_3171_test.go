package cmd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/testenv"
)

// TestLocalstackEndpoint_Refused_3171 pins #3171: LOCALSTACK_ENDPOINT, which
// CargoShip read when AWS_ENDPOINT_URL was unset, is no longer read. Set
// alone, it is refused, exit 2, saying to set AWS_ENDPOINT_URL: ignored, it
// sent every request to AWS rather than to the emulator the user named.
// With AWS_ENDPOINT_URL set too, the run goes on, as AWS_ENDPOINT_URL is
// the endpoint; help says nothing of it. The refused commands make no
// request, so a run the refusal misses reaches no endpoint at all, AWS's
// included.
func TestLocalstackEndpoint_Refused_3171(t *testing.T) {
	fake := configHome(t, "aws:\n  region: us-east-1\n")
	endpoint := os.Getenv("AWS_ENDPOINT_URL") // the fake's
	t.Setenv("LOCALSTACK_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("AWS_ENDPOINT_URL", "")

	const upload = "s3://b/p/uploads/20261214-0123456789abcdef"
	for _, args := range [][]string{{"profile", "list", "--dir", t.TempDir()}, {"resume", "list"}} {
		out, err := runRootAll(t, args...)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "LOCALSTACK_ENDPOINT")
		assert.Contains(t, err.Error(), "AWS_ENDPOINT_URL")
	}
	assert.Empty(t, fake.seen(), "refused before any request")

	out, err := runRootAll(t, "list", "--help")
	require.NoError(t, err, out)

	// With AWS_ENDPOINT_URL set, it is the endpoint, and the run goes on to it.
	t.Setenv("AWS_ENDPOINT_URL", endpoint)
	out, err = runRootAll(t, "list", upload)
	if err != nil {
		assert.NotContains(t, err.Error(), "LOCALSTACK_ENDPOINT", out)
	}
	assert.NotEmpty(t, fake.seen(), "the run goes to AWS_ENDPOINT_URL")
}

// TestConfigValidate_RefusesLocalstackEndpoint_3171: config is let through
// the root's check, as it is how the file gets fixed, but --validate makes
// the check every other command makes (#2616), so it refuses
// LOCALSTACK_ENDPOINT set alone too, exit 2; --validate-detailed refuses it
// before its credentials check's request, which would go to AWS. STS's own
// endpoint variable points that request at a server of the test's, and
// every other host meets the network block's dead proxy (#3235), so a run
// the refusal misses reaches no AWS endpoint. Under a real-AWS opt-in the
// block is off, so the test doesn't run.
func TestConfigValidate_RefusesLocalstackEndpoint_3171(t *testing.T) {
	if testenv.RealAWS() {
		t.Skip("real-AWS opt-in set: the network block is off, and a missed refusal would reach AWS")
	}
	configHome(t, "aws:\n  region: us-east-1\n")
	var calls atomic.Int32
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(sts.Close)
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("AWS_ENDPOINT_URL_STS", sts.URL)
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "")

	// Without LOCALSTACK_ENDPOINT, the credentials check is made, to the server.
	t.Setenv("LOCALSTACK_ENDPOINT", "")
	out, _ := runRootAll(t, "config", "--validate-detailed")
	require.NotZero(t, calls.Load(), "the check goes to AWS_ENDPOINT_URL_STS: %s", out)
	out, err := runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)

	t.Setenv("LOCALSTACK_ENDPOINT", "http://127.0.0.1:1")
	for _, flag := range []string{"--validate", "--validate-detailed"} {
		before := calls.Load()
		out, err := runRootAll(t, "config", flag)
		if assert.Error(t, err, "%s: %s", flag, out) {
			assert.Equal(t, ExitUsage, ExitCode(err), "%s: %v", flag, err)
			assert.Contains(t, err.Error(), "LOCALSTACK_ENDPOINT", flag)
			assert.Contains(t, err.Error(), "set AWS_ENDPOINT_URL", flag)
		}
		assert.Equal(t, before, calls.Load(), "%s: refused before any request", flag)
	}
}
