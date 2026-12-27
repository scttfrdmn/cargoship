package cmd

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/olekukonko/tablewriter"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/compression"
)

var (
	benchmarkSize     string
	benchmarkDataType string
	benchmarkFormat   string
	benchmarkFile     string
)

// NewBenchmarkCmd creates the benchmark command for compression algorithms
func NewBenchmarkCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "benchmark",
		Args:  cobra.NoArgs,
		Short: "Benchmark compression algorithms",
		Long: `Benchmark different compression algorithms to find the optimal one for your data.

This command tests various compression algorithms (gzip, zlib, zstd, lz4, s2)
with different compression levels to help you choose the best algorithm based
on your performance and size requirements.

The table shows, for each algorithm and level, the compressed size, the
compression ratio, the time, and the speed: the input size in MB divided by
the time. The efficiency score is 10 x the ratio plus the speed in MB/s; the
highest is starred and named "Best Overall". With --format json, stdout holds
only the JSON document and progress goes to stderr.

Examples:
  # Benchmark with random data
  cargoship benchmark --size 10MB
  
  # Benchmark with specific data type simulation
  cargoship benchmark --size 50MB --data-type text
  
  # Benchmark using a real file
  cargoship benchmark --file /path/to/data.tar
  
  # Output results in JSON format
  cargoship benchmark --size 1GB --format json`,
		RunE: runBenchmark,
	}

	cmd.Flags().StringVar(&benchmarkSize, "size", "10MB", "Size of test data to generate, at most 1TB (e.g., 1MB, 10MB, 1GB)")
	cmd.Flags().StringVar(&benchmarkDataType, "data-type", "mixed", "Type of data to simulate (text, binary, mixed, random)")
	cmd.Flags().StringVar(&benchmarkFormat, "format", "table", "Output format (table, json)")
	cmd.Flags().StringVar(&benchmarkFile, "file", "", "Use real file instead of generated data")

	return cmd
}

func runBenchmark(cmd *cobra.Command, args []string) error {
	// #1463: each of these is a usage error, found before anything is read or
	// generated.
	if benchmarkFormat != "json" && benchmarkFormat != "table" {
		return fmt.Errorf("%w: unsupported --format %q (want table or json)", ErrUsage, benchmarkFormat)
	}
	switch benchmarkDataType {
	case "random", "text", "binary", "mixed":
	default:
		return fmt.Errorf("%w: unsupported --data-type %q (want text, binary, mixed or random)", ErrUsage, benchmarkDataType)
	}
	if benchmarkFile == "" {
		// A size that isn't above 0 would panic in make, and one that isn't
		// finite or is over 1TB has no byte count to make (#2948).
		if _, err := parseBytes(benchmarkSize); err != nil {
			return fmt.Errorf("%w: invalid --size %q: %v (e.g. 1MB, 10MB, 1GB)", ErrUsage, benchmarkSize, err)
		}
	}

	// #1246: progress is a log, so it goes to stderr; stdout carries only the
	// results, which keeps --format json one parseable document.
	progress := cmd.ErrOrStderr()
	_, _ = fmt.Fprintf(progress, "🚀 Starting compression algorithm benchmark...\n\n")

	var data []byte
	var dataSize int64
	var err error

	if benchmarkFile != "" {
		// Use real file
		_, _ = fmt.Fprintf(progress, "📁 Loading data from file: %s\n", benchmarkFile)
		data, err = os.ReadFile(benchmarkFile)
		if err != nil {
			return fmt.Errorf("failed to read file: %w", err)
		}
		dataSize = int64(len(data))
		_, _ = fmt.Fprintf(progress, "   File size: %s\n\n", formatBytes(dataSize))
	} else {
		// Generate test data
		dataSize, err = parseBytes(benchmarkSize)
		if err != nil {
			return fmt.Errorf("invalid size: %w", err)
		}

		_, _ = fmt.Fprintf(progress, "📊 Generating %s of %s data...\n", benchmarkSize, benchmarkDataType)
		data, err = generateTestData(dataSize, benchmarkDataType)
		if err != nil {
			return fmt.Errorf("failed to generate test data: %w", err)
		}
		_, _ = fmt.Fprintf(progress, "   Generated: %s\n\n", formatBytes(int64(len(data))))
	}

	// Run benchmark
	dataReader := bytes.NewReader(data)
	results, err := compression.BenchmarkCompression(dataReader, dataSize)
	if err != nil {
		return fmt.Errorf("benchmark failed: %w", err)
	}
	// A run shorter than the clock's resolution has no measurable speed, and
	// JSON can't encode the +Inf it divides out to.
	for i := range results {
		if math.IsInf(results[i].Throughput, 0) || math.IsNaN(results[i].Throughput) {
			results[i].Throughput = 0
		}
	}

	// Output results
	if benchmarkFormat == "json" {
		return outputBenchmarkJSON(results)
	}
	return outputBenchmarkTable(results, dataSize)
}

// compressionMillis is how long a result took, in milliseconds. Its
// CompressionTime is whole milliseconds, 0 for a sub-millisecond run, so the
// time is recovered from the throughput, which was measured in full.
func compressionMillis(r compression.CompressionResult) float64 {
	if r.Throughput > 0 {
		return float64(r.OriginalSize) / (1024 * 1024) / r.Throughput * 1000
	}
	return float64(r.CompressionTime)
}

func generateTestData(size int64, dataType string) ([]byte, error) {
	data := make([]byte, size)

	switch dataType {
	case "random":
		// Completely random data (worst case for compression)
		if _, err := rand.Read(data); err != nil {
			return nil, fmt.Errorf("failed to generate random data: %w", err)
		}

	case "text":
		// Simulate text data with repeated patterns
		pattern := []byte("The quick brown fox jumps over the lazy dog. This is a test of compression algorithms with repeated text patterns. ")
		for i := int64(0); i < size; i++ {
			data[i] = pattern[i%int64(len(pattern))]
		}

	case "binary":
		// Simulate binary data with some patterns
		for i := int64(0); i < size; i++ {
			if i%1024 < 100 {
				data[i] = byte(i % 256) // Some pattern
			} else {
				data[i] = byte((i * 31) % 256) // Pseudo-random but deterministic
			}
		}

	case "mixed":
		// Mix of text and binary
		textPattern := []byte("Sample text content with some repetition. ")
		for i := int64(0); i < size; i++ {
			if i%100 < 80 {
				// 80% text-like data
				data[i] = textPattern[i%int64(len(textPattern))]
			} else {
				// 20% binary-like data
				data[i] = byte((i * 13) % 256)
			}
		}

	default:
		return nil, fmt.Errorf("unsupported data type: %s", dataType)
	}

	return data, nil
}

func outputBenchmarkTable(results []compression.CompressionResult, originalSize int64) error {
	termsafe.Printf("📈 Compression Benchmark Results\n")
	termsafe.Printf("   Original size: %s\n\n", formatBytes(originalSize))

	table := tablewriter.NewWriter(termsafe.Stdout())
	table.Header(
		"Algorithm",
		"Level",
		"Compressed Size",
		"Ratio",
		"Time (ms)",
		"Speed (MB/s)",
		"Efficiency Score",
	)

	// #1246: this used to overwrite each result's Throughput with ratio per
	// second (a sub-millisecond run clamped to 1 ms), so SPEED, the efficiency
	// score and "Fastest" all showed that instead of MB/s. Throughput stays the
	// input MB divided by the time, and the score is computed on its own.
	best := findBestAlgorithm(results)

	for _, result := range results {
		efficiency := fmt.Sprintf("%.1f", calculateScore(result))
		if result.Algorithm == best.Algorithm && result.Level == best.Level {
			efficiency += " ⭐"
		}

		_ = table.Append(
			string(result.Algorithm),
			fmt.Sprintf("%d", result.Level),
			formatBytes(result.CompressedSize),
			fmt.Sprintf("%.2fx", result.CompressionRatio),
			fmt.Sprintf("%.3f", compressionMillis(result)),
			fmt.Sprintf("%.1f", result.Throughput),
			efficiency,
		)
	}

	_ = table.Render()

	// Show recommendations
	termsafe.Printf("\n🎯 Recommendations:\n")
	termsafe.Printf("   Best Overall: %s (level %d) - %.2fx compression in %.3fms\n",
		best.Algorithm, best.Level, best.CompressionRatio, compressionMillis(best))

	fastest := findFastestAlgorithm(results)
	termsafe.Printf("   Fastest: %s (level %d) - %.1f MB/s\n",
		fastest.Algorithm, fastest.Level, fastest.Throughput)

	bestRatio := findBestRatioAlgorithm(results)
	termsafe.Printf("   Best Compression: %s (level %d) - %.2fx ratio\n",
		bestRatio.Algorithm, bestRatio.Level, bestRatio.CompressionRatio)

	return nil
}

func outputBenchmarkJSON(results []compression.CompressionResult) error {
	output := map[string]interface{}{
		"timestamp": time.Now().Format(time.RFC3339),
		"results":   results,
		"recommendations": map[string]interface{}{
			"best_overall":     findBestAlgorithm(results),
			"fastest":          findFastestAlgorithm(results),
			"best_compression": findBestRatioAlgorithm(results),
		},
	}

	encoder := json.NewEncoder(termsafe.Stdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(output)
}

func findBestAlgorithm(results []compression.CompressionResult) compression.CompressionResult {
	if len(results) == 0 {
		return compression.CompressionResult{}
	}

	best := results[0]
	bestScore := calculateScore(best)

	for _, result := range results[1:] {
		score := calculateScore(result)
		if score > bestScore {
			best = result
			bestScore = score
		}
	}

	return best
}

func findFastestAlgorithm(results []compression.CompressionResult) compression.CompressionResult {
	if len(results) == 0 {
		return compression.CompressionResult{}
	}

	fastest := results[0]
	for _, result := range results[1:] {
		if result.Throughput > fastest.Throughput {
			fastest = result
		}
	}

	return fastest
}

func findBestRatioAlgorithm(results []compression.CompressionResult) compression.CompressionResult {
	if len(results) == 0 {
		return compression.CompressionResult{}
	}

	best := results[0]
	for _, result := range results[1:] {
		if result.CompressionRatio > best.CompressionRatio {
			best = result
		}
	}

	return best
}

// calculateScore is the efficiency score that picks "Best Overall": 10 x the
// compression ratio plus the throughput in MB/s. Higher is better. It is a
// ranking heuristic, not a unit.
func calculateScore(result compression.CompressionResult) float64 {
	ratioScore := result.CompressionRatio * 10 // Weight compression ratio
	speedScore := result.Throughput            // MB/s

	return ratioScore + speedScore
}

// maxBenchmarkSize is the most --size generates, 1TB (#2948). The data is
// held in memory, beside each algorithm's output, so no machine runs a larger
// one, and the bound keeps every size an int64 holds.
const maxBenchmarkSize = 1 << 40

// parseBytes is --size s, a number and a unit (B, KB, MB, GB or TB, in powers
// of 1024, any case), in bytes: at least one, and at most maxBenchmarkSize.
//
// #2948: the number is checked before it is converted. Sscanf's %f takes Inf
// and NaN, and converting them, or a size over what an int64 holds, to an
// int64 is implementation-defined: on arm64 it gave the most an int64 holds,
// and make panicked or the machine ran out of memory.
func parseBytes(s string) (int64, error) {
	s = strings.ToUpper(s)
	multipliers := map[string]int64{
		"B":  1,
		"KB": 1024,
		"MB": 1024 * 1024,
		"GB": 1024 * 1024 * 1024,
		"TB": 1024 * 1024 * 1024 * 1024,
	}

	var value float64
	var unit string

	n, err := fmt.Sscanf(s, "%f%s", &value, &unit)
	if err != nil || n != 2 {
		return 0, errors.New("not a number and a unit")
	}

	multiplier, ok := multipliers[unit]
	if !ok {
		return 0, fmt.Errorf("unknown unit %q (want B, KB, MB, GB or TB)", unit)
	}

	size := value * float64(multiplier)
	switch {
	case math.IsInf(value, 0) || math.IsNaN(value):
		return 0, errors.New("not a finite number")
	case value <= 0:
		return 0, errors.New("zero or less")
	case size < 1:
		return 0, errors.New("less than one byte")
	case size > maxBenchmarkSize:
		return 0, errors.New("more than 1TB")
	}
	return int64(size), nil
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}

	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}

	units := []string{"KB", "MB", "GB", "TB", "PB"}
	return fmt.Sprintf("%.1f %s", float64(bytes)/float64(div), units[exp])
}

func init() {
	// This command will be added to root in root.go
}
