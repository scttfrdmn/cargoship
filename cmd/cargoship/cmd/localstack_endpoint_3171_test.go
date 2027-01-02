package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
