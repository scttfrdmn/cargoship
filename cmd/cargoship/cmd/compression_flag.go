package cmd

import "fmt"

// compressionLevelFlagHelp is --compression-level's help on upload, sync and
// migrate. #1254: the default is 0, content-aware. It used to be 3, so the
// help printed "(default 3)" next to "Unset = content-aware".
const compressionLevelFlagHelp = "Fixed zstd compression level for every chunk (1-22), overriding the per-chunk content-aware selection; 0 is content-aware"

// validateCompressionLevel accepts 0 (content-aware) and the zstd range 1-22.
func validateCompressionLevel(level int) error {
	if level < 0 || level > 22 {
		return fmt.Errorf("%w: --compression-level must be 0 (content-aware) or 1-22, got %d", ErrUsage, level)
	}
	return nil
}
