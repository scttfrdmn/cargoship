package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

var (
	lifecycleBucket       string
	lifecyclePrefix       string
	lifecycleTemplate     string
	lifecycleListOnly     bool
	lifecycleRemove       bool
	lifecycleExport       string
	lifecycleImport       string
	lifecycleRegion       string
	lifecycleEstimateSize float64
	// lifecycleEstimateObjects is --estimate-objects (#2444): 0 assumes one
	// object per 100 MiB, as the budget gate does for a chunked upload.
	lifecycleEstimateObjects int64
)

// NewLifecycleCmd creates the lifecycle management command
func NewLifecycleCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "lifecycle",
		Short: "Manage S3 lifecycle policies for cost optimization",
		Long: `Manage S3 lifecycle policies to automatically optimize storage costs.

CargoShip provides predefined lifecycle policy templates optimized for different
use cases, or you can create custom policies based on your access patterns.

A template applies to the prefix your uploads use (--prefix, the part after the
bucket in s3://bucket/prefix). Its transitions move only archive chunks, which
carry the object tag cargoship-object=chunk. Manifests are never transitioned,
so sync, list, info, verify and restore keep working without a thaw.

--prefix goes with --template only. --remove, --export, --import and showing
the rules act on the whole bucket, whatever the prefix, so a --prefix with them
is a usage error (exit 2), as is a --bucket, --prefix or --region with
--list-templates, which reads no bucket.

Chunks are tagged only when you opt in: upload or sync with --tag-chunks
(ghostship: tag_chunks: true), which needs s3:PutObjectTagging. For data
already uploaded without the tag, run 'cargoship lifecycle tag-existing
s3://bucket/prefix' once. Untagged chunks stay in the class they were uploaded
in.

The compliance-retention template also DELETES every object under the prefix,
chunks and manifests, 2,555 days (about 7 years) after it was written. It needs
a non-empty --prefix.

--estimate-size GB estimates what --template would save on that much data, and
applies nothing: nothing is written to the bucket. It compares a month in
STANDARD with a month in the template's last class, priced for the bucket's
region live from the AWS Price List where the credentials allow, else from
CargoShip's built-in table (said on stderr), and net of the config file's
contract pricing. Run the same command without --estimate-size to apply the
template. The size is stored as the --estimate-objects objects, else one per
100 MiB, as the budget gate assumes for a chunked upload. That is low for
smaller objects, such as a direct upload's files or a small incremental
version's chunks. For the count, pass --estimate-objects the prefix's object
count from S3's listing or Storage Lens, which counts every version's
chunks; the Objects line of "cargoship estimate" on the source counts one
full upload.

The objects' sizes aren't known, so the last class's month is the most S3
can bill them there, and the savings the least. Each object moved to GLACIER
or DEEP_ARCHIVE pays 40 KB of overhead, and each moved to STANDARD_IA or
ONEZONE_IA at least 128 KB. One under 128 KB stays in STANDARD under the
bucket's all_storage_classes_128K transition minimum, S3's default, and moves
to GLACIER or DEEP_ARCHIVE under varies_by_storage_class; the estimate holds
under either. For a template that moves chunks to INTELLIGENT_TIERING, it
counts the class's monitoring fee, $0.0025 per 1,000 objects of 128 KB or
more a month, on no more of the objects than the size holds at 128 KB each,
and with the count assumed it also says the most the fee can be, with every
object at 128 KB. It prices the class at its Frequent Access tier,
STANDARD's price, which is the most it costs: objects S3 moves to its colder
tiers cost less. KB, MiB and GB are binary units, as AWS bills them: 1,024
bytes, 2^20 bytes and 2^30 bytes.

Examples:
  # List available policy templates
  cargoship lifecycle --list-templates

  # Apply archive optimization to uploads under s3://my-bucket/backup
  cargoship lifecycle --bucket my-bucket --prefix backup --template archive-optimization

  # Apply a template to the whole bucket
  cargoship lifecycle --bucket my-bucket --prefix "" --template intelligent-tiering

  # Estimate a template's savings on 100 GB, without applying it
  cargoship lifecycle --bucket my-bucket --prefix backup --template archive-optimization --estimate-size 100

  # Back up the bucket's lifecycle rules, and restore them later
  cargoship lifecycle --bucket my-bucket --export policy.json
  cargoship lifecycle --bucket my-bucket --import policy.json

  # Remove lifecycle policy
  cargoship lifecycle --bucket my-bucket --remove`,
		RunE: runLifecycle,
	}

	cmd.Flags().StringVar(&lifecycleBucket, "bucket", "", "S3 bucket name (required unless listing templates)")
	cmd.Flags().StringVar(&lifecyclePrefix, "prefix", "", "Upload prefix the template applies to (s3://bucket/PREFIX); required with --template, \"\" for the whole bucket, and only with it")
	cmd.Flags().StringVar(&lifecycleTemplate, "template", "", "Lifecycle policy template to apply")
	cmd.Flags().BoolVar(&lifecycleListOnly, "list-templates", false, "List available policy templates (reads no bucket)")
	cmd.Flags().BoolVar(&lifecycleRemove, "remove", false, "Remove every CargoShip lifecycle rule in the bucket, whatever its prefix (rules with other IDs are kept)")
	cmd.Flags().StringVar(&lifecycleExport, "export", "", "Export the bucket's lifecycle rules to a file, as S3 returns them")
	cmd.Flags().StringVar(&lifecycleImport, "import", "", "Import rules from a file (an --export, or a template); rules with other IDs are kept")
	cmd.Flags().StringVar(&lifecycleRegion, "region", "", regionFlagUsage)
	cmd.Flags().Float64Var(&lifecycleEstimateSize, "estimate-size", 0, "Estimate --template's monthly savings on this many GB, without applying it (writes nothing)")
	cmd.Flags().Int64Var(&lifecycleEstimateObjects, "estimate-objects", 0, "With --estimate-size, the objects the size is stored as, which the last class bills each of (0: assume one per 100 MiB, which is low for smaller objects, such as a direct upload's files)")

	cmd.AddCommand(newLifecycleTagExistingCmd())

	return cmd
}

func runLifecycle(cmd *cobra.Command, args []string) error {
	// #1461: these each choose the operation, and the first one set won, so
	// `--template bogus --prefix p --remove` removed every CargoShip rule.
	var modes []string
	for _, m := range []struct {
		name string
		set  bool
	}{
		{"--list-templates", lifecycleListOnly}, {"--remove", lifecycleRemove},
		{"--export", lifecycleExport != ""}, {"--import", lifecycleImport != ""}, {"--template", lifecycleTemplate != ""},
	} {
		if m.set {
			modes = append(modes, m.name)
		}
	}
	if len(modes) > 1 {
		return fmt.Errorf("%w: %s each choose what lifecycle does; give one", ErrUsage, strings.Join(modes, " and "))
	}
	// #1446: --estimate-size estimates a template and writes nothing. It used
	// to apply the template too, and without --template it was ignored.
	estimateOnly := cmd.Flags().Changed("estimate-size")
	if estimateOnly {
		if err := checkLifecycleEstimate(); err != nil {
			return err
		}
	} else if cmd.Flags().Changed("estimate-objects") { // #2444
		return fmt.Errorf("%w: --estimate-objects goes with --estimate-size: it is the objects the estimate prices", ErrUsage)
	}
	if err := refuseLifecycleIgnoredFlags(cmd); err != nil { // #2212
		return err
	}

	// Handle list templates command
	if lifecycleListOnly {
		return listLifecycleTemplates()
	}

	// Validate required parameters
	if lifecycleBucket == "" {
		return fmt.Errorf("%w: bucket name is required (use --bucket)", ErrUsage) // #1309
	}

	// Resolve a template before touching AWS, so a wrong --template or a
	// missing --prefix fails without a network call (#993).
	var selected *lifecycle.PolicyTemplate
	if lifecycleTemplate != "" && !lifecycleRemove && lifecycleExport == "" && lifecycleImport == "" {
		tmpl, err := resolveLifecycleTemplate(cmd, lifecycleTemplate, lifecyclePrefix)
		if err != nil {
			return err
		}
		selected = &tmpl
	}

	// Create AWS S3 client
	ctx := context.Background()
	a, err := newLifecycleAWS(ctx, lifecycleRegion, lifecycleBucket)
	if err != nil {
		return err
	}
	manager := lifecycle.NewManager(a.client, lifecycleBucket)

	// Handle different operations
	switch {
	case estimateOnly:
		return estimateLifecycleTemplate(ctx, cmd, manager, a.bucketRegion(ctx), *selected)
	case lifecycleRemove:
		return removeLifecyclePolicy(ctx, manager)
	case lifecycleExport != "":
		return exportLifecyclePolicy(ctx, manager, lifecycleExport)
	case lifecycleImport != "":
		return importLifecyclePolicy(ctx, manager, lifecycleImport)
	case selected != nil:
		return applyLifecycleTemplate(ctx, manager, *selected)
	default:
		return showCurrentPolicy(ctx, manager)
	}
}

// lifecycleAWS is what a lifecycle run reaches AWS through.
type lifecycleAWS struct {
	// client is the bucket's lifecycle API.
	client lifecycle.S3Client
	// bucketRegion returns the bucket's region, asking S3 (one HeadBucket)
	// when the configured region may not be it.
	bucketRegion func(ctx context.Context) string
}

// newLifecycleAWS connects a lifecycle run to bucket, in region (--region; ""
// for the usual chain). Tests replace it, so that no test reaches AWS.
var newLifecycleAWS = func(ctx context.Context, region, bucket string) (lifecycleAWS, error) {
	cfg, err := loadAWSConfig(ctx, region, bucket)
	if err != nil {
		return lifecycleAWS{}, fmt.Errorf("failed to load AWS config: %w", err)
	}
	c := newS3Client(cfg)
	return lifecycleAWS{
		client:       c,
		bucketRegion: func(ctx context.Context) string { return settleBucketRegion(ctx, c, bucket) },
	}, nil
}

// refuseLifecycleIgnoredFlags refuses, as a usage error, a flag the chosen
// operation doesn't use (#2212). --prefix scopes a --template only: --remove
// removes every CargoShip rule in the bucket, whatever its prefix, so
// `--remove --prefix x` removed the template applied to y/ too, and said
// "removed successfully". --export, --import and showing the rules act on the
// whole bucket too, and --list-templates reads no bucket. Each such flag was
// accepted and ignored.
func refuseLifecycleIgnoredFlags(cmd *cobra.Command) error {
	if lifecycleListOnly {
		var set []string
		for _, f := range []string{"bucket", "prefix", "region"} {
			if cmd.Flags().Changed(f) {
				set = append(set, "--"+f)
			}
		}
		if len(set) > 0 {
			return fmt.Errorf("%w: --list-templates reads no bucket, so it takes no %s; drop it",
				ErrUsage, strings.Join(set, " or "))
		}
		return nil
	}
	if lifecycleTemplate != "" || !cmd.Flags().Changed("prefix") {
		return nil
	}
	what := "showing the rules shows every rule in the bucket"
	switch {
	case lifecycleRemove:
		what = "--remove removes every CargoShip rule in the bucket"
	case lifecycleExport != "":
		what = "--export writes every rule in the bucket"
	case lifecycleImport != "":
		what = "--import applies the file's rules, each with the prefix it records"
	}
	return fmt.Errorf("%w: --prefix applies only with --template: %s, whatever its prefix; drop --prefix", ErrUsage, what)
}

// checkLifecycleEstimate is the usage error of an --estimate-size run that
// can't estimate, or nil: it needs --template and a size above 0, and takes no
// flag that does something else (#1446).
func checkLifecycleEstimate() error {
	for _, other := range []struct {
		set  bool
		flag string
	}{
		{lifecycleListOnly, "--list-templates"},
		{lifecycleRemove, "--remove"},
		{lifecycleExport != "", "--export"},
		{lifecycleImport != "", "--import"},
	} {
		if other.set {
			return fmt.Errorf("%w: --estimate-size estimates a --template and writes nothing, so it can't be combined with %s",
				ErrUsage, other.flag)
		}
	}
	if lifecycleTemplate == "" {
		return fmt.Errorf("%w: --estimate-size needs --template: it estimates what applying that template would save (see --list-templates)",
			ErrUsage)
	}
	if size := lifecycleEstimateSize; !(size > 0) || math.IsInf(size, 1) {
		return fmt.Errorf("%w: --estimate-size must be a size in GB above 0, not %v", ErrUsage, size)
	}
	if lifecycleEstimateObjects < 0 { // #2444
		return fmt.Errorf("%w: --estimate-objects %d: give a count of 0 or more (0: one per 100 MiB)", ErrUsage,
			lifecycleEstimateObjects)
	}
	return nil
}

// estimateLifecycleTemplate prints what applying tmpl would save on
// --estimate-size GB, priced for region, and writes nothing to the bucket
// (#1446). Each price is commandCalculator's: live from the AWS Price List
// where the credentials allow, else the built-in table's, said on stderr, and
// net of the config file's contract pricing (#1443).
func estimateLifecycleTemplate(ctx context.Context, cmd *cobra.Command, manager *lifecycle.Manager, region string, tmpl lifecycle.PolicyTemplate) error {
	calc := commandCalculator(ctx, cmd.ErrOrStderr(), region)
	// #2444, #2469: the objects the last class bills each of, which the
	// estimate left out.
	objects, assumed := lifecycleEstimateObjects, lifecycleEstimateObjects == 0
	if assumed {
		objects = cost.AssumedObjects(lifecycleEstimateSize)
	}
	est, err := manager.WithPricer(calc).EstimateSavingsOf(ctx, tmpl, lifecycleEstimateSize, objects)
	if err != nil {
		return fmt.Errorf("failed to estimate savings: %w", err)
	}

	w := cmd.OutOrStdout()
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	v := newListNetView(contractConfigured(), 2, est.CurrentMonthly, est.OptimizedMonthly)
	p("💰 Savings estimate: %s, %.1f GB under %s\n", tmpl.Name, est.CurrentSizeGB, lifecycleScope())
	p("   Region: %s\n", region)
	p("   Prices: %s\n", priceSourceSummary(calc.PriceSources()))
	p("   Now, in %s: %s/month%s\n", config.StorageClassStandard, v.usd(est.CurrentMonthlyCost), v.note(est.CurrentMonthly))
	intelligentTiering := est.FinalStorageClass == string(config.StorageClassIntelligentTiering)
	atMost, atLeast := "", ""
	if est.OptimizedAtMost { // #2469
		atMost, atLeast = "at most ", "at least "
	}
	if est.FinalStorageClass != "" {
		on := ""
		if est.OptimizedAtMost { // the most on that many objects
			on = fmt.Sprintf(", on %d objects", objects)
			if assumed {
				on += ", assumed one per 100 MiB"
			}
		}
		p("   After the last transition, in %s: %s%s/month%s%s\n",
			est.FinalStorageClass, atMost, v.usd(est.OptimizedMonthlyCost), v.note(est.OptimizedMonthly), on)
	}
	if est.OptimizedAtMost && !intelligentTiering {
		// #2469: what each object costs there depends on its size, and on
		// the bucket's transition minimum for one under 128 KB.
		p("   At most, as the objects' sizes aren't known: each pays %s's minimum or overhead, and one under 128 KB "+
			"stays in STANDARD under the bucket's transition minimum all_storage_classes_128K (S3's default) or moves "+
			"to GLACIER or DEEP_ARCHIVE under varies_by_storage_class; it holds under either.\n",
			est.FinalStorageClass)
		if assumed {
			p("   One per 100 MiB is low for smaller objects, as a direct upload's files or a small incremental version's "+
				"chunks are, and more objects can cost more in %s.\n", est.FinalStorageClass)
			p("%s", lifecycleCountHint)
		}
	}
	if intelligentTiering {
		// #2444: the monitoring fee, which the estimate left out.
		on := fmt.Sprintf("%d objects", est.MonitoredObjects)
		if est.MonitoredObjects < objects {
			on = fmt.Sprintf("%d of the %d objects, as many as %.1f GB holds at 128 KB each", est.MonitoredObjects, objects,
				est.CurrentSizeGB)
		}
		if assumed {
			on += ", assumed one per 100 MiB"
		}
		mv := newListNetView(contractConfigured(), 4, est.Monitoring)
		p("   Of that, the %s monitoring fee: %s/month%s, on %s\n", config.StorageClassIntelligentTiering,
			mv.usd(est.Monitoring.NetCost), mv.note(est.Monitoring), on)
		if assumed {
			// The review of #2467: one per 100 MiB, what the budget gate
			// assumes for a chunked upload, is low for a prefix of smaller
			// objects, 100 times at 1 MiB. Say so, with the most the fee can
			// be, on every object at 128 KB, and how to give the count.
			most := pricingfallback.MonitoredAtMost(math.MaxInt64, int64(math.Round(est.CurrentSizeGB*(1<<30))))
			bound := calc.MonitoringAmount(config.StorageClassIntelligentTiering, most)
			bv := newListNetView(contractConfigured(), 4, bound)
			p("   One per 100 MiB is low for smaller objects, as a direct upload's files or a small incremental version's "+
				"chunks are: the fee is at most %s/month%s, with every object at 128 KB.\n", bv.usd(bound.NetCost), bv.note(bound))
			p("%s", lifecycleCountHint)
		}
	}
	p("   Monthly savings: %s%s (%.1f%%)\n", atLeast, v.usd(est.MonthlySavings), est.SavingsPercent)
	p("   Annual savings: %s%s\n", atLeast, v.usd(est.AnnualSavings))
	p("%s", discountsLine("   ", calc.DiscountsApplied()))
	if intelligentTiering {
		p("   %s is priced at its Frequent Access tier, STANDARD's price, the most it costs; objects S3 moves to its colder tiers cost less.\n",
			config.StorageClassIntelligentTiering)
	}
	p("   Not counted: retrieval, transition requests and minimum storage durations.\n")
	p("\nNothing was applied. To apply the template, run the same command without --estimate-size.\n")
	return nil
}

// lifecycleCountHint says where to find the count --estimate-objects takes.
// S3's listing counts a prefix's every version's chunks, and an estimate of
// the source one full upload's (the review of #2467).
const lifecycleCountHint = "   For the count, pass --estimate-objects the prefix's object count from S3's listing or Storage Lens, " +
	"which counts every version's chunks; the Objects line of `cargoship estimate` on the source counts one full upload.\n"

// lifecycleScope is what --bucket and --prefix select: "s3://BUCKET/PREFIX/",
// or "the whole bucket".
func lifecycleScope() string {
	if p := lifecycle.NormalizePrefix(lifecyclePrefix); p != "" {
		return "s3://" + lifecycleBucket + "/" + p
	}
	return "the whole bucket"
}

// listLifecycleTemplates displays available policy templates
func listLifecycleTemplates() error {
	templates := lifecycle.GetPredefinedTemplates()

	headerStyle := lipgloss.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("12")).
		MarginBottom(1)

	_, _ = fmt.Fprintln(rawStdout(), styled(headerStyle, "📋 Available Lifecycle Policy Templates")) // #2815

	for _, template := range templates {
		termsafe.Printf("\n🔧 %s (%s)\n", template.Name, template.ID)
		termsafe.Printf("   %s\n", template.Description)
		termsafe.Printf("   💰 Estimated savings: %.0f%% monthly\n", template.Savings.MonthlyPercent)

		termsafe.Printf("   📝 Rules:\n")
		for _, rule := range template.Rules {
			var parts []string
			if len(rule.Transitions) > 0 {
				transitions := make([]string, len(rule.Transitions))
				for i, t := range rule.Transitions {
					transitions[i] = fmt.Sprintf("%dd→%s", t.Days, t.StorageClass)
				}
				parts = append(parts, "chunks "+strings.Join(transitions, ", "))
			}
			if rule.Expiration != nil {
				parts = append(parts, fmt.Sprintf("DELETES all objects after %dd", rule.Expiration.Days))
			}
			if rule.AbortIncompleteUploads != nil {
				parts = append(parts, fmt.Sprintf("aborts incomplete uploads after %dd", *rule.AbortIncompleteUploads))
			}
			termsafe.Printf("      • %s: %s\n", rule.ID, strings.Join(parts, "; "))
		}
	}

	termsafe.Printf("\nTransitions move only objects tagged %s=%s (archive chunks); manifests are never transitioned.\n",
		lifecycle.ChunkTagKey, lifecycle.ChunkTagValue)
	termsafe.Printf("\n💡 Usage: cargoship lifecycle --bucket YOUR_BUCKET --prefix YOUR_PREFIX --template TEMPLATE_ID\n")
	return nil
}

// resolveLifecycleTemplate returns the built-in template scoped to the upload
// prefix. --prefix must be given explicitly ("" means the whole bucket): the
// templates used to target a fixed archives/ prefix, which silently skipped data
// at every other prefix (#993).
func resolveLifecycleTemplate(cmd *cobra.Command, templateID, prefix string) (lifecycle.PolicyTemplate, error) {
	if !cmd.Flags().Changed("prefix") {
		return lifecycle.PolicyTemplate{}, fmt.Errorf(
			"%w: --prefix is required with --template: pass the prefix your uploads use (the PREFIX in s3://bucket/PREFIX), or --prefix \"\" for the whole bucket",
			ErrUsage)
	}
	tmpl, err := lifecycle.TemplateFor(templateID, prefix)
	if err != nil {
		return lifecycle.PolicyTemplate{}, fmt.Errorf("%w: %w", ErrUsage, err)
	}
	return tmpl, nil
}

// applyLifecycleTemplate applies a resolved template to the bucket
func applyLifecycleTemplate(ctx context.Context, manager *lifecycle.Manager, tmpl lifecycle.PolicyTemplate) error {
	selectedTemplate := &tmpl

	scope := lifecycleScope()
	termsafe.Printf("📋 Applying lifecycle policy: %s\n", selectedTemplate.Name)
	termsafe.Printf("   %s\n", selectedTemplate.Description)
	termsafe.Printf("   Scope: %s (transitions apply to objects tagged %s=%s; manifests stay put)\n",
		scope, lifecycle.ChunkTagKey, lifecycle.ChunkTagValue)

	// Validate the policy
	if err := manager.ValidatePolicy(*selectedTemplate); err != nil {
		return fmt.Errorf("policy validation failed: %w", err)
	}

	// Apply the policy
	if err := manager.ApplyPolicy(ctx, *selectedTemplate); err != nil {
		return fmt.Errorf("failed to apply policy: %w", err)
	}

	termsafe.Printf("✅ Lifecycle policy applied successfully!\n")
	// #1077: chunk tagging is opt-in, so say what the template will and won't move.
	termsafe.Printf("\nℹ️  The template tiers only objects tagged %s. Uploads aren't tagged by default:\n", lifecycle.ChunkTagging)
	termsafe.Printf("   - upload or sync with --tag-chunks (ghostship config: tag_chunks: true); it needs s3:PutObjectTagging\n")
	termsafe.Printf("   - for data already uploaded, run: cargoship lifecycle tag-existing s3://%s/%s\n",
		lifecycleBucket, lifecycle.NormalizePrefix(lifecyclePrefix))
	termsafe.Printf("   Untagged objects stay in the class they were uploaded in. Manifests are never tagged.\n")
	return nil
}

// removeLifecyclePolicy removes the lifecycle policy from the bucket
func removeLifecyclePolicy(ctx context.Context, manager *lifecycle.Manager) error {
	termsafe.Printf("🗑️ Removing lifecycle policy from bucket...\n")

	if err := manager.RemovePolicy(ctx); err != nil {
		return fmt.Errorf("failed to remove policy: %w", err)
	}

	termsafe.Printf("✅ Lifecycle policy removed successfully!\n")
	return nil
}

// exportLifecyclePolicy writes the bucket's lifecycle rules to a file, every
// field as S3 returned it, so --import restores them (#996: it wrote an empty
// rule list and printed the bucket's rule count).
func exportLifecyclePolicy(ctx context.Context, manager *lifecycle.Manager, filename string) error {
	termsafe.Printf("📤 Exporting current lifecycle policy to %s...\n", filename)

	data, n, err := manager.ExportConfiguration(ctx)
	if err != nil {
		return fmt.Errorf("failed to export policy: %w", err)
	}
	if err := os.WriteFile(filename, data, 0o600); err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}

	termsafe.Printf("✅ Policy exported successfully!\n")
	termsafe.Printf("   Rules: %d\n", n)
	if n == 0 {
		termsafe.Printf("   The bucket has no lifecycle rules.\n")
	}
	return nil
}

// importLifecyclePolicy imports a policy from a file
func importLifecyclePolicy(ctx context.Context, manager *lifecycle.Manager, filename string) error {
	termsafe.Printf("📥 Importing lifecycle policy from %s...\n", filename)

	// Read file
	data, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}

	// #996: a file --export wrote restores the rules it holds, merged into
	// the bucket's like a template (other rules stay).
	if lifecycle.IsExportedConfiguration(data) {
		n, err := manager.ImportConfiguration(ctx, data)
		if err != nil {
			return fmt.Errorf("failed to import policy: %w", err)
		}
		termsafe.Printf("✅ Policy imported and applied successfully!\n")
		termsafe.Printf("   Rules: %d (rules with other IDs were kept)\n", n)
		return nil
	}

	// Import policy
	template, err := manager.ImportPolicy(string(data))
	if err != nil {
		return fmt.Errorf("failed to import policy: %w", err)
	}

	// Apply the imported policy
	if err := manager.ApplyPolicy(ctx, *template); err != nil {
		return fmt.Errorf("failed to apply imported policy: %w", err)
	}

	termsafe.Printf("✅ Policy imported and applied successfully!\n")
	termsafe.Printf("   Policy: %s\n", template.Name)
	termsafe.Printf("   Rules: %d\n", len(template.Rules))
	return nil
}

// showCurrentPolicy displays the current lifecycle policy
func showCurrentPolicy(ctx context.Context, manager *lifecycle.Manager) error {
	termsafe.Printf("📋 Current lifecycle policy for bucket: %s\n\n", lifecycleBucket)

	currentPolicy, err := manager.GetCurrentPolicy(ctx)
	if err != nil {
		// Check if it's a "no policy" error
		if strings.Contains(err.Error(), "NoSuchLifecycleConfiguration") {
			termsafe.Printf("❌ No lifecycle policy configured for this bucket.\n")
			termsafe.Printf("\n💡 Use --template to apply a predefined policy or --list-templates to see options.\n")
			return nil
		}
		return fmt.Errorf("failed to get current policy: %w", err)
	}

	termsafe.Printf("✅ Active lifecycle policy found\n")
	termsafe.Printf("   Rules: %d\n\n", len(currentPolicy.Rules))

	// Display rules in a readable format. #1921: every field but Status is
	// optional, and rules other tools wrote (the console, Terraform) leave
	// out what they don't use. A date-based transition (no Days) or a rule
	// with no ID panicked this.
	for i, rule := range currentPolicy.Rules {
		id := aws.ToString(rule.ID)
		if id == "" {
			id = "(no ID)"
		}
		termsafe.Printf("🔧 Rule %d: %s\n", i+1, id)
		termsafe.Printf("   Status: %s\n", rule.Status)
		for _, line := range lifecycleFilterLines(rule) {
			termsafe.Printf("   %s\n", line)
		}

		// Show transitions
		if len(rule.Transitions) > 0 {
			termsafe.Printf("   Transitions:\n")
			for _, transition := range rule.Transitions {
				termsafe.Printf("      • %s → %s\n", lifecycleWhen(transition.Days, transition.Date), transition.StorageClass)
			}
		}

		// Show expiration
		if e := rule.Expiration; e != nil {
			switch {
			case e.Days != nil || e.Date != nil:
				termsafe.Printf("   Expiration: %s\n", lifecycleWhen(e.Days, e.Date))
			case aws.ToBool(e.ExpiredObjectDeleteMarker):
				termsafe.Printf("   Expiration: expired object delete markers\n")
			}
		}

		termsafe.Println()
	}

	return nil
}

// lifecycleWhen is when a transition or an expiration of a lifecycle rule
// takes effect: after a number of days, or on a date, which S3 keeps at
// midnight UTC (#1921).
func lifecycleWhen(days *int32, date *time.Time) string {
	switch {
	case days != nil:
		return fmt.Sprintf("After %d days", aws.ToInt32(days))
	case date != nil:
		return "On " + aws.ToTime(date).UTC().Format(time.DateOnly)
	default:
		return "With no time set"
	}
}

// lifecycleFilterLines is what rule applies to, one line each: its prefix,
// tags and object sizes, or every object (#1921). A rule may have no filter,
// an empty one, or the top-level prefix rules had before Filter.
func lifecycleFilterLines(rule s3types.LifecycleRule) []string {
	var lines []string
	add := func(prefix *string, tags []s3types.Tag, over, under *int64) {
		if p := aws.ToString(prefix); p != "" {
			lines = append(lines, "Prefix: "+p)
		}
		for _, tag := range tags {
			lines = append(lines, fmt.Sprintf("Tag: %s = %s", aws.ToString(tag.Key), aws.ToString(tag.Value)))
		}
		if over != nil {
			lines = append(lines, fmt.Sprintf("Size: over %d bytes", aws.ToInt64(over)))
		}
		if under != nil {
			lines = append(lines, fmt.Sprintf("Size: under %d bytes", aws.ToInt64(under)))
		}
	}
	if f := rule.Filter; f != nil {
		var tags []s3types.Tag
		if f.Tag != nil {
			tags = []s3types.Tag{*f.Tag}
		}
		add(f.Prefix, tags, f.ObjectSizeGreaterThan, f.ObjectSizeLessThan)
		if a := f.And; a != nil {
			add(a.Prefix, a.Tags, a.ObjectSizeGreaterThan, a.ObjectSizeLessThan)
		}
	} else {
		// S3 still returns rules scoped by the deprecated top-level prefix.
		//lint:ignore SA1019 see above
		add(rule.Prefix, nil, nil, nil) //nolint:staticcheck // see above
	}
	if len(lines) == 0 {
		return []string{"Filter: every object"}
	}
	return lines
}

// tagChunksFlagHelp is the --tag-chunks help shared by every command that
// writes data objects (#1077).
const tagChunksFlagHelp = "Write every chunk and direct-mode object with the tag " + lifecycle.ChunkTagging +
	" that lifecycle templates tier by (needs s3:PutObjectTagging; manifests are never tagged)"

// tagExistingWorkers bounds the concurrent tag reads and writes of tag-existing.
const tagExistingWorkers = 16

// objectTaggingAPI is the S3 surface tag-existing reads and writes tags with.
type objectTaggingAPI interface {
	GetObjectTagging(ctx context.Context, in *s3.GetObjectTaggingInput, optFns ...func(*s3.Options)) (*s3.GetObjectTaggingOutput, error)
	PutObjectTagging(ctx context.Context, in *s3.PutObjectTaggingInput, optFns ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error)
	// ListObjectsV2 checks whether an upload is stored where an object was
	// found, when that is not its key (tagDataObject).
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
}

// tagExistingReport is what one tag-existing run found and did.
type tagExistingReport struct {
	Bucket            string   `json:"bucket"`
	Prefix            string   `json:"prefix"`
	DryRun            bool     `json:"dry_run"`
	Uploads           int      `json:"uploads"`
	Objects           int      `json:"objects"`
	Tagged            int      `json:"tagged"`
	AlreadyTagged     int      `json:"already_tagged"`
	Failed            int      `json:"failed"`
	Failures          []string `json:"failures,omitempty"`
	UnreadableUploads []string `json:"unreadable_uploads,omitempty"`
	// CleanedCopies is how many copies of the uploads' direct files that a
	// resume kept where a direct upload before v0.52.0 stored them, under
	// the prefix with its // or . or .. collapsed, it judged (#2126), and
	// CleanedCopiesTagged, CleanedCopiesAlreadyTagged, CleanedCopiesFailed
	// and CleanedCopyFailures what came of them, as Tagged, AlreadyTagged,
	// Failed and Failures say of Objects. #2147 review, L2: those fields
	// count what they counted before, the objects the manifests name, so a
	// script that compares Objects with the manifests' files reads them as
	// it did. KeptCleanedCopies are the keys of the copies it left untagged,
	// as another upload's they may be, and CleanedCopyErrors the roots of
	// them it couldn't list, with why. copyListFailures are those of them S3
	// didn't deny: only they fail the run.
	CleanedCopies              int      `json:"cleaned_copies"`
	CleanedCopiesTagged        int      `json:"cleaned_copies_tagged"`
	CleanedCopiesAlreadyTagged int      `json:"cleaned_copies_already_tagged"`
	CleanedCopiesFailed        int      `json:"cleaned_copies_failed"`
	CleanedCopyFailures        []string `json:"cleaned_copy_failures,omitempty"`
	KeptCleanedCopies          []string `json:"kept_cleaned_copies,omitempty"`
	CleanedCopyErrors          []string `json:"cleaned_copy_errors,omitempty"`
	copyListFailures           []string
	// OutsideObjects are the keys of the objects outside the roots of the
	// uploads that name them that --allow-outside-objects tags, or would in
	// a dry run (#2770): in no upload's root, or in a root of another upload
	// here that holds no manifest (the #2777 review, round 3), or with
	// another key whose tags S3 denied reading (round 5, finding 1). They
	// are counted among Objects.
	OutsideObjects []string `json:"outside_objects,omitempty"`
	// KeptObjects are the objects the manifests name that it left untagged,
	// in a dry run too, as each may not be the naming upload's, and why
	// (#2770; the #2777 review, round 2): the rest are tagged. Only one
	// --allow-outside-objects tags, not already tagged, fails the run
	// (keptFails, round 8), and one a read judging it needed failed for,
	// whatever the flags (keptObject.Unjudged, #2864). Those that are named
	// are counted among Objects, and not among Failed.
	KeptObjects []keptObject `json:"kept_objects,omitempty"`
	// KeptOtherUploads is how many of KeptObjects no flag tags, as each may
	// be another upload's (#2795), not one a read failed to judge (#2864): a
	// version that names one may have been
	// planted by anyone who may write under the prefix. They fail nothing,
	// so a scheduled run that checks only its exit code reads them here, 0
	// included, as the warning on stderr sums them up.
	KeptOtherUploads int `json:"kept_other_uploads"`
}

func newLifecycleTagExistingCmd() *cobra.Command {
	var region string
	var dryRun, asJSON, allowOutside bool
	cmd := &cobra.Command{
		Use:   "tag-existing S3_URL",
		Short: "Tag the chunks of existing archives so lifecycle templates tier them",
		Long: `Tag the data objects of existing archives with ` + lifecycle.ChunkTagging + `.

The lifecycle templates transition only objects that carry that tag, so manifests
are never moved to a colder class. Uploads are tagged only with --tag-chunks
(ghostship: tag_chunks: true). Run this once for data uploaded without it,
including every archive from before v0.44.0.

It reads every upload's manifest under S3_URL (decrypting it with KMS when it
is encrypted) and tags only the chunk and direct-mode objects the manifest
references, resolved against the prefix the manifest was read from. Manifests
are never tagged. Tags already on an object are kept. An object that already
carries the tag isn't tagged again, but is judged as the others are: one it
keeps is listed in kept_objects, tag or not, or, for a resume's copy that was
judged and that no flag tags (below), in kept_cleaned_copies. So running it
again is safe.

Before it tags anything, in a dry run too, it judges each object it would tag
outside the roots of the uploads whose manifests name it (each one's
uploads/<id>/, in either form; one in another upload's root that upload's
manifest doesn't name is outside them), by every key S3 stores it at: the key a
manifest names, and each other key restore reads it at, such as the key a
release before #1637 read a chunk at. The copy of a direct file that a resume
kept is judged on its own (https://github.com/scttfrdmn/cargoship/issues/2770). A manifest planted under
the prefix by anyone who may write there can name any object of the bucket, and
every lifecycle rule that selects the tag transitions or expires what carries
it. Each such object that isn't provably the naming upload's is kept untagged
and named, with why, in the report and in --json's kept_objects, and the rest
are tagged. The run then exits 1 if --allow-outside-objects would tag one of
those kept that doesn't already carry the tag. One no flag tags fails
nothing, as no flag changes what is done with it, and neither does one that
already carries the tag, as one tagged by hand once checked does, nor a
resume's copy in the naming upload's root under the prefix with its // or .
or .. collapsed that S3 denies listing, as it does a role whose
s3:ListBucket reaches the prefix as typed alone. A direct file there fails
the run, as before v0.55.0, and the flag tags it. One that a read it needed
to judge failed for, with an error other than a denial or a not-found, such
as a throttle (503 SlowDown) or a 5xx, is kept whatever the flags, naming the
error, and fails the run, as before v0.55.0: run it again once S3 answers
(https://github.com/scttfrdmn/cargoship/issues/2864). When none of those kept
fails the run, they are summed up on stderr as a warning, as a failing
run's error sums them up, and --json's kept_other_uploads counts those no flag
tags, 0 included, for a scheduled run that checks only its exit code
(https://github.com/scttfrdmn/cargoship/issues/2795). A version
that names another upload's objects may have been planted by anyone who may
write under the prefix: find out who wrote the manifests that name a kept
object before you tag it, or anything else, by hand. It lists no uploads/
tree to judge one, but
reads the tags (a GET) at each other key of each judged object outside the
roots of the uploads that name it, to tell whether S3 stores it there too. A
key S3 answers NotFound for, or whose current version is a delete marker, is
taken as not stored. One with a key whose tags S3 denies reading is kept: it
may be stored there. So is one in a root S3 denies listing, where whether
another upload's manifest is stored can't be told, unless another spelling
of that root (rooted, or under the prefix with its // or . or .. collapsed or
not) holds a manifest: every spelling is listed, and one that holds a
manifest keeps it whatever the flags.

One in a rooted spelling of the naming upload's roots, /p/uploads/<id>/, where
a release before v0.44.0 stored the uploads of s3://b//p, their manifests
included, is kept while a manifest is stored there. So is one in the naming
upload's root under the prefix with its // or . or .. collapsed,
x/y/uploads/<id>/ under x//y, where a direct upload before v0.52.0 stored its
files, and a resume kept copies of them: a direct upload to x/y stores its
files there too, and its manifest once it saves one. One in the root
of an upload here whose manifest can't be read, or that holds another upload's
manifest, is kept.
One in the root of an upload in another dataset's uploads/ tree, nested in the
prefix, beside it or its parent's, or a rooted one, in any spelling of its key
(rooted, and under the prefix with its // or . or .. collapsed or not), is kept
whatever the flags: it may be that upload's. That includes a genuine chunk
a balance --execute from v0.42.0 to v0.51.1 stored under the prefix "uploads",
and a file a direct upload before v0.31.0 stored at an upload-shaped path. It
isn't transitioned, so it is billed at its storage class until it is removed,
or tagged by hand once checked.

--allow-outside-objects tags, and names, each object in no upload's root, as a
direct upload before v0.31.0 stored each file at <prefix>/<path>, and a balance
--execute of a release from v0.42.0 to v0.51.1 in a bucket named "uploads"
stored the chunks it made; and each in the uploads/<id>/ of another upload
here whose root holds no manifest, as an upload still storing has saved none
yet, and a version a prune compacted names its pruned ancestors' objects in
theirs, which a planted manifest can claim as it claims any key; and each in
a rooted spelling of the naming upload's roots that holds no manifest, as an
upload a release before v0.44.0 stored there, interrupted, may yet be resumed,
and a resume from v0.44.0 to v0.51.1 stored a direct upload's files there; and
each in the naming upload's root under the prefix with its // or . or ..
collapsed that holds no manifest, as a direct upload before v0.52.0 stored its
files there, and a resume kept copies of them, but a direct upload to the
prefix so collapsed still storing has saved none yet, and a manifest planted
under the prefix can claim its ID; and
each with
another key whose tags S3 denies reading, as S3 does for a key that doesn't
exist where your s3:ListBucket doesn't reach (a role scoped to s3:prefix p/*
is denied each /p/uploads/<id>/ twin of an upload that records the rooted
prefix /p): with the flag a denied key reads as not stored; and each in a
root S3 denies listing, as it does a role whose s3:ListBucket is scoped to
p/* each /p/uploads/<id>/, and no other spelling of it holds a manifest:
with the flag that root reads as holding none. Check first that the manifests are genuine: with the flag you also
vouch that nothing is
storing to the prefix, or to it with its // or . or .. collapsed, so don't
pass it while a fleet writer stores there. It changes nothing else. One that already carries the
tag is judged as any other, every run: a kept one is named with the tag it
carries, which tag-existing never removes, and fails nothing.

Under a prefix with an interior // or a . or .. segment, it also tags the copy
of each direct-mode file that a resume kept where a direct upload before
v0.52.0 stored it, under the prefix with those collapsed, judged as any
other object in that root: only --allow-outside-objects tags it while the
root holds no manifest. One no flag tags, as in a root that holds a
manifest, is named in --json's kept_cleaned_copies, and fails nothing. A
lifecycle rule on S3_URL doesn't reach those copies. A root of them S3
denies listing is reported, and its copies left untagged.

It exits non-zero if any manifest can't be read, any object can't be tagged or
is kept untagged where --allow-outside-objects would tag it, or a root of
those copies can't be listed for another reason,
after tagging everything it could. The identity needs s3:ListBucket,
s3:GetObject, s3:GetObjectTagging and s3:PutObjectTagging (and kms:Decrypt for
encrypted manifests). --dry-run needs no write access.

Examples:
  # See what would be tagged
  cargoship lifecycle tag-existing s3://my-bucket/backup --dry-run

  # Tag them
  cargoship lifecycle tag-existing s3://my-bucket/backup --region us-west-2`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, prefix, err := parseS3URL(args[0])
			if err != nil || bucket == "" {
				return fmt.Errorf("%w: invalid S3 URL %q: want s3://BUCKET[/PREFIX]", ErrUsage, args[0])
			}
			prefix = strings.Trim(prefix, "/")

			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			cfg, err := loadAWSConfig(ctx, region, bucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}
			s3Client := newS3Client(cfg)

			manifests, unreadable, err := listUploadManifestsChecked(ctx, s3Client, newKMSClient(cfg, s3Client, bucket), bucket, prefix)
			if err != nil {
				return err
			}
			report := &tagExistingReport{Bucket: bucket, Prefix: prefix, DryRun: dryRun, Uploads: len(manifests)}
			for _, u := range unreadable {
				report.UnreadableUploads = append(report.UnreadableUploads, fmt.Sprintf("%s: %v", u.UploadID, u.Err))
			}
			// #2770: judged before anything is tagged, in a dry run too.
			objects, outside := judgeTaggedOutside(ctx, s3Client, bucket, prefix, manifests, unreadable,
				dataObjectKeys(manifests, prefix), allowOutside)
			report.OutsideObjects = outside
			tagExistingObjects(ctx, s3Client, bucket, objects, dryRun, report)

			if err := printTagExistingReport(cmd.OutOrStdout(), report, asJSON); err != nil {
				return err
			}
			// The #2777 review, round 9: kept objects that fail nothing are
			// said on stderr too, as a failing run's error says them.
			if len(report.KeptObjects) > 0 && !slices.ContainsFunc(report.KeptObjects, keptFails) {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: tag-existing: %s\n",
					keptSummary(report.Bucket, report.Prefix, report.KeptObjects))
			}
			return tagExistingError(report, unreadable)
		},
	}
	cmd.Flags().StringVar(&region, "region", "", regionFlagUsage)
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report what would be tagged without changing any tags")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the report as JSON")
	cmd.Flags().BoolVar(&allowOutside, "allow-outside-objects", false, allowOutsideTagFlagHelp)
	return cmd
}

// dataObject is a data object the manifests reference: the key it resolves
// to, and the other keys it may be stored at (manifest.ObjectKeys), of which
// twin is its pre-#1012 one (manifest.LegacySlashedKey). cleaned is whether
// key is a direct file's in the prefix as path.Join cleaned it, where a
// release before #2052 stored it (manifest.ObjectKeys.InCleanedPrefix), and own
// whether that key is shaped like an upload's own object, a chunk's or a
// manifest's (manifest.ObjectKeys.OwnObjectInCleanedPrefix, #2088 review R2),
// or a file of an upload a prune before v0.52.0 merged into a version it
// compacted, with root set (manifest.ObjectKeys.CompactedRootFile, #2689
// review, 3).
//
// #2126: copyRoot is the root under the prefix as path.Join cleaned it that
// key is in when key is a copy of a direct file a resume kept there
// (manifest.CleanedCopyKey), with cleaned set, and nested whether it is in an
// upload root below the upload's own there.
//
// #2770: by are the uploads whose manifests name key, and prior is its
// PriorObjectKey (#1637), "" for none. located is where judgeTaggedOutside
// found it, for one it judged, which tagDataObject tags it at, and kept why
// it is not tagged at all, as it may not be the naming upload's.
type dataObject struct {
	key          string
	alts         []string
	twin         string
	cleaned, own bool
	root         bool
	copyRoot     string
	nested       bool
	by           []string
	prior        string
	located      *locatedObject
	kept         *keptObject
	// vouched is whether --allow-outside-objects tags it for what S3
	// denied judgeTaggedOutside (the #2777 review, round 9, finding 1): a
	// denied LIST of a root it is in reads as holding no manifest, as the
	// operator vouches, where tagDataObject and storedCopies list again.
	vouched bool
}

// dataObjectKeys returns the distinct data objects the manifests reference:
// chunk keys and per-file keys (direct-mode objects, or the chunk a packed
// file sits in), resolved against readPrefix, the prefix the manifests were
// read from, sorted by key. A key shaped like a manifest is never returned,
// whatever a manifest says, and neither is an other key of that shape.
//
// #2126: with the copy of each direct file a resume may have kept where a
// direct upload before #2052 stored it (manifest.CleanedCopyKey), which no
// manifest names, so a rule that covers it tiers it with the file.
// tagExistingObjects tags only those stored, under #2088 review H1's binding.
func dataObjectKeys(manifests []*manifest.Manifest, readPrefix string) []dataObject {
	seen := make(map[string]bool)
	named := make(map[string]int) // the index in objects of each key, #2770
	var objects []dataObject
	add := func(m *manifest.Manifest, at *manifest.ObjectKeys, raw string) {
		if raw == "" {
			return
		}
		k := at.Key(raw)
		if i, ok := named[k]; ok {
			if !slices.Contains(objects[i].by, m.UploadID) {
				objects[i].by = append(objects[i].by, m.UploadID)
			}
			return
		}
		if k == "" || seen[k] || isManifestObjectKey(k) {
			return
		}
		seen[k] = true
		named[k] = len(objects)
		o := dataObject{key: k, cleaned: at.InCleanedPrefix(k), own: at.OwnObjectInCleanedPrefix(k), root: at.CompactedRootFile(k),
			by: []string{m.UploadID}}
		for _, alt := range at.Alternates(k) {
			if !isManifestObjectKey(alt) {
				o.alts = append(o.alts, alt)
			}
		}
		if prior, ok := at.PriorObjectKey(k); ok && slices.Contains(o.alts, prior) {
			o.prior = prior
		}
		if twin, ok := manifest.LegacySlashedKey(readPrefix, k); ok {
			o.twin = twin
		}
		objects = append(objects, o)
	}
	for _, m := range manifests {
		at := manifest.NewObjectKeys(m, readPrefix)
		for _, c := range m.Chunks {
			add(m, at, c.S3Key)
		}
		for _, f := range m.Files {
			add(m, at, f.S3Key)
		}
	}
	for _, m := range manifests {
		if len(m.Chunks) > 0 {
			continue
		}
		at := manifest.NewObjectKeys(m, readPrefix)
		for _, f := range m.Files {
			if f.S3Key == "" {
				continue
			}
			k := at.Key(f.S3Key)
			c, nested, ok := manifest.CleanedCopyKey(readPrefix, k)
			if !ok || isManifestObjectKey(c) {
				continue
			}
			// The #2777 review, round 4, finding 1: every upload whose file
			// it copies names it, not only the first read.
			if i, found := named[c]; found {
				if !slices.Contains(objects[i].by, m.UploadID) {
					objects[i].by = append(objects[i].by, m.UploadID)
				}
				continue
			}
			if seen[c] {
				continue
			}
			seen[c] = true
			named[c] = len(objects)
			root, _ := cleanedFilesRootOf(readPrefix, c)
			objects = append(objects, dataObject{key: c, cleaned: true, copyRoot: root, nested: nested,
				by: []string{m.UploadID}})
		}
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].key < objects[j].key })
	return objects
}

// isManifestObjectKey reports whether key is one of an upload's own objects
// (manifest.json.gz, the partial and encrypted variants, a compaction backup):
// a "manifest.*" name directly under uploads/<id>/. Direct-mode files live one
// level down, under uploads/<id>/files/ (#1020).
func isManifestObjectKey(key string) bool {
	parts := strings.Split(key, "/")
	n := len(parts)
	return n >= 3 && parts[n-3] == "uploads" && strings.HasPrefix(parts[n-1], "manifest.")
}

// tagExistingObjects adds the chunk tag to each object that lacks it, keeping
// its other tags, and records the outcome in report. In a dry run it only
// reads.
func tagExistingObjects(ctx context.Context, api objectTaggingAPI, bucket string, objects []dataObject, dryRun bool, report *tagExistingReport) {
	type outcome struct {
		tagged, already bool
		err             error
	}
	// #2770: one judgeTaggedOutside kept is named, and not tagged. The #2777
	// review, round 8, finding 2: a copy no flag tags is named among the
	// copies kept, as storedCopies names one, and fails nothing, as before.
	objects = slices.DeleteFunc(slices.Clone(objects), func(o dataObject) bool {
		if o.kept == nil {
			return false
		}
		// #2864: but one a read failed to judge fails the run, as a kept
		// object does, so it is named among them.
		if o.copyRoot != "" && !o.kept.AllowOutsideTags && !o.kept.Unjudged {
			report.KeptCleanedCopies = append(report.KeptCleanedCopies, o.key)
			return true
		}
		if o.copyRoot == "" {
			report.Objects++
		}
		report.KeptObjects = append(report.KeptObjects, *o.kept)
		if !o.kept.AllowOutsideTags && !o.kept.Unjudged {
			report.KeptOtherUploads++ // #2795; #2864: not one that fails the run
		}
		return true
	})
	// One for every worker, so each root a prior key is in is listed once
	// (#1691), not once per object.
	stored := manifest.NewStoredUploads(api, bucket)
	objects = storedCopies(ctx, api, stored, bucket, objects, report)
	results := make([]outcome, len(objects))
	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < tagExistingWorkers && w < len(objects); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				already, err := tagDataObject(ctx, api, stored, bucket, objects[i], dryRun)
				results[i] = outcome{tagged: err == nil && !already, already: already, err: err}
			}
		}()
	}
	for i := range objects {
		work <- i
	}
	close(work)
	wg.Wait()

	for i, r := range results {
		// #2147 review, L2: a copy is counted apart from the objects the
		// manifests name (storedCopies counted it in CleanedCopies).
		copied := objects[i].copyRoot != ""
		if !copied {
			report.Objects++
		}
		switch {
		case r.err != nil && copied:
			report.CleanedCopiesFailed++
			report.CleanedCopyFailures = append(report.CleanedCopyFailures, fmt.Sprintf("%s: %v", objects[i].key, r.err))
		case r.err != nil:
			report.Failed++
			report.Failures = append(report.Failures, fmt.Sprintf("%s: %v", objects[i].key, r.err))
		case r.already && copied:
			report.CleanedCopiesAlreadyTagged++
		case r.already:
			report.AlreadyTagged++
		case r.tagged && copied:
			report.CleanedCopiesTagged++
		case r.tagged:
			report.Tagged++
		}
	}
}

// storedCopies returns objects with those that are copies of a direct file a
// resume kept under the prefix as path.Join cleaned it (dataObject.copyRoot,
// #2126) left out unless they are stored, and may be tagged: those in no
// upload root that holds an upload's manifest (stored, #2088 review H1) and
// in none below the upload's own there (#2125 review B1′). A copy isn't
// named by any manifest, so one that isn't stored is no failure, and one it
// keeps is named in report.KeptCleanedCopies, not failed: the files it
// copies are tagged. Each copy's root is listed once; one whose listing
// fails is said in report.CleanedCopyErrors, and fails the run unless S3
// denied it: a run that finds no copy never listed there before, and a role
// whose s3:ListBucket has an s3:prefix condition on the prefix as typed may
// not. A copy whose roots can't be checked for a manifest is left in, for
// tagDataObject to fail. report's CleanedCopies is how many it leaves in.
func storedCopies(ctx context.Context, api objectTaggingAPI, stored *manifest.StoredUploads, bucket string,
	objects []dataObject, report *tagExistingReport) []dataObject {
	listed := map[string]map[string]bool{}
	denied := map[string]bool{} // the roots S3 denied listing
	out := make([]dataObject, 0, len(objects))
	for _, o := range objects {
		if o.copyRoot == "" {
			out = append(out, o)
			continue
		}
		keys, ok := listed[o.copyRoot]
		if !ok {
			keys = map[string]bool{}
			pages := s3list.NewListObjectsV2Paginator(api, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(o.copyRoot)})
			for pages.HasMorePages() {
				page, err := pages.NextPage(ctx)
				if err != nil {
					e := fmt.Sprintf("s3://%s/%s: %v", bucket, o.copyRoot, err)
					report.CleanedCopyErrors = append(report.CleanedCopyErrors, e)
					if !isAccessDenied(err) {
						report.copyListFailures = append(report.copyListFailures, e)
					} else {
						denied[o.copyRoot] = true
					}
					keys = nil
					break
				}
				for _, obj := range page.Contents {
					keys[aws.ToString(obj.Key)] = true
				}
			}
			listed[o.copyRoot] = keys
		}
		// The #2777 review, round 9, finding 1: one judgeTaggedOutside found
		// stored, which the flag tags for what S3 denied, is stored, though
		// its root can't be listed.
		found := o.vouched && denied[o.copyRoot] && o.located != nil && o.located.err == nil
		if !keys[o.key] && !found {
			continue
		}
		if o.nested {
			report.KeptCleanedCopies = append(report.KeptCleanedCopies, o.key)
			continue
		}
		if root, err := stored.Holding(ctx, o.key); err == nil && root != "" {
			report.KeptCleanedCopies = append(report.KeptCleanedCopies, o.key)
			continue
		}
		report.CleanedCopies++
		out = append(out, o)
	}
	return out
}

// tagDataObject merges the chunk tag into o's tag set where o is stored: at
// its key or, when it misses there, at the first of its other keys that holds
// it, as restore reads it (#1637, manifest.ReadAtAlternates). The tags are
// read to find it, and written only where they were read. It reports whether
// the object already carried the tag.
//
// An object found at its prior key is tagged there only when no upload is
// stored in that key's root, as delete deletes one: the same upload copied to
// the bucket root stores its objects at exactly those keys, and tagging the
// copy's would put it under this upload's lifecycle rule. stored says which
// roots hold an upload; the workers share it.
//
// #2088 review, H1: so is a direct file stored before #2052 in the prefix as
// path.Join cleaned it (o.cleaned), at its key: that root is in another
// dataset's uploads/ tree, and a manifest can claim another upload's ID.
// One shaped like an upload's own chunk or manifest (o.own, #2088 review R2)
// is never tagged: an upload stored there may have no manifest yet (#1691).
// #2689 review, 3: nor is a file of an upload a prune merged into a
// compacted version (o.root): a manifest planted under the prefix as typed
// can claim that upload's root.
//
// #2770: one judgeTaggedOutside judged is tagged where it found it
// (o.located), which it judged, and not where it may be by now, with the
// tags it has there then; one it kept (o.kept) isn't tagged.
func tagDataObject(ctx context.Context, api objectTaggingAPI, stored *manifest.StoredUploads, bucket string, o dataObject, dryRun bool) (bool, error) {
	if o.kept != nil {
		return false, errors.New(o.kept.Reason)
	}
	if o.root {
		return false, fmt.Errorf("stored by a release before v0.52.0 under the prefix with its // or . or .. collapsed, "+
			"and not tagged at %s: it is a file of an upload a prune before v0.52.0 merged into a version it "+
			"compacted, which a manifest under the prefix as typed can claim, so it may be another dataset's (#2689)", o.key)
	}
	if o.own {
		return false, fmt.Errorf("stored by a release before v0.52.0 under the prefix with its // or . or .. collapsed, "+
			"and not tagged at %s: the object there may be another upload's (its key is shaped like an upload's chunk "+
			"or manifest)", o.key)
	}
	var l locatedObject
	if o.located != nil {
		l = *o.located
	} else {
		l = locateDataObject(ctx, api, bucket, o)
	}
	cur, at, err := l.tags, l.at, l.err
	if err != nil {
		return false, fmt.Errorf("read tags: %w", err)
	}
	// #2777 review, 3: PutObjectTagging replaces the whole set, so the tags
	// of one judgeTaggedOutside located are read again, where it found it,
	// just before they are written, as v0.54.0 read them: every object is
	// judged before any is tagged, and a tag added since was dropped.
	reread := o.located != nil
	if at != o.key && at != o.twin || o.cleaned {
		where := "not at its key, and "
		if at == o.key {
			where = "stored by a release before v0.52.0 under the prefix with its // or . or .. collapsed, and "
		}
		root, err := stored.Holding(ctx, at)
		// The #2777 review, round 9, finding 1: a denial the flag vouched for
		// reads as holding no manifest.
		vouched := o.vouched && isAccessDenied(err)
		if err != nil && !vouched {
			return false, fmt.Errorf("%scan't check whether another upload stores %s: %w", where, at, err)
		}
		if root != "" {
			return false, fmt.Errorf("%snot tagged at %s: the object there may be another upload's (one is stored at %s)", where, at, root)
		}
	}
	if reread {
		if cur, err = api.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(bucket), Key: aws.String(at)}); err != nil {
			return false, fmt.Errorf("read tags at %s, where it was judged: %w", at, err)
		}
	}
	return putChunkTag(ctx, api, bucket, at, cur.TagSet, dryRun)
}

// addChunkTag merges the chunk tag into key's tag set. PutObjectTagging
// replaces the whole set, so the current tags are read first and kept. It
// reports whether the object already carried the tag.
func addChunkTag(ctx context.Context, api objectTaggingAPI, bucket, key string, dryRun bool) (bool, error) {
	cur, err := api.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return false, fmt.Errorf("read tags: %w", err)
	}
	return putChunkTag(ctx, api, bucket, key, cur.TagSet, dryRun)
}

// putChunkTag writes key's tag set, tags as read, with the chunk tag added. It
// reports whether tags already held the tag, and writes nothing then or on a
// dry run.
func putChunkTag(ctx context.Context, api objectTaggingAPI, bucket, key string, tags []s3types.Tag, dryRun bool) (bool, error) {
	set := make([]s3types.Tag, 0, len(tags)+1)
	for _, t := range tags {
		if aws.ToString(t.Key) == lifecycle.ChunkTagKey {
			if aws.ToString(t.Value) == lifecycle.ChunkTagValue {
				return true, nil
			}
			continue // a stale value of our key is replaced
		}
		set = append(set, t)
	}
	if dryRun {
		return false, nil
	}
	set = append(set, s3types.Tag{Key: aws.String(lifecycle.ChunkTagKey), Value: aws.String(lifecycle.ChunkTagValue)})
	if _, err := api.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Tagging: &s3types.Tagging{TagSet: set},
	}); err != nil {
		return false, fmt.Errorf("write tags: %w", err)
	}
	return false, nil
}

// printTagExistingReport writes the report as text or JSON.
func printTagExistingReport(w io.Writer, r *tagExistingReport, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	where := "s3://" + r.Bucket + "/" + r.Prefix
	verb := "tagged"
	if r.DryRun {
		verb = "would tag"
	}
	_, _ = fmt.Fprintf(w, "%s: %d upload(s), %d data object(s) referenced\n", where, r.Uploads, r.Objects)
	_, _ = fmt.Fprintf(w, "  %-16s %d\n", verb+":", r.Tagged)
	_, _ = fmt.Fprintf(w, "  %-16s %d\n", "already tagged:", r.AlreadyTagged)
	_, _ = fmt.Fprintf(w, "  %-16s %d\n", "failed:", r.Failed)
	for _, f := range r.Failures {
		_, _ = fmt.Fprintf(w, "    %s\n", f)
	}
	if n := len(r.KeptObjects); n > 0 {
		// #2770; the #2777 review, round 2.
		_, _ = fmt.Fprintf(w, "  %-16s %d, of the objects above, not tagged: each may not be the naming upload's, and "+
			"%s\n", "kept:", n, plantedVersions)
		for _, k := range r.KeptObjects {
			_, _ = fmt.Fprintf(w, "    %s\n", keptLine(r.Bucket, k))
		}
	}
	if n := len(r.OutsideObjects); n > 0 {
		// #2770.
		_, _ = fmt.Fprintf(w, "  %-16s %d, of the objects above, outside the roots of the uploads that name them, in no "+
			"upload's root or in a root here that holds no manifest, or with another key whose tags S3 denied reading, "+
			"which --allow-outside-objects %s\n", "outside roots:", n, verb)
		for _, k := range r.OutsideObjects {
			_, _ = fmt.Fprintf(w, "    s3://%s/%s\n", r.Bucket, k)
		}
	}
	if r.CleanedCopies > 0 {
		// #2126; #2147 review, L2: counted apart from the files.
		_, _ = fmt.Fprintf(w, "  %-16s %d, of the files, where a direct upload before v0.52.0 stored them under the prefix "+
			"with its // or . or .. collapsed, which a resume kept; a lifecycle rule on the prefix as typed doesn't reach them. "+
			"%s %d, already tagged: %d, failed: %d\n", "cleaned copies:", r.CleanedCopies, verb+":", r.CleanedCopiesTagged,
			r.CleanedCopiesAlreadyTagged, r.CleanedCopiesFailed)
		for _, f := range r.CleanedCopyFailures {
			_, _ = fmt.Fprintf(w, "    %s\n", f)
		}
	}
	if len(r.UnreadableUploads) > 0 {
		_, _ = fmt.Fprintf(w, "  unreadable manifests: %d (their objects were not tagged)\n", len(r.UnreadableUploads))
		for _, u := range r.UnreadableUploads {
			_, _ = fmt.Fprintf(w, "    %s\n", u)
		}
	}
	if n := len(r.KeptCleanedCopies); n > 0 {
		_, _ = fmt.Fprintf(w, "  kept copies:     %d, not tagged: each is in an upload root that holds an upload's manifest, or in "+
			"one below its upload's own, so it may be another upload's\n", n)
		for _, k := range r.KeptCleanedCopies {
			_, _ = fmt.Fprintf(w, "    s3://%s/%s\n", r.Bucket, k)
		}
	}
	if n := len(r.CleanedCopyErrors); n > 0 {
		_, _ = fmt.Fprintf(w, "  unlisted copies: %d root(s) couldn't be listed, so the copies there were not tagged; where S3 "+
			"denied it, allow s3:ListBucket on that prefix to tag them\n", n)
		for _, e := range r.CleanedCopyErrors {
			_, _ = fmt.Fprintf(w, "    %s\n", e)
		}
	}
	if r.DryRun {
		_, _ = fmt.Fprintln(w, "Dry run: no tags were changed.")
	}
	return nil
}

// tagExistingError is the run's failure, or nil when every manifest was read
// and every referenced object carries the tag (or would, in a dry run).
func tagExistingError(r *tagExistingReport, unreadable []unreadableManifest) error {
	var parts []string
	if r.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d data object(s) could not be tagged", r.Failed, r.Objects))
	}
	if r.CleanedCopiesFailed > 0 { // #2147 review, L2: counted apart, and failing as before
		parts = append(parts, fmt.Sprintf("%d of %d copies of the uploads' files under the prefix with its // or . or .. "+
			"collapsed could not be tagged", r.CleanedCopiesFailed, r.CleanedCopies))
	}
	// #2770; the #2777 review, round 2. Round 8: only where the flag
	// changes what is done.
	if slices.ContainsFunc(r.KeptObjects, keptFails) {
		parts = append(parts, keptSummary(r.Bucket, r.Prefix, r.KeptObjects))
	}
	if len(unreadable) > 0 {
		parts = append(parts, fmt.Sprintf("%d manifest(s) could not be read, so their objects were not tagged: %s",
			len(unreadable), unreadableSummaryFor(termsafe.Stderr(), unreadable))) // #3071
	}
	// #2126: a root S3 denied is said, and fails nothing. #2147 review: nor
	// is it counted among those that couldn't be listed.
	if n := len(r.copyListFailures); n > 0 {
		parts = append(parts, fmt.Sprintf("%d root(s) under the prefix with its // or . or .. collapsed could not be listed, "+
			"so the copies there of the uploads' files were not tagged: %s", n, strings.Join(r.copyListFailures, "; ")))
	}
	if len(parts) == 0 {
		return nil
	}
	return fmt.Errorf("tag-existing: %s", strings.Join(parts, "; "))
}

func init() {
	// This command will be added to root in root.go
}
