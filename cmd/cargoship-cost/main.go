// Package main provides a CLI tool for CargoShip cost management
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"gopkg.in/yaml.v3"
)

var (
	configFile = flag.String("config", "", "Path to CargoShip configuration file")
	command    = flag.String("command", "", "Command to execute: estimate, report, budget, pricing, validate")
	operation  = flag.String("operation", "upload", "Operation type for estimate (upload, download)")
	size       = flag.String("size", "", "Size for estimate (e.g., 1GB, 500MB, 2TB)")
	objects    = flag.Int64("objects", 0, "Data objects the estimated upload stores: one per file for a direct upload, one per chunk otherwise (0: assume one per 100 MiB)")
	// #2400: both defaulted to a value, which always won over the --config
	// file (and, for the region, over AWS_REGION and the profile).
	storageClassFlag = flag.String("storage-class", "", "Storage class (STANDARD, STANDARD_IA, GLACIER, etc.; default: the --config file's s3.storage_class, else STANDARD)")
	regionFlag       = flag.String("region", "", "AWS region (default: the --config file's region, else AWS_REGION / AWS_DEFAULT_REGION / the profile's, else us-east-1)")
	period           = flag.String("period", "month", "Report period (today, week, month, last_month)")
	format           = flag.String("format", "json", "Output format (json, csv, table)")
	output           = flag.String("output", "", "Output file path (default: stdout)")
	verbose          = flag.Bool("verbose", false, "Enable verbose logging")
	awsProfile       = flag.String("aws-profile", "", "AWS profile to use")
)

func main() {
	flag.Parse()

	// Setup logging
	logLevel := slog.LevelInfo
	if *verbose {
		logLevel = slog.LevelDebug
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: logLevel,
	}))

	if *command == "" {
		fmt.Fprintf(os.Stderr, "Error: command is required\n")
		flag.Usage()
		os.Exit(1)
	}

	ctx := context.Background()

	// Load the configuration and the AWS configuration, the region resolved
	// (#2400)
	run, code, err := setupRun(ctx, os.Stderr)
	if err != nil {
		msg := "Failed to load configuration"
		if code == exitAWS {
			msg = "Failed to load AWS configuration"
		}
		logger.Error(msg, "error", err)
		os.Exit(code)
	}

	// Create cost manager
	costManager, err := cost.NewManager(&run.config.CostControl, run.aws, logger)
	if err != nil {
		logger.Error("Failed to create cost manager", "error", err)
		os.Exit(1)
	}

	// Execute command
	switch *command {
	case "estimate":
		err = handleEstimate(ctx, costManager, run.region, run.storageClass, logger)
	case "report":
		err = handleReport(ctx, costManager, logger)
	case "budget":
		err = handleBudget(costManager, logger)
	case "pricing":
		err = handlePricing(ctx, costManager, run.region, logger)
	case "validate":
		err = handleValidate(costManager, logger)
	default:
		fmt.Fprintf(os.Stderr, "Error: unknown command: %s\n", *command)
		flag.Usage()
		os.Exit(1)
	}

	if err != nil {
		logger.Error("Command failed", "command", *command, "error", err)
		os.Exit(1)
	}
}

// handleEstimate writes the estimate of -size of storageClass in region,
// both as setupRun resolves them (#2400).
func handleEstimate(ctx context.Context, costManager *cost.Manager, region, storageClass string, logger *slog.Logger) error {
	if *size == "" {
		return fmt.Errorf("size is required for estimate command")
	}

	// Parse size
	sizeBytes, err := parseSize(*size)
	if err != nil {
		return fmt.Errorf("invalid size format: %w", err)
	}
	sizeGB := float64(sizeBytes) / (1024 * 1024 * 1024)

	// Parse storage class
	storageClassEnum, err := parseStorageClass(storageClass)
	if err != nil {
		return fmt.Errorf("invalid storage class: %w", err)
	}

	// Get cost estimate, priced on the objects stored (#1528)
	if *objects < 0 {
		return fmt.Errorf("invalid -objects %d: give a count of 0 or more", *objects)
	}
	estimate, err := costManager.EstimateOperationCost(ctx, *operation, sizeGB, *objects, storageClassEnum, region)
	if err != nil {
		return fmt.Errorf("failed to estimate cost: %w", err)
	}

	// Format output
	switch *format {
	case "json":
		return outputJSON(estimate)
	case "table":
		return outputEstimateTable(estimate, sizeGB, storageClassEnum)
	default:
		return fmt.Errorf("unsupported format for estimate: %s", *format)
	}
}

func handleReport(ctx context.Context, costManager *cost.Manager, logger *slog.Logger) error {
	// Generate report
	summary, err := costManager.GenerateCostReport(ctx, *period)
	if err != nil {
		return fmt.Errorf("failed to generate cost report: %w", err)
	}

	// Output or export report
	if *output != "" {
		return costManager.ExportCostReport(ctx, summary, *format, *output)
	}

	// Format output to stdout
	switch *format {
	case "json":
		return outputJSON(summary)
	case "table":
		return outputReportTable(summary)
	default:
		return fmt.Errorf("unsupported format for report: %s", *format)
	}
}

func handleBudget(costManager *cost.Manager, logger *slog.Logger) error {
	status := costManager.GetBudgetStatus()

	switch *format {
	case "json":
		return outputJSON(status)
	case "table":
		return outputBudgetTable(status)
	default:
		return fmt.Errorf("unsupported format for budget: %s", *format)
	}
}

// handlePricing writes the current prices in region, as setupRun resolves
// it (#2400).
func handlePricing(ctx context.Context, costManager *cost.Manager, region string, logger *slog.Logger) error {
	pricing, err := costManager.GetCurrentPricing(ctx, region)
	if err != nil {
		return fmt.Errorf("failed to get current pricing: %w", err)
	}

	switch *format {
	case "json":
		return outputJSON(pricing)
	case "table":
		return outputPricingTable(pricing)
	default:
		return fmt.Errorf("unsupported format for pricing: %s", *format)
	}
}

func handleValidate(costManager *cost.Manager, logger *slog.Logger) error {
	err := costManager.ValidateConfig()
	if err != nil {
		fmt.Printf("Configuration validation failed: %v\n", err)
		return err
	}

	fmt.Println("Configuration validation passed ✓")
	return nil
}

// Helper functions

// loadConfig is the --config file filename, over DefaultAWSConfig: a key the
// file leaves out keeps its default, as with no --config (#2395).
func loadConfig(filename string) (*cargoconfig.AWSConfig, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	// Strict: a key AWSConfig doesn't have is an error, so the old discount
	// keys (global_discount, service_discounts, custom_pricing, the Reserved
	// Instance, Savings Plans and enterprise discounts) are refused rather
	// than ignored (#1391).
	//
	// Decoded over the defaults, not into a zero AWSConfig: a file that
	// didn't set use_aws_pricing_api priced every estimate offline, one
	// without require_approval_over asked approval for any cost over $0, and
	// one without currency left it empty, all with no word (#2395). A key
	// the file sets, to false or 0 too, still replaces its default.
	config := cargoconfig.DefaultAWSConfig()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(config); err != nil {
		return nil, fmt.Errorf("parse %s: %w", filename, err)
	}
	if err := config.CostControl.Pricing.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", filename, err)
	}
	// #1493: accepted and never read; refused rather than ignored.
	if config.S3.UseTransferAcceleration {
		return nil, fmt.Errorf("%s: %w", filename, cargoconfig.ErrTransferAccelerationUnsupported)
	}

	return config, nil
}

// parseSize is sizeStr in bytes, as the cargoship CLI's parseSize takes it:
// a size of zero or less, NaN, Inf, under one byte or over what an int64
// holds is refused (#2881).
func parseSize(sizeStr string) (int64, error) {
	given := strings.TrimSpace(sizeStr)
	sizeStr = strings.ToUpper(given)

	var multiplier int64 = 1
	var numStr string

	if strings.HasSuffix(sizeStr, "TB") {
		multiplier = 1024 * 1024 * 1024 * 1024
		numStr = strings.TrimSuffix(sizeStr, "TB")
	} else if strings.HasSuffix(sizeStr, "GB") {
		multiplier = 1024 * 1024 * 1024
		if strings.HasPrefix(sizeStr, "0") {
			if len(sizeStr) > 8 {
				multiplier++
			}
		}
		numStr = strings.TrimSuffix(sizeStr, "GB")
	} else if strings.HasSuffix(sizeStr, "MB") {
		multiplier = 1024 * 1024
		numStr = strings.TrimSuffix(sizeStr, "MB")
	} else if strings.HasSuffix(sizeStr, "KB") {
		multiplier = 1024
		numStr = strings.TrimSuffix(sizeStr, "KB")
	} else if strings.HasSuffix(sizeStr, "B") {
		multiplier = 1
		numStr = strings.TrimSuffix(sizeStr, "B")
	} else {
		numStr = sizeStr
	}

	num, err := strconv.ParseFloat(numStr, 64)
	if err != nil {
		return 0, err
	}

	// int64OverflowBytes is 2^63, the first float64 an int64 doesn't hold.
	const int64OverflowBytes = float64(1 << 63)
	switch bytes := num * float64(multiplier); {
	case math.IsNaN(num) || math.IsInf(num, 0):
		return 0, fmt.Errorf("%q is not a finite number; give a size such as 100GB", given)
	case num <= 0:
		return 0, fmt.Errorf("%q is zero or less; give a size above zero, such as 100GB", given)
	case bytes < 1:
		return 0, fmt.Errorf("%q is less than one byte", given)
	case bytes >= int64OverflowBytes:
		return 0, fmt.Errorf("%q is more than %d bytes, the largest size", given, int64(math.MaxInt64))
	default:
		return int64(bytes), nil
	}
}

func parseStorageClass(class string) (cargoconfig.StorageClass, error) {
	switch strings.ToUpper(class) {
	case "STANDARD":
		return cargoconfig.StorageClassStandard, nil
	case "STANDARD_IA":
		return cargoconfig.StorageClassStandardIA, nil
	case "ONEZONE_IA":
		return cargoconfig.StorageClassOneZoneIA, nil
	case "INTELLIGENT_TIERING":
		return cargoconfig.StorageClassIntelligentTiering, nil
	case "GLACIER":
		return cargoconfig.StorageClassGlacier, nil
	case "DEEP_ARCHIVE":
		return cargoconfig.StorageClassDeepArchive, nil
	default:
		return "", fmt.Errorf("unknown storage class: %s", class)
	}
}

func outputJSON(v interface{}) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(v)
}

func outputEstimateTable(estimate *cost.CostEstimate, sizeGB float64, storageClass cargoconfig.StorageClass) error {
	fmt.Printf("Cost Estimate\n")
	fmt.Printf("=============\n")
	fmt.Printf("Size:            %.2f GB\n", sizeGB)
	if estimate.ObjectsAssumed {
		fmt.Printf("Objects:         %d (assumed: one per 100 MiB; give -objects)\n", estimate.Objects)
	} else {
		fmt.Printf("Objects:         %d\n", estimate.Objects)
	}
	fmt.Printf("Storage Class:   %s\n", storageClass)
	fmt.Printf("Currency:        %s\n", estimate.Currency)
	fmt.Printf("\n")
	fmt.Printf("Cost Breakdown:\n")
	fmt.Printf("  Storage Cost:      $%.4f\n", estimate.StorageCost)
	fmt.Printf("  Request Cost:      $%.4f\n", estimate.RequestCost)
	fmt.Printf("  Data Transfer:     $%.4f\n", estimate.DataTransferCost)
	fmt.Printf("  ---------------\n")
	fmt.Printf("  Total Cost:        $%.4f\n", estimate.TotalCost)
	fmt.Printf("\n")
	// #1391: the total at list prices and net of cost_control.pricing.
	fmt.Printf("Contract Pricing:\n")
	fmt.Printf("  List Cost:         $%.4f\n", estimate.Discounts.OriginalCost)
	fmt.Printf("  Savings:           $%.4f\n", estimate.Discounts.TotalDiscount)
	fmt.Printf("  Net Cost:          $%.4f\n", estimate.Discounts.DiscountedCost)
	if len(estimate.DiscountsApplied) > 0 {
		fmt.Printf("  Discounts applied: %s\n", strings.Join(estimate.DiscountsApplied, ", "))
	}
	return nil
}

func outputReportTable(summary *cost.CostSummary) error {
	fmt.Printf("Cost Report - %s\n", summary.Period)
	fmt.Printf("==================\n")
	fmt.Printf("Total Cost:      $%.2f %s\n", summary.TotalCost, summary.Currency)
	fmt.Printf("Total Savings:   $%.2f %s\n", summary.TotalSavings, summary.Currency)
	fmt.Printf("\n")

	fmt.Printf("By Service:\n")
	for service, cost := range summary.ByService {
		fmt.Printf("  %-15s $%.2f\n", service, cost)
	}
	fmt.Printf("\n")

	fmt.Printf("By Region:\n")
	for region, cost := range summary.ByRegion {
		fmt.Printf("  %-15s $%.2f\n", region, cost)
	}
	fmt.Printf("\n")

	fmt.Printf("Trends:\n")
	fmt.Printf("  Daily Average:     $%.2f\n", summary.Trends.DailyAverage)
	fmt.Printf("  Weekly Average:    $%.2f\n", summary.Trends.WeeklyAverage)
	fmt.Printf("  Monthly Projection: $%.2f\n", summary.Trends.MonthlyProjection)
	fmt.Printf("  Cost per GB:       $%.4f\n", summary.Trends.CostPerGB)

	if len(summary.Recommendations) > 0 {
		fmt.Printf("\nRecommendations:\n")
		for _, rec := range summary.Recommendations {
			fmt.Printf("  [%s] %s\n", strings.ToUpper(rec.Priority), rec.Description)
			fmt.Printf("      Potential Saving: $%.2f\n", rec.PotentialSaving)
		}
	}

	return nil
}

func outputBudgetTable(status map[string]interface{}) error {
	fmt.Printf("Budget Status\n")
	fmt.Printf("=============\n")
	fmt.Printf("Max Budget:      $%.2f\n", status["max_budget"])
	fmt.Printf("Current Spend:   $%.2f\n", status["current_spend"])
	fmt.Printf("Remaining:       $%.2f\n", status["budget_remaining"])
	fmt.Printf("Usage:           %.1f%%\n", status["budget_used"].(float64)*100)
	fmt.Printf("Alert Threshold: %.1f%%\n", status["alert_threshold"].(float64)*100)

	if status["over_budget"].(bool) {
		fmt.Printf("\n⚠️  OVER BUDGET!\n")
	} else if status["alert_triggered"].(bool) {
		fmt.Printf("\n⚠️  Budget alert threshold exceeded!\n")
	} else {
		fmt.Printf("\n✅ Within budget\n")
	}

	return nil
}

func outputPricingTable(pricing map[string]interface{}) error {
	fmt.Printf("Current AWS Pricing - %s\n", pricing["region"])
	fmt.Printf("========================\n")
	fmt.Printf("Currency: %s\n", pricing["currency"])
	fmt.Printf("Source: %s\n", pricing["source"])
	fmt.Printf("Last Updated: %s\n", pricing["last_updated"])
	fmt.Printf("\n")

	if storage, ok := pricing["storage_per_gb_month"].(map[string]float64); ok {
		fmt.Printf("Storage Pricing (per GB per month):\n")
		for class, price := range storage {
			fmt.Printf("  %-20s $%.6f\n", class, price)
		}
		fmt.Printf("\n")
	}

	if requests, ok := pricing["requests"].(map[string]float64); ok {
		fmt.Printf("Request Pricing:\n")
		for reqType, price := range requests {
			fmt.Printf("  %-20s $%.6f\n", reqType, price)
		}
	}

	return nil
}
