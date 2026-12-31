package cmd

import (
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCompressionTexts pins how info and list show a manifest's compression
// (#1447): the values it records. The placeholders a release before v0.51.0
// wrote are below the format floor (#3166), so level 3 at a ratio of 1.0 is
// shown as recorded.
func TestCompressionTexts(t *testing.T) {
	chunks := []manifest.ChunkEntry{{UncompressedSize: 1000, CompressedSize: 270}}
	tests := []struct {
		name                     string
		m                        *manifest.Manifest
		share, ratio, levelShown string
	}{
		{"measured", &manifest.Manifest{CompressionLevel: 6, CompressionRatio: 0.27, Chunks: chunks},
			"27.0% of original", "3.70:1 (27.0% of original)", "6 (the level most chunks were compressed at)"},
		{"no chunk compressed", &manifest.Manifest{CompressionLevel: 0, CompressionRatio: 1.0},
			"100.0% of original", "1.00:1 (100.0% of original)", "none (no chunk was compressed)"},
		{"level 3 at a ratio of 1.0", &manifest.Manifest{CompressionLevel: 3, CompressionRatio: 1.0, Chunks: chunks},
			"100.0% of original", "1.00:1 (100.0% of original)", "3 (the level most chunks were compressed at)"},
		{"a zero ratio", &manifest.Manifest{CompressionLevel: 9, CompressionRatio: 0},
			"0.0% of original", "0.0% of original", "9 (the level most chunks were compressed at)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := compressionShareText(tc.m); got != tc.share {
				t.Errorf("share %q, want %q", got, tc.share)
			}
			if got := compressionRatioText(tc.m); got != tc.ratio {
				t.Errorf("ratio %q, want %q", got, tc.ratio)
			}
			if got := compressionLevelText(tc.m); got != tc.levelShown {
				t.Errorf("level %q, want %q", got, tc.levelShown)
			}
		})
	}
}
