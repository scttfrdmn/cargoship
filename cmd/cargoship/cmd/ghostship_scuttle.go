package cmd

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

func newGhostshipScuttleCmd() *cobra.Command {
	var (
		region    string
		profile   string
		purgeData string
		yes       bool
	)
	cmd := &cobra.Command{
		Use:   "scuttle WRITER_ID",
		Short: "Revoke a minted fleet-writer IAM identity (#613)",
		Long: `Decommission one fleet writer by deleting the IAM identity that
'ghostship init --mint' created for it: its access keys, the attached write-only
policy, and the user. Idempotent — a writer that is already gone is a no-op, and
only the cargoship-managed policy is deleted (any other attached policy is detached
but left intact).

With --purge-data it ALSO deletes that writer's S3 data (<base>/writers/<id>/) and
config (<base>/fleet/<id>/config.yaml and its .sig) under the given fleet base —
irreversible, so it requires --yes. Anything else under <base>/fleet/<id>/, such as
a fleet nested there, is named and left. The base is required, so one fleet's purge
can't reach another's data. Data an
agent wrote from a signed config, at writers/<id>/ in the bucket root, is shared by
every fleet with that writer name; it is reported, not deleted.

This is the fleet-writer counterpart to 'cargoship scuttle' (which wipes bucket data).

Examples:
  cargoship ghostship scuttle lab-nas-1
  cargoship ghostship scuttle lab-nas-1 --purge-data s3://backups/nas --yes`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := pipeline.SanitizeWriterID(args[0])
			if err != nil {
				return fmt.Errorf("%w: invalid writer id: %w", ErrUsage, err) // #1331
			}
			// Fail fast on the irreversible-delete confirmation, before any AWS call.
			if purgeData != "" && !yes {
				return fmt.Errorf("%w: --purge-data deletes writer %q's backups irreversibly; pass --yes to confirm", ErrUsage, id)
			}
			var purgeBucket, purgeBase string
			if purgeData != "" {
				// #920: the purge must be scoped to ONE fleet. Without a base it
				// targeted writers/<id>/ at the bucket root, which every fleet in the
				// bucket with a writer of that name shares, so purging fleet A's
				// writer deleted fleet B's backups.
				b, base, perr := parseS3URL(purgeData)
				if perr != nil {
					return fmt.Errorf("%w: invalid --purge-data URL: %w", ErrUsage, perr) // #1309
				}
				if strings.Trim(base, "/") == "" {
					return fmt.Errorf("%w: --purge-data needs the fleet base, s3://BUCKET/BASE (the same base given to 'ghostship init'), "+
						"so only this fleet's objects are deleted", ErrUsage)
				}
				purgeBucket, purgeBase = b, strings.Trim(base, "/")
			}
			awsCfg, err := loadAWSConfigForProfile(cmd.Context(), profile, region, purgeBucket)
			if err != nil {
				return fmt.Errorf("failed to load AWS config: %w", err)
			}

			if err := fleet.ScuttleWriterIAM(cmd.Context(), iam.NewFromConfig(awsCfg), id); err != nil {
				return fmt.Errorf("revoke IAM identity: %w", err)
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Revoked IAM identity %s.\n", fleet.WriterIdentityName(id))

			if purgeData != "" {
				s3Client := newS3Client(awsCfg)
				dataPrefix, control, configKeys := fleetPurgeTargets(purgeBase, id)
				total, derr := purgeS3Prefix(cmd.Context(), s3Client, purgeBucket, dataPrefix)
				if derr != nil {
					return fmt.Errorf("purge %s: %w", dataPrefix, derr)
				}
				n, left, derr := purgeS3Keys(cmd.Context(), s3Client, purgeBucket, control, configKeys)
				if derr != nil {
					return fmt.Errorf("purge %s: %w", control, derr)
				}
				total += n
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Purged %d object(s) for writer %q under s3://%s/%s (data + config).\n",
					total, id, purgeBucket, purgeBase)
				if len(left) > 0 {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
						"⚠️  %d other object(s) under s3://%s/%s/ were NOT deleted: the purge deletes only the writer's config and "+
							"its signature there, and these may be a fleet nested at the base %s (refused since #1610): %s\n",
						len(left), purgeBucket, control, control, quoteSome(left, 10))
				}

				// Agents started from a signed config write to writers/<id>/ at the
				// bucket ROOT, which isn't attributable to one fleet. Say so rather
				// than delete it or stay silent.
				shared := pipeline.WriterPrefix("", id)
				if n, cerr := countS3Prefix(cmd.Context(), s3Client, purgeBucket, shared); cerr == nil && n != "" {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
						"⚠️  %s object(s) remain under s3://%s/%s/ (written by agents running from a signed config). That path is shared "+
							"by every fleet in this bucket with a writer named %q, so it was NOT deleted. After checking no other fleet "+
							"uses it: cargoship scuttle --bucket %s --prefix %s\n", n, purgeBucket, shared, id, purgeBucket, shared)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().StringVar(&profile, "profile", "", "AWS profile to use")
	cmd.Flags().StringVar(&purgeData, "purge-data", "", "Also delete this writer's S3 data + config under s3://BUCKET/BASE (irreversible; needs --yes)")
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the irreversible --purge-data deletion")
	return cmd
}

// purgeS3Prefix lists and deletes every object under bucket/<prefix>/ and returns the
// count deleted.
func purgeS3Prefix(ctx context.Context, client *s3.Client, bucket, prefix string) (int, error) {
	keys, err := listS3Keys(ctx, client, bucket, prefix)
	if err != nil || len(keys) == 0 {
		return 0, err
	}
	return deleteS3Objects(ctx, client, bucket, keys)
}

// purgeS3Keys deletes those of keys that exist under bucket/<prefix>/, and
// returns how many it deleted and the other objects there, which it left.
func purgeS3Keys(ctx context.Context, client *s3.Client, bucket, prefix string, keys []string) (int, []string, error) {
	listed, err := listS3Keys(ctx, client, bucket, prefix)
	if err != nil {
		return 0, nil, err
	}
	var del, left []string
	for _, k := range listed {
		if slices.Contains(keys, k) {
			del = append(del, k)
		} else {
			left = append(left, k)
		}
	}
	if len(del) == 0 {
		return 0, left, nil
	}
	n, err := deleteS3Objects(ctx, client, bucket, del)
	return n, left, err
}

// listS3Keys lists every object key under bucket/<prefix>/.
func listS3Keys(ctx context.Context, client *s3.Client, bucket, prefix string) ([]string, error) {
	listPrefix := strings.TrimSuffix(prefix, "/") + "/"
	var keys []string
	pager := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(listPrefix),
	})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", listPrefix, err)
		}
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys, nil
}

// fleetPurgeTargets is what a fleet writer's purge deletes, under the fleet
// base (#920): everything under its data prefix, and of its control prefix
// only its config and signature, the two objects the fleet keeps there. A
// fleet nested under the control prefix, at the base BASE/fleet/<id>, which
// ValidateBase refuses since #1610 but an older layout can hold, keeps its
// chunks and manifests.
func fleetPurgeTargets(base, id string) (dataPrefix, controlPrefix string, configKeys []string) {
	controlPrefix = fleet.ControlPrefix(base, id)
	return pipeline.WriterPrefix(base, id), controlPrefix,
		[]string{fleet.ConfigKey(controlPrefix), fleet.ConfigSigKey(controlPrefix)}
}

// quoteSome quotes up to limit of keys, for a message, and counts the rest.
func quoteSome(keys []string, limit int) string {
	shown := keys
	if len(shown) > limit {
		shown = shown[:limit]
	}
	q := make([]string, len(shown))
	for i, k := range shown {
		q[i] = strconv.Quote(k)
	}
	s := strings.Join(q, ", ")
	if n := len(keys) - len(shown); n > 0 {
		s += fmt.Sprintf(", and %d more", n)
	}
	return s
}

// countS3Prefix reports how many objects sit under bucket/<prefix>/, as a
// string capped at "1000+" (one listing page).
func countS3Prefix(ctx context.Context, client *s3.Client, bucket, prefix string) (string, error) {
	out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(strings.TrimSuffix(prefix, "/") + "/"),
	})
	if err != nil {
		return "", err
	}
	n := aws.ToInt32(out.KeyCount)
	if n == 0 {
		return "", nil
	}
	if aws.ToBool(out.IsTruncated) {
		return "1000+", nil
	}
	return fmt.Sprintf("%d", n), nil
}
