package cmd

import (
	"bytes"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestEstimateEarlyDeletion pins #1531 (d): deleting a vacated chunk before
// its class's minimum storage duration is billed for the days remaining, at
// least the class's minimum billable size, at the fallback table's price.
func TestEstimateEarlyDeletion(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	const gib = 1 << 30
	vacated := func(size int64, age time.Duration) pipeline.SourceChunk {
		return pipeline.SourceChunk{Size: size, LastModified: now.Add(-age), Vacated: true}
	}
	day := 24 * time.Hour
	tests := []struct {
		name       string
		class      types.StorageClass
		sources    []pipeline.SourceChunk
		wantChunks int
		wantDays   int
		wantUSD    float64
	}{
		{"STANDARD has no minimum", types.StorageClassStandard, []pipeline.SourceChunk{vacated(gib, 0)}, 0, 0, 0},
		{"INTELLIGENT_TIERING has no minimum", types.StorageClassIntelligentTiering, []pipeline.SourceChunk{vacated(gib, 0)}, 0, 0, 0},
		// 12 GiB at $0.0125 a GB-month for 20 of 30 days.
		{"STANDARD_IA, 10 days old", types.StorageClassStandardIa, []pipeline.SourceChunk{vacated(12*gib, 10*day)}, 1, 30, 0.1},
		{"STANDARD_IA, past its 30 days", types.StorageClassStandardIa, []pipeline.SourceChunk{vacated(12*gib, 31*day)}, 0, 30, 0},
		{"STANDARD_IA, kept, not deleted", types.StorageClassStandardIa,
			[]pipeline.SourceChunk{{Size: 12 * gib, LastModified: now}}, 0, 30, 0},
		// 3 GiB at $0.004 for 60 of 90 days.
		{"GLACIER_IR, 30 days old", types.StorageClassGlacierIr, []pipeline.SourceChunk{vacated(3*gib, 30*day)}, 1, 90, 0.024},
		// 10 GiB at $0.01 for all 30 days, twice.
		{"ONEZONE_IA, two new chunks", types.StorageClassOnezoneIa,
			[]pipeline.SourceChunk{vacated(10*gib, 0), vacated(10*gib, 0)}, 2, 30, 0.2},
		// Billed at 128 KiB, not 1 KiB.
		{"STANDARD_IA, under the minimum size", types.StorageClassStandardIa,
			[]pipeline.SourceChunk{vacated(1024, 0)}, 1, 30, 128.0 / (1024 * 1024) * 0.0125},
		{"GLACIER, restored and new", types.StorageClassGlacier, []pipeline.SourceChunk{vacated(gib, 0)}, 1, 90, 0.0036 * 3},
		{"DEEP_ARCHIVE, restored and new", types.StorageClassDeepArchive, []pipeline.SourceChunk{vacated(gib, 0)}, 1, 180, 0.00099 * 6},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := estimateEarlyDeletion(tt.class, tt.sources, now)
			if got.chunks != tt.wantChunks || got.minDays != tt.wantDays || math.Abs(got.usd-tt.wantUSD) > 1e-9 {
				t.Errorf("estimateEarlyDeletion = %d chunk(s), %d days, $%g; want %d, %d, $%g",
					got.chunks, got.minDays, got.usd, tt.wantChunks, tt.wantDays, tt.wantUSD)
			}
		})
	}

	// A chunk past the minimum by its LastModified isn't priced, but a
	// lifecycle move into the class restarts the count, so it is noted.
	ed := estimateEarlyDeletion(types.StorageClassStandardIa, []pipeline.SourceChunk{vacated(gib, 31*day), vacated(gib, 40*day)}, now)
	if ed.older != 2 || ed.chunks != 0 || !strings.Contains(ed.caveat(), "2 STANDARD_IA chunk(s) written more than 30 days ago") ||
		!strings.Contains(ed.caveat(), "lifecycle rule") {
		t.Errorf("older = %d, chunks = %d, caveat %q", ed.older, ed.chunks, ed.caveat())
	}
	if c := estimateEarlyDeletion(types.StorageClassStandardIa, []pipeline.SourceChunk{vacated(gib, 0)}, now).caveat(); c != "" {
		t.Errorf("caveat %q for a young chunk only", c)
	}
}

func TestEarlyDeletionString(t *testing.T) {
	ed := earlyDeletion{class: types.StorageClassStandardIa, minDays: 30, chunks: 2, usd: 1.234}
	s := ed.String()
	for _, want := range []string{"deletes 2 STANDARD_IA chunk(s)", "30-day minimum storage duration", "early deletion", "about $1.23"} {
		if !strings.Contains(s, want) {
			t.Errorf("%q doesn't contain %q", s, want)
		}
	}
	ed.usd = 0.001
	if s := ed.String(); !strings.Contains(s, "under $0.01") {
		t.Errorf("%q doesn't say under $0.01", s)
	}
}

// TestConfirmRebalance pins #1531 (d): --execute asks before deleting chunks
// young enough to be billed as an early deletion, and only then.
func TestConfirmRebalance(t *testing.T) {
	now := time.Now()
	young := []pipeline.SourceChunk{{Size: 1 << 30, LastModified: now, Vacated: true}}
	notTerminal := func(t *testing.T) *os.File {
		t.Helper()
		p := filepath.Join(t.TempDir(), "in")
		if err := os.WriteFile(p, []byte("y\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}

	t.Run("nothing moves", func(t *testing.T) {
		var out bytes.Buffer
		if err := confirmRebalance(notTerminal(t), &out, types.StorageClassStandardIa, nil, false, now); err != nil || out.Len() > 0 {
			t.Errorf("err = %v, output %q; want neither", err, out.String())
		}
	})
	t.Run("no charge, no question", func(t *testing.T) {
		var out bytes.Buffer
		if err := confirmRebalance(notTerminal(t), &out, types.StorageClassStandard, young, false, now); err != nil {
			t.Fatalf("err = %v", err)
		}
		if !strings.Contains(out.String(), "Writing the new chunks in STANDARD") || strings.Contains(out.String(), "Proceed") {
			t.Errorf("output %q", out.String())
		}
	})
	t.Run("--yes", func(t *testing.T) {
		var out bytes.Buffer
		if err := confirmRebalance(notTerminal(t), &out, types.StorageClassStandardIa, young, true, now); err != nil {
			t.Fatalf("err = %v", err)
		}
		if !strings.Contains(out.String(), "early deletion") || strings.Contains(out.String(), "Proceed") {
			t.Errorf("output %q", out.String())
		}
	})
	t.Run("no terminal", func(t *testing.T) {
		err := confirmRebalance(notTerminal(t), &bytes.Buffer{}, types.StorageClassStandardIa, young, false, now)
		if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--yes") {
			t.Errorf("err = %v, want a usage error naming --yes", err)
		}
	})
	for answer, ok := range map[string]bool{"y\n": true, "YES\n": true, "n\n": false, "": false} {
		t.Run("answer "+strings.TrimSpace(answer), func(t *testing.T) {
			var out bytes.Buffer
			err := confirmRebalance(strings.NewReader(answer), &out, types.StorageClassStandardIa, young, false, now)
			if (err == nil) != ok {
				t.Fatalf("answer %q: err = %v", answer, err)
			}
			if !ok && !strings.Contains(err.Error(), "cancelled") {
				t.Errorf("err = %v, want it cancelled", err)
			}
			if !strings.Contains(out.String(), "Proceed with the rebalance? [y/N]") {
				t.Errorf("output %q doesn't ask", out.String())
			}
		})
	}
}
