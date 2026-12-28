package cmd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"

	"github.com/scttfrdmn/cargoship/internal/s3list"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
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
but left intact). It reads the user first, which needs iam:GetUser, and refuses,
deleting nothing, unless IAM stores the user's name as cargoship-writer-<id>
exactly: IAM user names ignore case and writer ids don't, so the user IAM finds
for writer NAS1 may be writer nas1's. Then writer NAS1 has no IAM identity of
its own: with --purge-data its data and config are purged, and writer nas1's
identity is left untouched, with a warning. A policy of NAS1's name exactly,
which a mint before v0.55.0 could leave beside nas1's user, is deleted when no
principal holds it, and named.

With --purge-data it ALSO deletes that writer's S3 data (<base>/writers/<id>/) and
config (<base>/fleet/<id>/config.yaml and its .sig) under the given fleet base —
irreversible, so it requires --yes. Anything else under <base>/fleet/<id>/ is
named and left: a fleet nested at that base, which earlier releases accepted,
keeps its data and configs there. A purge is refused, before anything is
changed, when any object under <base>/writers/<id>/ is under a writers/ or fleet/
directory there, at any depth: a fleet nested at a base under the writer's data
prefix keeps its data and configs there. The refusal names them; the identity
can still be revoked alone, without --purge-data. It is refused the same way
while an upload there has data outside the data prefix, under
/<base>/writers/<id>/uploads/<upload-id>/: a release before v0.44.0 stored an
upload to s3://BUCKET//<base>/writers/<id> there, and a v0.44.0-v0.51.1
resume of one stored its manifest under the data prefix. The refusal names
the root, the objects there, and what to run first: the delete of the
upload when its manifest is its own, not one copied or moved from another
upload ID, and records the prefix with the leading slash, and the root is
one S3 listed and the delete deletes, as it deletes
/<base>/writers/<id>/uploads/<upload-id>/ for /<base>/writers/<id>. That
deletes them too and records that in the budget store. For any other root it
is the scuttle of the root. The base is
required, so one fleet's purge can't reach another's data. Data an agent wrote from a signed
config, at writers/<id>/ in the bucket root, is shared by every fleet with that
writer name; it is reported, not deleted. When a budget store exists, what
S3 confirms the purge deleted closes the accrual ledger's entries of the
writer's uploads, those recorded with no location (before v0.52.0) by upload
ID, booking the rest of a storage class's minimum storage duration for data
deleted before it ends, and warns if that takes or keeps a cost budget over
its limit.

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

			var s3Client *s3.Client
			var sweepRead sweepManifests
			var dataPrefix, control string
			var configKeys []string
			if purgeData != "" {
				// #1699: a purge that would reach a nested fleet is refused
				// before anything is changed, the IAM identity included.
				s3Client = newS3Client(awsCfg)
				sweepRead = s3SweepManifests(s3Client, kms.NewFromConfig(awsCfg))
				dataPrefix, control, configKeys = fleetPurgeTargets(purgeBase, id)
				keys, nested, lerr := writerPurgeKeys(cmd.Context(), s3Client, purgeBucket, dataPrefix)
				if lerr != nil {
					return fmt.Errorf("purge %s: %w", dataPrefix, lerr)
				}
				if len(nested) > 0 {
					return nestedFleetRefusal(purgeBucket, dataPrefix, nested,
						"the writer's IAM identity is still in place: re-run without --purge-data to revoke it alone")
				}
				// #2141 (c): and one whose upload's data a rooted root
				// holds, outside the data prefix.
				if _, err := refuseRootedPurge(cmd.Context(), s3Client, sweepRead, purgeBucket,
					strings.TrimSuffix(dataPrefix, "/")+"/", keys, "the writer's IAM identity is still in place"); err != nil {
					return err
				}
			}

			// revoked says, in a later refusal, what became of the IAM
			// identity.
			revoked := "the writer's IAM identity was revoked"
			var cv *fleet.CaseVariantError
			switch err := fleet.ScuttleWriterIAM(cmd.Context(), iam.NewFromConfig(awsCfg), id); {
			case err == nil:
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Revoked IAM identity %s.\n", fleet.WriterIdentityName(id))
			case purgeData != "" && errors.As(err, &cv):
				// #2730 review: the user IAM finds is another writer's,
				// whose id differs only in case, so this writer has no IAM
				// identity to revoke. That one is left as it is, and the
				// purge goes on: a refusal here left the writer's data and
				// config with no way to purge them.
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "⚠️  Writer %q has no IAM identity of its own, so none was revoked: IAM "+
					"user %s is writer %q's (IAM names ignore case, writer ids don't), and it is left untouched (#2711)%s. "+
					"Purging writer %q's data and config only.\n", id, cv.Stored, cv.Owner(), cv.Cleanup(), id)
				revoked = fmt.Sprintf("writer %q has no IAM identity of its own, and writer %q's was left untouched", id, cv.Owner())
			case errors.As(err, &cv):
				return fmt.Errorf("revoke IAM identity: %w. To purge writer %q's data and config, add --purge-data "+
					"s3://BUCKET/BASE --yes, which leaves writer %q's IAM identity untouched", err, id, cv.Owner())
			default:
				return fmt.Errorf("revoke IAM identity: %w", err)
			}

			if purgeData != "" {
				// Listed again: the writer can write until its identity is
				// revoked, and a nested fleet's writers at any time.
				keys, nested, lerr := writerPurgeKeys(cmd.Context(), s3Client, purgeBucket, dataPrefix)
				if lerr != nil {
					return fmt.Errorf("purge %s: %w", dataPrefix, lerr)
				}
				if len(nested) > 0 {
					return nestedFleetRefusal(purgeBucket, dataPrefix, nested, revoked)
				}
				// #2755: and a rooted root another upload's manifest there
				// names the objects of is left, its objects named, and counted
				// on the upload's entries, which stay open on them.
				rootedKept, err := refuseRootedPurge(cmd.Context(), s3Client, sweepRead, purgeBucket,
					strings.TrimSuffix(dataPrefix, "/")+"/", keys, revoked)
				if err != nil {
					return err
				}
				printKeptRooted(cmd.ErrOrStderr(), purgeBucket, rootedKept, budgetStoreExists())
				// #1699: a step that fails after objects were deleted says how
				// many were, before its error.
				total := 0
				failed := func(prefix string, err error) error {
					if total > 0 {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Purged %d object(s) for writer %q under s3://%s/%s before the error.\n",
							total, id, purgeBucket, purgeBase)
					}
					return fmt.Errorf("purge %s: %w", prefix, err)
				}
				if len(keys) > 0 {
					// #1473: what S3 confirms deleted closes the accrual
					// entries of the writer's uploads, from listings of its
					// data prefix made just before and after the deletion.
					// #2135: an upload stored under the data prefix at a
					// prefix path.Join changes has its root under that prefix
					// as path.Join cleans it under the data prefix too, which
					// the purge sweeps. Only a .. that climbs out of the data
					// prefix escapes it, which is contrived (#2150 review, N4).
					errW := cmd.ErrOrStderr()
					rec := listBeforeSweep(cmd.Context(), errW, s3Client, purgeBucket, strings.TrimSuffix(dataPrefix, "/")+"/", cost.CloseScuttle, nil,
						sweptCleaned{rooted: heldRootedOf(rootedKept)})
					n, confirmed, derr := deleteS3ObjectsConfirmed(cmd.Context(), s3Client, purgeBucket, keys)
					rec.record(cmd.Context(), errW, errW, confirmed)
					total += n
					if derr != nil {
						return failed(dataPrefix, derr)
					}
				}
				n, left, derr := purgeS3Keys(cmd.Context(), s3Client, purgeBucket, control, configKeys)
				total += n
				if derr != nil {
					return failed(control, derr)
				}
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Purged %d object(s) for writer %q under s3://%s/%s (data + config).\n",
					total, id, purgeBucket, purgeBase)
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
							"uses it: cargoship scuttle --bucket %s --prefix %s\n", n, purgeBucket, shared, id, shellArg(purgeBucket),
						shellArg(shared))
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&region, "region", "r", "", regionFlagUsage)
	cmd.Flags().StringVar(&profile, "profile", "", "AWS profile to use"+awsProfileNote)
	cmd.Flags().StringVar(&purgeData, "purge-data", "", "Also delete this writer's S3 data + config under s3://BUCKET/BASE (irreversible; needs --yes)")
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm the irreversible --purge-data deletion")
	return cmd
}

// leftSample is how many of the objects a purge leaves, or refuses over, it
// names. It lists one more, to tell whether there are others.
const leftSample = 10

// nestedFleetSegments are the directories of a fleet's layout: its writers'
// data under BASE/writers/ and their configs under BASE/fleet/ (#1699).
var nestedFleetSegments = map[string]bool{"writers": true, "fleet": true}

// writerPurgeKeys lists every object under bucket/<prefix>/, a writer's data
// prefix, for a purge to delete. nested are those of them with a writers or
// fleet directory after prefix, at any depth (#1699), and a purge with any is
// refused: a fleet nested at a base under the writer's data prefix, which
// ValidateBase refuses since #1424 but an older layout can hold, keeps its
// writers' data under BASE/writers/ and their configs under BASE/fleet/.
// #1662 spared only the two directly under prefix, so a fleet at
// <prefix>/x lost everything. The writer's own objects, its heartbeat and its
// uploads/, have neither directory, unless a backed-up directory is named
// writers or fleet; that is refused too, and the refusal says how to delete
// it. The listing stops at leftSample+1 nested keys, as the purge is refused
// by then, so a nested fleet's chunks aren't all listed.
func writerPurgeKeys(ctx context.Context, client *s3.Client, bucket, prefix string) (keys, nested []string, err error) {
	top := strings.TrimSuffix(prefix, "/") + "/"
	pager := s3list.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(top),
	})
	for pager.HasMorePages() && len(nested) <= leftSample {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("list %s: %w", top, err)
		}
		for _, o := range page.Contents {
			k := aws.ToString(o.Key)
			keys = append(keys, k)
			dirs := strings.Split(strings.TrimPrefix(k, top), "/")
			if slices.ContainsFunc(dirs[:len(dirs)-1], func(d string) bool { return nestedFleetSegments[d] }) {
				nested = append(nested, k)
			}
		}
	}
	return keys, nested[:min(len(nested), leftSample+1)], nil
}

// nestedFleetRefusal is the error of a purge refused over nested, up to
// leftSample+1 of the keys writerPurgeKeys found under a writers or fleet
// directory of the data prefix (#1699). done says what the scuttle did
// before it refused.
func nestedFleetRefusal(bucket, prefix string, nested []string, done string) error {
	count, names := describeLeft(nested)
	return fmt.Errorf("refusing to purge s3://%s/%s/: %s object(s) there are under a writers/ or fleet/ directory, "+
		"which may be a fleet nested at a base under this writer's data prefix (accepted before #1424), and the purge "+
		"would delete its data and configs: %s. Nothing was deleted, and %s. If they are this writer's own objects "+
		"(a backed-up directory named writers or fleet), check them, delete them with `cargoship scuttle --bucket %s "+
		"--prefix %s`, and re-run this purge for the writer's config",
		bucket, prefix, count, names, done, shellArg(bucket), shellArg(prefix))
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
		out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{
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
	out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{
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
	out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{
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
