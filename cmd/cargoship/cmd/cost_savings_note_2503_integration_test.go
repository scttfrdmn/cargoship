//go:build integration

package cmd

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// savingsLine2503 is the Savings line `cost upload` prints for the upload
// under prefix of the files tree, chunked.
func savingsLine2503(t *testing.T, prefix string, tree map[string]string) string {
	t.Helper()
	e := newUploadEmulator(t)
	src := writeSourceTree(t, tree)
	_, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err)
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	out, err := runRootOut(t, "cost", "upload", "--bucket", e.bucket, "--prefix", prefix, "--upload-id", ms[0].UploadID,
		"--region", testRegion)
	require.NoError(t, err, out)
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "Savings:  ") {
			return line
		}
	}
	t.Fatalf("no Savings line in:\n%s", out)
	return ""
}

// TestCostUpload_SaysTheDataGrew pins #2503 for `cost upload`: its
// compression Savings line printed "(N% reduction)" of the cost the data
// would have uncompressed, so data that is larger stored, as incompressible
// data is with its framing, was a negative reduction. Data that grew says
// so, with the increase; a reduction is as before.
func TestCostUpload_SaysTheDataGrew(t *testing.T) {
	t.Run("incompressible data", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(2503, 1))
		tree := map[string]string{}
		for _, name := range []string{"a.bin", "b.bin", "sub/c.bin"} {
			b := make([]byte, 256<<10)
			for i := range b {
				b[i] = byte(rng.Uint32())
			}
			tree[name] = string(b)
		}
		line := savingsLine2503(t, "cost-2503-random", tree)
		assert.Contains(t, line, "none: the data is larger stored than the original (an increase of under $0.01)")
		assert.NotContains(t, line, "reduction")
	})

	t.Run("compressible data", func(t *testing.T) {
		body := strings.Repeat("cargoship-test compressible cost line, the same every time\n", 4000)
		line := savingsLine2503(t, "cost-2503-text", map[string]string{"a.txt": body, "b.txt": body, "sub/c.txt": body})
		assert.Regexp(t, `Savings:\s+\$0\.00/month \(\d+\.\d% reduction\)$`, line)
		assert.NotContains(t, line, "increase")
	})
}
