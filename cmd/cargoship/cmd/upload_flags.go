package cmd

import (
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/spf13/cobra"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// tierMaxClasses are the classes --tier-max accepts (Issue #168).
var tierMaxClasses = map[string]types.StorageClass{
	"STANDARD":     types.StorageClassStandard,
	"STANDARD_IA":  types.StorageClassStandardIa,
	"GLACIER":      types.StorageClassGlacier,
	"DEEP_ARCHIVE": types.StorageClassDeepArchive,
}

// parseTierMax returns the class upload's --tier-max value s names, "" for an
// empty s. An unknown class is a usage error (#1348).
func parseTierMax(s string) (types.StorageClass, error) {
	if s == "" {
		return "", nil
	}
	c, ok := tierMaxClasses[strings.ToUpper(s)]
	if !ok {
		return "", fmt.Errorf("%w: invalid --tier-max %q (must be STANDARD, STANDARD_IA, GLACIER, or DEEP_ARCHIVE)", ErrUsage, s)
	}
	return c, nil
}

// parseUploadTags parses upload's --tag key=value flags (Issue #183). A tag
// without "=" is a usage error (#1348).
func parseUploadTags(tags []string) (map[string]string, error) {
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		k, v, ok := strings.Cut(t, "=")
		if !ok {
			return nil, fmt.Errorf("%w: invalid --tag value %q: expected key=value", ErrUsage, t)
		}
		m[k] = v
	}
	return m, nil
}

// validateShardStrategy is pipeline.ValidateShardStrategy for a command's
// --shard-strategy: an unknown strategy is a usage error (#1348).
func validateShardStrategy(name string) error {
	if err := pipeline.ValidateShardStrategy(name); err != nil {
		return fmt.Errorf("%w: --shard-strategy: %w", ErrUsage, err)
	}
	return nil
}

// chunkShapingFlags are upload's flags that act only on chunks. A direct-mode
// upload stores each file as its own object, so none of them applies (#1461).
var chunkShapingFlags = []string{"compression-level", "shard-count", "shard-strategy", "enable-dedup", "frame-size"}

// changedFlags returns, as --name, those of names that were set on cmd's
// command line. A boolean flag set to false asks for nothing, so it's left out.
func changedFlags(cmd *cobra.Command, names ...string) []string {
	var set []string
	for _, n := range names {
		f := cmd.Flags().Lookup(n)
		if f == nil || !f.Changed || (f.Value.Type() == "bool" && f.Value.String() == "false") {
			continue
		}
		set = append(set, "--"+n)
	}
	return set
}

// shapesVerb is "shapes" or "shape", to agree with a list of flags.
func shapesVerb(flags []string) string {
	if len(flags) == 1 {
		return "shapes"
	}
	return "shape"
}

// validateTracingFlags checks upload's --tracing-exporter, and that the otlp
// exporter, when tracing is on, has the --tracing-endpoint it needs (#1463).
// Both were found by the tracer's setup, after the bucket was reached, and
// exited 1.
func validateTracingFlags(enabled bool, exporter, endpoint string) error {
	switch exporter {
	case "stdout", "otlp", "none":
	default:
		return fmt.Errorf("%w: invalid --tracing-exporter %q (must be stdout, otlp or none)", ErrUsage, exporter)
	}
	if enabled && exporter == "otlp" && endpoint == "" {
		return fmt.Errorf("%w: --tracing-exporter otlp needs --tracing-endpoint", ErrUsage)
	}
	return nil
}

// validateStorageClassFlag returns the class a --storage-class value names, in
// S3's spelling, or a usage error for a class CargoShip doesn't store in
// (#1463). It is case-insensitive and takes "-" for "_", as the cost commands
// do. upload, sync, create upload and migrate passed the value to S3 as given,
// so a typo was found by PutObject, after three retries, and the budget gate
// had already priced it at the STANDARD rate.
func validateStorageClassFlag(class string) (string, error) {
	c := cargoconfig.StorageClass(strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(class)), "-", "_"))
	if !cargoconfig.IsValidStorageClass(c) {
		return "", fmt.Errorf("%w: invalid --storage-class %q (must be STANDARD, STANDARD_IA, ONEZONE_IA, "+
			"INTELLIGENT_TIERING, GLACIER, GLACIER_IR or DEEP_ARCHIVE)", ErrUsage, class)
	}
	return string(c), nil
}
