package cmd

import (
	"context"
	"fmt"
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
irreversible, so it requires --yes. Anything else under <base>/fleet/<id>/, and
anything under <base>/writers/<id>/writers/ or <base>/writers/<id>/fleet/, is
named and left: a fleet nested at either of those bases, which earlier releases
accepted, keeps its data and configs there. The base is required, so one fleet's
purge can't reach another's data. Data an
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
				// #1611: the base as fleetPurgePrefixes builds on it. A base
				// with a dot segment, such as s3://B/. or s3://B/a/.., passed
				// a check of the string as typed, then cleaned to the bucket
				// root, so it is refused.
				b, base, perr := parseFleetURL(purgeData)
				if perr != nil {
					return fleetURLUsage("--purge-data URL", perr) // #1309
				}
				if base == "" {
					return fmt.Errorf("%w: --purge-data needs the fleet base, s3://BUCKET/BASE (the same base given to 'ghostship init'), "+
						"so only this fleet's objects are deleted", ErrUsage)
				}
				purgeBucket, purgeBase = b, base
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
				total, dataLeft, derr := purgeWriterData(cmd.Context(), s3Client, purgeBucket, dataPrefix)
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
				if len(dataLeft) > 0 {
					count, names := describeLeft(dataLeft)
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
						"⚠️  %s object(s) under s3://%s/%s/writers/ and %s/fleet/ were NOT deleted: they may be a fleet nested "+
							"at the base %s (refused since #1424): %s\n",
						count, purgeBucket, dataPrefix, dataPrefix, dataPrefix, names)
				}
				if len(left) > 0 {
					count, names := describeLeft(left)
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
						"⚠️  %s other object(s) under s3://%s/%s/ were NOT deleted: the purge deletes only the writer's config and "+
							"its signature there, and these may be a fleet nested at the base %s (refused since #1610): %s\n",
						count, purgeBucket, control, control, names)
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

// leftSample is how many of the objects a purge leaves it names. It lists one
// more, to tell whether there are others.
const leftSample = 10

// purgeWriterData deletes every object under bucket/<prefix>/, a writer's
// data prefix, but those under <prefix>/writers/ and <prefix>/fleet/. It
// returns how many it deleted, and up to leftSample+1 of those it left (#1662
// review). A fleet nested at the base <prefix>, which ValidateBase refuses
// since #1424 but an older layout can hold, keeps its writers' data and
// configs there, and they went too. The writer's own objects are its
// heartbeat and its uploads/. What it leaves it only samples, so a nested
// fleet's chunks aren't listed.
func purgeWriterData(ctx context.Context, client *s3.Client, bucket, prefix string) (int, []string, error) {
	top := strings.TrimSuffix(prefix, "/") + "/"
	nested := map[string]bool{top + "writers/": true, top + "fleet/": true}
	var del, subs []string
	pager := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket:    aws.String(bucket),
		Prefix:    aws.String(top),
		Delimiter: aws.String("/"),
	})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return 0, nil, fmt.Errorf("list %s: %w", top, err)
		}
		for _, o := range page.Contents {
			del = append(del, aws.ToString(o.Key))
		}
		for _, cp := range page.CommonPrefixes {
			subs = append(subs, aws.ToString(cp.Prefix))
		}
	}
	var left []string
	for _, sub := range subs {
		if nested[sub] {
			keys, err := sampleS3Prefix(ctx, client, bucket, sub)
			if err != nil {
				return 0, nil, err
			}
			left = append(left, keys...)
			continue
		}
		keys, err := listS3Keys(ctx, client, bucket, sub)
		if err != nil {
			return 0, nil, err
		}
		del = append(del, keys...)
	}
	left = left[:min(len(left), leftSample+1)]
	if len(del) == 0 {
		return 0, left, nil
	}
	n, err := deleteS3Objects(ctx, client, bucket, del)
	return n, left, err
}

// purgeS3Keys deletes those of keys that exist, each under bucket/<prefix>/,
// and returns how many it deleted and up to leftSample+1 of the other objects
// under prefix, which it left. It doesn't list all of prefix (#1662 review):
// a fleet nested there can hold any number of objects. Each key is looked for
// with a listing of one object from the key, which is the key when it exists:
// that needs s3:ListBucket only, as the rest of the purge does, and a key
// that isn't there isn't deleted, which in a versioned bucket would add a
// delete marker.
func purgeS3Keys(ctx context.Context, client *s3.Client, bucket, prefix string, keys []string) (int, []string, error) {
	var del []string
	for _, k := range keys {
		out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:  aws.String(bucket),
			Prefix:  aws.String(k),
			MaxKeys: aws.Int32(1),
		})
		if err != nil {
			return 0, nil, fmt.Errorf("list %s: %w", k, err)
		}
		if len(out.Contents) > 0 && aws.ToString(out.Contents[0].Key) == k {
			del = append(del, k)
		}
	}
	n := 0
	if len(del) > 0 {
		var err error
		if n, err = deleteS3Objects(ctx, client, bucket, del); err != nil {
			return n, nil, err
		}
	}
	left, err := sampleS3Prefix(ctx, client, bucket, prefix)
	return n, left, err
}

// sampleS3Prefix lists up to leftSample+1 of the objects under
// bucket/<prefix>/.
func sampleS3Prefix(ctx context.Context, client *s3.Client, bucket, prefix string) ([]string, error) {
	p := strings.TrimSuffix(prefix, "/") + "/"
	out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket:  aws.String(bucket),
		Prefix:  aws.String(p),
		MaxKeys: aws.Int32(leftSample + 1),
	})
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", p, err)
	}
	keys := make([]string, 0, len(out.Contents))
	for _, o := range out.Contents {
		keys = append(keys, aws.ToString(o.Key))
	}
	return keys, nil
}

// describeLeft says how many objects a purge left, from a sample of up to
// leftSample+1 of them (sampleS3Prefix), and names up to leftSample.
func describeLeft(sample []string) (count, names string) {
	if len(sample) > leftSample {
		return fmt.Sprintf("more than %d", leftSample), quoteSome(sample[:leftSample], leftSample) + ", and more"
	}
	return strconv.Itoa(len(sample)), quoteSome(sample, leftSample)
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
