package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	pricingpkg "github.com/scttfrdmn/cargoship/pkg/aws/pricing"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// NewDashboardCmd creates the TUI dashboard command.
func NewDashboardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dashboard [s3://bucket[/prefix]]",
		Short: "Launch the CargoShip TUI dashboard",
		Long: `Launch the CargoShip terminal dashboard — a read-only view over your real
data. It fabricates nothing; when a source has no data it says so.

Views (local, always available):
- 🏠 Overview: this month's recorded spend, budget used, in-progress uploads
- 💰 Costs:    recorded spend this month by storage class, plus budget status
- 📦 Uploads:  in-progress / resumable uploads and their progress

Passing an S3 target adds three bucket-backed views:
- 🗂️  Inventory: completed uploads, read from the manifests under the prefix
- 🔎 Analyze:   an on-demand bucket cost/savings scan (press 'a'; not automatic)
- 🚢 Fleet:     ghostship writers reporting under the prefix (heartbeat, #615)

Local data comes from the cost ledger (see 'cargoship cost') and upload state
(see 'cargoship resume'). To browse and restore archived data, use
'cargoship browse'.

The cost views read the budget store the budget gates enforce from, with the
credentials and region the budget gates use. --profile and --region apply to
the S3 target's views only, so they need an S3 target.

Navigation:
  Tab / ← →   Switch view      1-6   Jump to a view
  ↑ ↓         Move in a table   a     Analyze (with an S3 target)
  R           Refresh now       Q / Ctrl+C   Quit`,
		Example: `  cargoship dashboard
  cargoship dashboard --view costs
  cargoship dashboard s3://my-bucket/backups   # adds Inventory + Analyze + Fleet`,
		Args:    cobra.MaximumNArgs(1),
		PreRunE: dashboardPreRunE,
		RunE:    runDashboard,
	}

	cmd.Flags().String("view", "overview", "Initial view (overview, costs, uploads, inventory, analyze, fleet)")
	cmd.Flags().Duration("refresh", 0, "Data refresh interval (e.g. 5s, 1m; default 5s)")
	// #1533: the cost views use the budget gates' credentials and region.
	cmd.Flags().String("region", "", "AWS region of the S3 target's views (Inventory, Analyze, Fleet); "+
		"default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region")
	cmd.Flags().String("profile", "", "AWS profile for the S3 target's views (Inventory, Analyze, Fleet)"+awsProfileNote)

	return cmd
}

// dashboardView returns the view a --view value names.
func dashboardView(v string) (tui.DashboardType, error) {
	switch v {
	case "overview":
		return tui.DashboardOverview, nil
	case "costs", "cost":
		return tui.DashboardCosts, nil
	case "uploads", "upload":
		return tui.DashboardUploads, nil
	case "inventory":
		return tui.DashboardInventory, nil
	case "analyze":
		return tui.DashboardAnalyze, nil
	case "fleet":
		return tui.DashboardFleet, nil
	}
	return tui.DashboardOverview, fmt.Errorf("%w: --view %q: must be overview, costs, uploads, inventory, analyze or fleet", ErrUsage, v)
}

// dashboardPreRunE checks the flags before the TUI takes the terminal (#1464):
// an unknown --view opened the overview, and a negative --refresh ran at 5s.
// #1533: --profile and --region apply to the S3 target's views. Without a
// target they did nothing: the cost views read the budget store with the
// budget gates' credentials and region.
func dashboardPreRunE(cmd *cobra.Command, args []string) error {
	v, _ := cmd.Flags().GetString("view")
	if _, err := dashboardView(v); err != nil {
		return err
	}
	if refresh, _ := cmd.Flags().GetDuration("refresh"); refresh < 0 {
		return fmt.Errorf("%w: --refresh must be 0 (the default, 5s) or more, got %s", ErrUsage, refresh)
	}
	if len(args) > 0 {
		return nil
	}
	var set []string
	for _, f := range []string{"profile", "region"} {
		if cmd.Flags().Changed(f) {
			set = append(set, "--"+f)
		}
	}
	if len(set) == 0 {
		return nil
	}
	flags, verb := strings.Join(set, " and "), "apply"
	if len(set) == 1 { // #1632
		verb = "applies"
	}
	return fmt.Errorf("%w: %s %s only to an S3 target's views (Inventory, Analyze, Fleet), and no S3 target was given; "+
		"the cost views use the credentials and region the budget gates use. Pass s3://bucket[/prefix], or drop %s",
		ErrUsage, flags, verb, flags)
}

// runDashboard starts the TUI dashboard.
func runDashboard(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	logger := slog.Default()

	viewFlag, _ := cmd.Flags().GetString("view")
	initial, err := dashboardView(viewFlag)
	if err != nil {
		return err
	}
	refresh, _ := cmd.Flags().GetDuration("refresh")

	// Build the cost manager for the real cost/budget views. If it can't be built
	// (e.g. no AWS config), the dashboard still runs and shows the Uploads view;
	// the cost views report the manager as unavailable rather than faking data.
	var costProvider tui.CostProvider
	if awsCfg, cargoConfig, err := loadAWSConfigForCost(ctx, ""); err != nil {
		logger.Warn("cost views unavailable: could not load AWS config", "error", err)
	} else if mgr, err := newSpendManager(ctx, cargoConfig, awsCfg, logger); err != nil { // #1347: the gates' store
		logger.Warn("cost views unavailable: could not create cost manager", "error", err)
	} else {
		costProvider = mgr
	}

	// #449/#615: an optional S3 target adds the Inventory + Analyze + Fleet views.
	var inv tui.InventoryProvider
	var an tui.AnalyzeProvider
	var fleetProvider tui.FleetProvider
	var target string
	if len(args) == 1 {
		i, a, f, t, err := s3Providers(ctx, cmd, args[0])
		if err != nil {
			return err
		}
		inv, an, fleetProvider, target = i, a, f, t
	}

	if err := tui.NewDashboard(ctx, costProvider, inv, an, fleetProvider, target, initial, refresh, logger).Run(); err != nil {
		return fmt.Errorf("dashboard failed: %w", err)
	}
	return nil
}

// s3Providers builds the Inventory + Analyze + Fleet providers for an S3 target,
// resolving region + credentials the same way 'cargoship analyze' does.
func s3Providers(ctx context.Context, cmd *cobra.Command, url string) (tui.InventoryProvider, tui.AnalyzeProvider, tui.FleetProvider, string, error) {
	bucket, prefix, err := s3pkg.ParseS3URL(url)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("invalid S3 target %q: %w", url, err)
	}
	profile, _ := cmd.Flags().GetString("profile")
	region, _ := cmd.Flags().GetString("region")

	// #986: --region, else AWS_REGION / the profile, else the bucket's. The
	// analyzer prices by region, so settle it on the bucket's real one.
	awsCfg, err := loadAWSConfigForProfile(ctx, profile, region, bucket)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("failed to load AWS config: %w", err)
	}
	client := newS3Client(awsCfg)
	region = settleBucketRegion(ctx, client, bucket)

	// #1397: the analysis prices as `cargoship analyze` does: live first, net of
	// the config file's contract pricing. Read both before the TUI takes the
	// screen.
	an := dashAnalyzer{client: client, bucket: bucket, prefix: prefix, region: region,
		pricing: livePricing(ctx, profile), contract: userContract(), showListNet: contractConfigured()}

	target := fmt.Sprintf("s3://%s/%s", bucket, prefix)
	return dashInventory{client: client, bucket: bucket, prefix: prefix},
		an,
		dashFleet{client: client, bucket: bucket, prefix: prefix},
		target, nil
}

// dashFleet adapts fleet.ListWriterStatuses to tui.FleetProvider (#615).
type dashFleet struct {
	client         *s3.Client
	bucket, prefix string
}

func (d dashFleet) ListWriters(ctx context.Context) ([]tui.WriterSummary, error) {
	statuses, silent, unreadable, err := listWriterStatuses(ctx, d.client, d.bucket, d.prefix)
	if err != nil {
		return nil, err
	}
	out := make([]tui.WriterSummary, 0, len(statuses))
	now := time.Now()
	for _, st := range statuses {
		out = append(out, tui.WriterSummary{
			WriterID: st.WriterID,
			Hostname: printable(st.Hostname), // #1613 review: the writer wrote these
			// #2207: as fleet status shows it, against fleet monitor's default
			// threshold: a stale writer isn't healthy, whatever its heartbeat says.
			Healthy:          st.HealthyAt(now, fleet.DefaultStaleThreshold),
			Sources:          len(st.Sources),
			CargoshipVersion: printable(st.CargoshipVersion),
			ConfigVersion:    st.ConfigVersion,
			LastError:        dashLastError(st, now),
			UpdatedAt:        st.CheckedInAt(), // #1418: not later than S3 stored it
		})
	}
	// #1342: so is a writer with data but no usable heartbeat.
	for _, s := range silent {
		out = append(out, tui.WriterSummary{WriterID: s.WriterID, LastError: silentWriterDetail(s, now)})
	}
	// #1212: a writer whose heartbeat can't be read is shown, unhealthy.
	if unreadable != nil {
		for id, rerr := range unreadable.Writers {
			out = append(out, unreadableWriterSummary(id, rerr))
		}
	}
	// #3166 review round 8: by writer ID, so the rows, and the refusals
	// under them, keep their order from one refresh to the next; those of
	// unreadable came in a map's order.
	slices.SortStableFunc(out, func(a, b tui.WriterSummary) int { return strings.Compare(a.WriterID, b.WriterID) })
	return out, nil
}

// unreadableWriterSummary is the dashboard's row of writer id, whose
// heartbeat couldn't be read, rerr. #3166 review round 7: one the format
// floor refused was read, and is refused for what wrote it, so its Status
// says so, with the way on, in the width of the column, and the refusal,
// which names the heartbeat and the floor, is shown under the table
// (tui.WriterSummary.Refusal). The cell cut "heartbeat unreadable: " and
// the refusal to the column's width, which left out the floor and the way
// on.
func unreadableWriterSummary(id string, rerr error) tui.WriterSummary {
	switch {
	case errors.Is(rerr, floor.ErrNewer):
		return tui.WriterSummary{WriterID: id, LastError: "floor: upgrade cargoship", Refusal: rerr}
	case errors.Is(rerr, floor.ErrBelow):
		return tui.WriterSummary{WriterID: id, LastError: "floor: upgrade its agent", Refusal: rerr}
	}
	return tui.WriterSummary{WriterID: id, LastError: "heartbeat unreadable: " + rerr.Error()}
}

// dashLastError is the dashboard's last error for a writer whose heartbeat
// was read: fleet status's LAST ERROR (#1418, #1613), after how long the
// writer has gone without checking in when it is stale (#2207), which the
// dashboard's HEALTHY column doesn't say.
func dashLastError(st fleet.WriterStatus, now time.Time) string {
	last := writerLastError(st)
	if !st.Stale(now, fleet.DefaultStaleThreshold) {
		return last
	}
	stale := "stale: no check-in for " + humanizeAge(st.Age(now))
	if last == "" {
		return stale
	}
	return stale + "; " + last
}

// dashInventory adapts manifest.ListAllManifests to tui.InventoryProvider.
type dashInventory struct {
	client         *s3.Client
	bucket, prefix string
}

func (d dashInventory) ListManifests(ctx context.Context) ([]tui.ManifestSummary, error) {
	ms, err := manifest.ListAllManifests(ctx, d.client, d.bucket, d.prefix)
	if err != nil {
		return nil, err
	}
	// #603: surface dataset-versioning identity. DatasetIDOf resolves the chain
	// root for legacy manifests via an in-memory fetcher over the listed set (no
	// extra network calls); a post-#521 manifest returns its recorded DatasetID
	// directly.
	fetch := inMemoryFetch(ms)
	out := make([]tui.ManifestSummary, 0, len(ms))
	for _, m := range ms {
		datasetID, derr := manifest.DatasetIDOf(ctx, m, fetch)
		if derr != nil {
			datasetID = m.UploadID
		}
		out = append(out, tui.ManifestSummary{
			UploadID:    m.UploadID,
			Source:      m.SourcePath,
			Destination: fmt.Sprintf("s3://%s/%s", m.Bucket, m.Prefix),
			Files:       m.TotalFiles,
			Bytes:       m.TotalBytes,
			Created:     m.CreatedAt,
			Completed:   !m.CompletedAt.IsZero(),
			DatasetID:   datasetID,
			Version:     m.VersionOrdinal,
		})
	}
	return out, nil
}

// dashAnalyzer adapts costs.S3Analyzer to tui.AnalyzeProvider.
type dashAnalyzer struct {
	client                 *s3.Client
	bucket, prefix, region string

	// pricing is the AWS Price List, contract the config file's contract
	// pricing and showListNet whether it sets any (#1397).
	pricing     *pricingpkg.Service
	contract    *pricingpkg.Contract
	showListNet bool
}

func (d dashAnalyzer) Analyze(ctx context.Context) (*tui.AnalyzeResult, error) {
	scanner := s3pkg.NewBucketScanner(d.client, &s3pkg.BucketScanConfig{
		Bucket: d.bucket, Prefix: d.prefix, Concurrency: 1,
	})
	// #1397: priced as `cargoship analyze` prices, but a price from the table
	// is noted in the view: stderr would garble the full-screen TUI (#1395).
	var notes priceNotes
	calc := costs.NewCalculatorWithPricing(d.region, d.pricing).WithContract(d.contract).WarnFallbacks(notes.add)
	analyzer := costs.NewS3Analyzer(calc, scanner, d.region)
	res, err := analyzer.Analyze(ctx)
	if err != nil {
		return nil, err
	}
	out := &tui.AnalyzeResult{
		DiscountsApplied: res.DiscountsApplied,
		Prices:           analysisPrices(res),
		PriceNotes:       notes.lines(),
	}
	if res.BucketStats != nil {
		out.Objects = res.BucketStats.ObjectCount
		out.Bytes = res.BucketStats.TotalSize
	}
	if res.CurrentCosts != nil {
		out.CurrentMonthly = res.CurrentCosts.TotalMonthlyCost
		out.CurrentMonthlyListNet = listNetOr(res.CurrentCosts.TotalMonthlyCostListNet, res.CurrentCosts.TotalMonthlyCost)
		out.CurrentAtLeast = res.CurrentCosts.PerObjectAtLeast // #2469
	}
	if res.ProjectedCosts != nil {
		out.ProjectedMonthly = res.ProjectedCosts.TotalMonthlyCost
		out.ProjectedMonthlyListNet = listNetOr(res.ProjectedCosts.TotalMonthlyCostListNet, res.ProjectedCosts.TotalMonthlyCost)
		out.ProjectedAtMost = res.ProjectedCosts.PerObjectAtMost
	}
	if res.Savings != nil {
		out.Savings = res.Savings.MonthlySavings
	}
	out.ShowListNet = newListNetView(d.showListNet, 2, out.CurrentMonthlyListNet, out.ProjectedMonthlyListNet).always
	return out, nil
}

// maxPriceNotes bounds the price notes the dashboard shows.
const maxPriceNotes = 4

// priceNotes collects, for the dashboard, each price an analysis took from the
// built-in table and why: once per price and reason, as the stderr warning
// would say it, without the error's detail.
type priceNotes struct {
	mu   sync.Mutex
	seen []string
}

// add notes f.
func (n *priceNotes) add(f pricingfallback.Fallback) {
	f.Err = nil
	line := f.Describe() + " (CargoShip's built-in table)"
	n.mu.Lock()
	defer n.mu.Unlock()
	if !slices.Contains(n.seen, line) {
		n.seen = append(n.seen, line)
	}
}

// lines returns the notes, at most maxPriceNotes and a count of the rest.
func (n *priceNotes) lines() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.seen) <= maxPriceNotes {
		return slices.Clone(n.seen)
	}
	return append(slices.Clone(n.seen[:maxPriceNotes]), fmt.Sprintf("and %d more from the table", len(n.seen)-maxPriceNotes))
}
