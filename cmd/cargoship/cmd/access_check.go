package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/aws/access"
	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// NewAccessCheckCmd creates the 'access-check' command: a read-only report on
// the access-control posture of a target bucket (Issue #529).
func NewAccessCheckCmd() *cobra.Command {
	var (
		bucket   string
		prefix   string
		region   string
		profile  string
		kmsKeyID string
		format   string
	)

	cmd := &cobra.Command{
		Use:   "access-check [s3://bucket/prefix ...]",
		Args:  cobra.ArbitraryArgs, // #1646: each URL is checked
		Short: "Report the access-control posture of a target bucket",
		Long: `Report whether the bucket CargoShip writes to (or reads from) is exposed:
public access, wildcard-principal grants in the bucket policy or ACL, object
ownership, and the scoping of the default SSE-KMS key policy.

This is a read-only posture report — it makes no changes and always exits 0 when
it can reach the bucket (findings are informational). A bucket that doesn't
exist, credentials S3 refuses, or an S3 that answers none of the checks, is a
bucket it can't reach: it writes no report for it and exits 1. It is
deliberately scoped to user/group access controls, not a general security audit.

Each check degrades gracefully: if the calling principal lacks permission for a
check, that check reports "unknown" with the IAM action it needs, and the rest
of the report still runs. Checks are bucket-level (a prefix is recorded for
context but S3 policy/ACL/BPA/ownership apply to the whole bucket).

Give several URLs and access-check reports on each in turn, once each: a URL
given twice is checked once, with a warning. With --format json and several
URLs, even one URL twice, it writes one JSON array of the reports, in the order
given; a bucket it can't reach has no report there, and its error is logged on
stderr. With one URL it writes the one JSON object. Every URL is parsed before
any bucket is checked. --bucket, --prefix and --kms-key-id apply to each URL: a
--prefix gives a URL with no prefix its own, and a flag that disagrees with a
URL is a usage error.

Examples:
  # Report on a bucket/prefix
  cargoship access-check s3://my-bucket/archives

  # Using flags, with a specific profile and region
  cargoship access-check --bucket my-bucket --region us-west-2 --profile prod

  # Machine-readable output
  cargoship access-check s3://my-bucket/archives --format json

  # Inspect a specific KMS key's policy instead of the bucket default
  cargoship access-check s3://my-bucket/archives --kms-key-id alias/cargoship

  # Two buckets, each reported on
  cargoship access-check s3://my-bucket/archives s3://my-other-bucket

Exit Codes:
  0 - Report produced (regardless of findings), for each URL given
  1 - Could not reach the bucket, or any bucket given (missing/invalid credentials, no such bucket)
  2 - Usage error
`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			// #1646: every URL is checked, not just the first, and all are
			// parsed before any is checked.
			targets, err := resolveBucketTargets(args, bucket, prefix)
			if err != nil {
				return err
			}
			// #1792: the JSON shape follows the URLs given, so a script that
			// passes a list gets an array however many are left once a repeat
			// is dropped.
			several := len(args) > 1
			targets = onceEach(slog.Default(), targets, bucketKey, func(t bucketTarget) string { return t.url })
			if format != "table" && format != "json" {
				return fmt.Errorf("%w: unsupported --format %q (want table or json)", ErrUsage, format)
			}

			// reports are the reports of several URLs, for --format json.
			reports := []*access.Report{}

			// checkOne checks one bucket. Its parameters stand in for the
			// flags of the same names, which resolveBucketTargets applied.
			checkOne := func(bucket, prefix string) error {
				// #986: --region, else AWS_REGION / the profile, else the bucket's
				// own region; a configured region that isn't the bucket's is
				// corrected on the first request.
				cfg, err := loadAWSConfigForProfile(ctx, profile, region, bucket)
				if err != nil {
					return fmt.Errorf("failed to load AWS config: %w", err)
				}
				s3Client := newS3Client(cfg)

				checker := &access.Checker{
					S3:       s3Client,
					STS:      sts.NewFromConfig(cfg),
					KMS:      newKMSClient(cfg, s3Client, bucket),
					KMSKeyID: kmsKeyID,
				}
				report, err := checker.Check(ctx, bucket, prefix)
				if err != nil {
					return fmt.Errorf("access check failed: %w", err)
				}
				report.Region = cargoconfig.ClientBucketRegion(s3Client, bucket)

				switch {
				case format == "json" && several:
					reports = append(reports, report) // written once all are checked
				case format == "json":
					return writeJSONReport(report)
				default:
					printAccessReport(report)
				}
				return nil
			}

			names := make([]string, len(targets))
			for i, t := range targets {
				names[i] = t.url
			}
			err = eachTarget(slog.Default(), names, "access checks failed", func(i int) error {
				if i > 0 && format == "table" {
					termsafe.Println()
				}
				return checkOne(targets[i].bucket, targets[i].prefix)
			})
			// #1774 review: several reports are one JSON document, an array,
			// not one object after another.
			if format == "json" && several {
				if werr := writeJSONReport(reports); werr != nil {
					if err == nil {
						return fmt.Errorf("write the access reports: %w", werr)
					}
					// err is silent: its failures are logged, and so is this.
					slog.Error("write the access reports", "error", werr)
				}
			}
			return err
		},
	}

	cmd.Flags().StringVarP(&bucket, "bucket", "b", "", "S3 bucket name")
	cmd.Flags().StringVarP(&prefix, "prefix", "p", "", "S3 prefix (for context; checks are bucket-level)")
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().StringVar(&profile, "profile", "", "AWS profile"+awsProfileNote)
	cmd.Flags().StringVar(&kmsKeyID, "kms-key-id", "",
		"KMS key ID/ARN/alias to inspect, for every bucket given (default: each bucket's SSE-KMS key)")
	cmd.Flags().StringVar(&format, "format", "table",
		"output format: table or json (one JSON object, or with several URLs one array)")

	return cmd
}

// writeJSONReport writes v, an access report or an array of them, to stdout
// as indented JSON.
func writeJSONReport(v any) error {
	enc := json.NewEncoder(termsafe.Stdout())
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// runAccessPreflight builds a checker from an already-constructed S3 client
// (plus STS/KMS clients from a config loaded for the region), runs the posture
// checks against bucket/prefix, prints the report, and enforces failOn. It is
// shared by the standalone `access-check` command and `upload --check-access`.
func runAccessPreflight(ctx context.Context, s3api access.S3PolicyAPI, region, profile, kmsKeyID, bucket, prefix, failOn string) error {
	cfg, err := loadAWSConfigForProfile(ctx, profile, region, bucket)
	if err != nil {
		return fmt.Errorf("failed to load AWS config for access check: %w", err)
	}
	checker := &access.Checker{
		S3:       s3api,
		STS:      sts.NewFromConfig(cfg),
		KMS:      kms.NewFromConfig(cfg),
		KMSKeyID: kmsKeyID,
	}
	report, err := checker.Check(ctx, bucket, prefix)
	if err != nil {
		return fmt.Errorf("access check failed: %w", err)
	}
	report.Region = region
	printAccessReport(report)
	return enforceAccessFailOn(report, failOn)
}

// enforceAccessFailOn returns a non-nil error when failOn names a severity and
// the report's worst finding is at least that severe. Accepts "none"/"" (never
// fails), "unknown", "warn", "critical".
func enforceAccessFailOn(r *access.Report, failOn string) error {
	threshold, set, err := accessFailOnThreshold(failOn)
	if err != nil || !set {
		return err
	}
	if worst := r.Worst(); worst.AtLeast(threshold) {
		return fmt.Errorf("access-control posture %q meets --fail-on threshold %q", worst, threshold)
	}
	return nil
}

// accessFailOnThreshold returns the severity a --fail-on value names, with set
// false for "none" or "". Any other value is a usage error, which upload
// reports before it reaches the bucket (#1463); it used to be found only
// after the access report had run.
func accessFailOnThreshold(failOn string) (threshold access.Severity, set bool, err error) {
	switch strings.ToLower(strings.TrimSpace(failOn)) {
	case "", "none":
		return "", false, nil
	case "unknown":
		return access.SeverityUnknown, true, nil
	case "warn", "warning":
		return access.SeverityWarn, true, nil
	case "critical":
		return access.SeverityCritical, true, nil
	}
	return "", false, fmt.Errorf("%w: invalid --fail-on %q (want none, unknown, warn, or critical)", ErrUsage, failOn)
}

// printAccessReport renders a posture report as a human-readable table.
func printAccessReport(r *access.Report) {
	termsafe.Printf("🔐 Access-control posture — s3://%s", r.Bucket)
	if r.Prefix != "" {
		termsafe.Printf("/%s", r.Prefix)
	}
	termsafe.Println()
	if r.Region != "" {
		termsafe.Printf("   region: %s\n", r.Region)
	}
	if r.CallerARN != "" {
		termsafe.Printf("   caller: %s (account %s)\n", r.CallerARN, r.Account)
	}
	termsafe.Println()

	for _, f := range r.Findings {
		termsafe.Printf("%s  %-22s %s\n", severityIcon(f.Severity), f.Check, f.Summary)
		if f.Detail != "" {
			termsafe.Printf("       %s\n", f.Detail)
		}
		if f.Remediation != "" {
			termsafe.Printf("       ↳ %s\n", f.Remediation)
		}
	}

	termsafe.Printf("\nOverall: %s %s\n", severityIcon(r.Worst()), strings.ToUpper(string(r.Worst())))
}

func severityIcon(s access.Severity) string {
	switch s {
	case access.SeverityCritical:
		return "🛑"
	case access.SeverityWarn:
		return "⚠️ "
	case access.SeverityUnknown:
		return "❓"
	case access.SeverityInfo:
		return "ℹ️ "
	default: // ok
		return "✅"
	}
}
