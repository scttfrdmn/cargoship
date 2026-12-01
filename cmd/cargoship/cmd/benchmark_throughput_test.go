package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/compression"
)

// benchmarkFixture is three results for 10 MiB of input, as
// compression.BenchmarkCompression reports them: Throughput is the real MB/s
// and CompressionTime whole milliseconds, so the sub-millisecond s2 run is 0.
func benchmarkFixture() []compression.CompressionResult {
	const tenMiB = 10 << 20
	return []compression.CompressionResult{
		{Algorithm: compression.AlgorithmS2, Level: 5, OriginalSize: tenMiB, CompressedSize: 1360,
			CompressionRatio: 7710.12, CompressionTime: 0, Throughput: 12000.5},
		{Algorithm: compression.AlgorithmZstd, Level: 19, OriginalSize: tenMiB, CompressedSize: 1000,
			CompressionRatio: 10485.76, CompressionTime: 25, Throughput: 400},
		{Algorithm: compression.AlgorithmGzip, Level: 6, OriginalSize: tenMiB, CompressedSize: 34953,
			CompressionRatio: 300, CompressionTime: 12, Throughput: 833.3},
	}
}

// captureOSStdout runs fn and returns what it wrote to os.Stdout.
func captureOSStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	done := make(chan string)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	fn()
	_ = w.Close()
	os.Stdout = orig
	return <-done
}

// tableRow returns the table line for algorithm at level.
func tableRow(t *testing.T, out, algorithm, level string) []string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		cells := strings.Split(line, "│")
		if len(cells) < 3 {
			cells = strings.Split(line, "|")
		}
		var trimmed []string
		for _, c := range cells {
			if c = strings.TrimSpace(c); c != "" {
				trimmed = append(trimmed, c)
			}
		}
		if len(trimmed) >= 7 && trimmed[0] == algorithm && trimmed[1] == level {
			return trimmed
		}
	}
	t.Fatalf("no table row for %s level %s in:\n%s", algorithm, level, out)
	return nil
}

// TestBenchmarkTable_SpeedIsThroughput is #1246: the table replaced each
// result's throughput with compression ratio per second, so SPEED (MB/s),
// the efficiency score and "Fastest" all showed ratio/s: 7710117.6 "MB/s"
// for an s2 run whose 0 ms was clamped to 1 ms.
func TestBenchmarkTable_SpeedIsThroughput(t *testing.T) {
	out := captureOSStdout(t, func() {
		require.NoError(t, outputBenchmarkTable(benchmarkFixture(), 10<<20))
	})

	s2 := tableRow(t, out, "s2", "5")
	assert.Equal(t, "12000.5", s2[5], "SPEED must be the input MB / time")
	assert.Equal(t, "0.833", s2[4], "a sub-millisecond run keeps its time")
	assert.Equal(t, "89101.7", strings.TrimSpace(strings.TrimSuffix(s2[6], "⭐")), "EFFICIENCY = 10 x ratio + MB/s")
	zstd := tableRow(t, out, "zstd", "19")
	assert.Equal(t, "400.0", zstd[5])
	assert.Equal(t, "25.000", zstd[4])
	assert.Contains(t, zstd[6], "⭐", "the highest efficiency score is starred")

	assert.Contains(t, out, "Fastest: s2 (level 5) - 12000.5 MB/s")
	assert.Contains(t, out, "Best Overall: zstd (level 19)")
	assert.NotContains(t, out, "7710120.0", "ratio per (clamped) second is not a speed")
}

// TestBenchmarkTable_AgreesWithJSON: the table and the JSON name the same
// fastest and best algorithms for the same results.
func TestBenchmarkTable_AgreesWithJSON(t *testing.T) {
	results := benchmarkFixture()
	table := captureOSStdout(t, func() { require.NoError(t, outputBenchmarkTable(results, 10<<20)) })
	jsonOut := captureOSStdout(t, func() { require.NoError(t, outputBenchmarkJSON(results)) })

	var doc struct {
		Results         []compression.CompressionResult          `json:"results"`
		Recommendations map[string]compression.CompressionResult `json:"recommendations"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &doc))
	assert.Equal(t, benchmarkFixture(), doc.Results, "printing the table must not rewrite the results")
	fastest := doc.Recommendations["fastest"]
	best := doc.Recommendations["best_overall"]
	assert.Equal(t, compression.AlgorithmS2, fastest.Algorithm)
	assert.Contains(t, table, fmt.Sprintf("Fastest: %s (level %d)", fastest.Algorithm, fastest.Level))
	assert.Contains(t, table, fmt.Sprintf("Best Overall: %s (level %d)", best.Algorithm, best.Level))
	assert.Equal(t, compression.AlgorithmZstd, best.Algorithm)
}

// TestBenchmark_JSONStdoutIsJSON: with --format json, stdout must be one
// JSON document; the progress lines went to stdout first.
func TestBenchmark_JSONStdoutIsJSON(t *testing.T) {
	var stderr bytes.Buffer
	var err error
	out := captureOSStdout(t, func() {
		c := NewBenchmarkCmd()
		c.SetArgs([]string{"--size", "64KB", "--data-type", "text", "--format", "json"})
		c.SetErr(&stderr)
		c.SilenceUsage = true
		err = c.Execute()
	})
	require.NoError(t, err)

	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &doc), "stdout must be valid JSON:\n%s", out)
	assert.Contains(t, doc, "results")
	assert.Contains(t, stderr.String(), "Starting compression algorithm benchmark", "progress goes to stderr")
}
