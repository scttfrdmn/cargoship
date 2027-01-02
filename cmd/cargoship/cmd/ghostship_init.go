package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/spf13/cobra"

	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// defaultFleetImage is the published multi-arch fleet-agent image, pinned to THIS
// binary's version rather than :latest. A bundle should deploy the agent the operator
// just ran, and stay reproducible if they re-apply it months later; :latest would
// silently drift the agent under a running fleet. GHCR serves a manifest list, so the
// one reference resolves on both Intel and ARM NAS hardware.
var defaultFleetImage = "ghcr.io/scttfrdmn/cargoship:" + versionpkg.Version

// ghostshipInitLong is ghostship init's help.
const ghostshipInitLong = `Generate everything needed to deploy one ghostship writer against
s3://BUCKET/BASE: a strict write-only IAM policy, a config skeleton, a compose file
that wires credentials via a mounted file (not env), and the operator's config-signing
public key baked in.

This emits artifacts only — it does not call AWS. Attach the emitted policy to a new
IAM identity yourself (or use your own tooling), then fill in and sign the config. The
writer runs in signed config-over-S3 (pull) mode.

The emitted IAM policy is write-only and delete-free: PutObject and PutObjectTagging
(used only with tag_chunks) on the writer's own prefix, ListBucket scoped to it
and to its rooted twin (see 'ghostship iam-policy'), GetObject on its own
manifests only, read-only on its config,
GetEncryptionConfiguration on the bucket (its default encryption, which holds no
object data) and, with --kms-key-arn, kms:GenerateDataKey plus kms:Decrypt only
through S3 (SSE-KMS multipart uploads need it). A compromised writer can neither
read back, decrypt, nor delete any data; it can read its own manifests, so it diffs
against what S3 holds and sees when the version it builds on was deleted. A config
with no KMS key stores data under the bucket's default encryption, which a writer
that lost its manifest cache reads to show the default is a customer managed key.
--kms-key-arn also sets the config's s3_config.kms_key_id, so the agent stores data
and manifests SSE-KMS under that key.

The policy's ARNs are in the AWS partition of the --kms-key-arn, else of --region
(arn:aws-cn:s3:::... for cn-north-1, arn:aws-us-gov:s3:::... for us-gov-west-1), else
of the region the AWS SDK finds for --profile, else of us-east-1, which is in aws. A
--region and a --kms-key-arn in different partitions, and a --region not written in
lower case with no spaces, are usage errors; a --profile it can't load is an error.

Example:
  cargoship ghostship config-keygen --out ./keys
  cargoship ghostship init s3://backups/nas --writer-id lab-nas-1 \
    --kms-key-arn arn:aws:kms:us-west-2:123456789012:key/abcd \
    --public-key ./keys/config-signing-public.pem --out ./lab-nas-1`

func newGhostshipInitCmd() *cobra.Command {
	var (
		writerID  string
		kmsKeyARN string
		publicKey string
		outDir    string
		image     string
		region    string
		profile   string
		mint      bool
	)
	cmd := &cobra.Command{
		Use:   "init S3_URL",
		Short: "Scaffold a deployable, write-only fleet-writer bundle (#613)",
		Long:  ghostshipInitLong,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, base, err := parseFleetBase(args[0]) // #1309, #1424, #1611
			if err != nil {
				return fleetURLUsage("S3 URL", err)
			}
			// #1651: usage errors (exit 2); they exited 1.
			id, err := pipeline.ResolveWriterID(writerID, cmd.Flags().Changed("writer-id"))
			if err != nil {
				return fmt.Errorf("%w: invalid --writer-id: %w", ErrUsage, err)
			}
			if id == "" {
				return fmt.Errorf("%w: --writer-id is required (a bundle is per-writer); pass one or 'auto'", ErrUsage)
			}

			// Validate the public key up front so the bundle can't ship a broken key.
			pubPEM, err := os.ReadFile(publicKey)
			if err != nil {
				return fmt.Errorf("read public key %s: %w", publicKey, err)
			}
			if _, err := fleet.LoadConfigPublicKey(pubPEM); err != nil {
				return fmt.Errorf("public key %s: %w", publicKey, err)
			}

			// Data lands at the bucket-root writers/<id>/ prefix (the sync engine ignores
			// the URL's base for data); the signed config lives under <base>/fleet/<id>/.
			dataPrefix := pipeline.WriterPrefix("", id)
			controlPrefix := fleet.ControlPrefix(base, id)
			policyRegion, err := writerPolicyRegion(cmd.Context(), profile, region, kmsKeyARN) // #1763
			if err != nil {
				return err
			}
			policy, err := fleet.WriterIAMPolicy(fleet.WriterPolicyOptions{
				Bucket: bucket, DataPrefix: dataPrefix, ControlPrefix: controlPrefix,
				KMSKeyARN: kmsKeyARN, WriteOnly: true, Region: policyRegion,
			})
			if err != nil {
				// A bucket such as bk*, as in iam-policy, a --kms-key-arn that
				// isn't a key ARN (#1651), or a --region and a --kms-key-arn in
				// different partitions, or a --region not written as one (#1763).
				if isWriterPolicyUsage(err) {
					return fmt.Errorf("%w: %w", ErrUsage, err)
				}
				return err
			}

			dir := outDir
			if dir == "" {
				dir = id
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create bundle dir %s: %w", dir, err)
			}

			files := map[string][]byte{
				"iam-policy.json":           []byte(policy + "\n"),
				"bucket-lifecycle.json":     []byte(initBucketLifecycleJSON()),
				"config.yaml":               []byte(initConfigYAML(id, bucket, base, kmsKeyARN)),
				"config-signing-public.pem": pubPEM,
				"compose.yaml":              []byte(initComposeYAML(id, bucket, base, image, region)),
				"README.md":                 []byte(initReadme(id, bucket, base)),
			}
			for name, data := range files {
				if err := writeNewFile(filepath.Join(dir, name), data, 0o644); err != nil {
					return err
				}
			}

			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"Wrote a write-only writer bundle for %q to %s/\n", id, dir)

			// #613 slice 2: optionally mint the IAM identity live (create user + policy +
			// access key) and write the credentials into the bundle. Off by default so
			// `init` makes no AWS calls unless asked.
			if mint {
				awsCfg, mErr := loadAWSConfigForProfile(cmd.Context(), profile, region, bucket)
				if mErr != nil {
					return fmt.Errorf("mint: load AWS config: %w", mErr)
				}
				res, mErr := fleet.MintWriter(cmd.Context(), iam.NewFromConfig(awsCfg), id, policy)
				if mErr != nil {
					return fmt.Errorf("mint writer identity: %w", mErr)
				}
				creds := fmt.Sprintf("[default]\naws_access_key_id = %s\naws_secret_access_key = %s\n",
					res.AccessKeyID, res.SecretAccessKey)
				credsPath := filepath.Join(dir, "aws-credentials")
				if wErr := writeNewFile(credsPath, []byte(creds), 0o600); wErr != nil {
					return fmt.Errorf("mint succeeded but writing creds failed (run 'ghostship scuttle %s' to revoke): %w", id, wErr)
				}
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"Minted IAM user %s (access key %s); wrote credentials to %s (0600).\n",
					res.UserName, res.AccessKeyID, credsPath)
				// Verify the bucket's access posture (#529 preflight; informational).
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Verifying bucket access posture:")
				if pErr := runAccessPreflight(cmd.Context(), newS3Client(awsCfg), awsCfg.Region, profile, kmsKeyARN, bucket, dataPrefix, "none"); pErr != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "preflight: %v\n", pErr)
				}
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Next: fill in + sign config.yaml, then 'docker compose up -d'. Revoke with 'cargoship ghostship scuttle %s'.\n", id)
				return nil
			}

			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"Next: see %s/README.md (create the identity + attach the policy, then fill in + sign config.yaml). Or re-run with --mint to provision the identity now.\n", dir)
			return nil
		},
	}
	cmd.Flags().StringVar(&writerID, "writer-id", "", "Writer identity for this bundle (writers/<id>/). 'auto' derives a stable per-host id. "+
		"Default: CARGOSHIP_WRITER_ID; an empty --writer-id with it set is refused")
	cmd.Flags().StringVar(&kmsKeyARN, "kms-key-arn", "",
		"Fleet KMS key ARN (arn:aws:kms:REGION:ACCOUNT:key/KEY-ID, not an alias): the config's s3_config.kms_key_id, "+
			"and kms:GenerateDataKey plus kms:Decrypt only through S3, scoped to that key")
	cmd.Flags().StringVar(&publicKey, "public-key", "", "Path to the config-signing public key (from 'ghostship config-keygen') to bake into the bundle (required)")
	cmd.Flags().StringVar(&outDir, "out", "", "Directory to write the bundle into (default ./<writer-id>)")
	// Must name a PUBLISHED image: the emitted compose file is meant to be run as-is
	// on a NAS, and the previous default ("cargoship:latest") existed nowhere, so
	// `docker compose up -d` failed on an image pull. GHCR publishes a multi-arch
	// manifest, so one reference resolves on both Intel and ARM NAS boxes.
	cmd.Flags().StringVar(&image, "image", defaultFleetImage, "Container image to run in the emitted compose file")
	// Display a version-independent default. The real default embeds this binary's
	// version (above), which cobra would print verbatim into docs/gen/cli — making the
	// vendored CLI reference drift on every single version bump. That is not a
	// hypothetical: the v0.34.0 bump desynced this exact page and wedged the docs
	// deploy. Display-only; the value in `image` is untouched.
	cmd.Flags().Lookup("image").DefValue = "ghcr.io/scttfrdmn/cargoship:<this binary's version>"
	cmd.Flags().StringVarP(&region, "region", "r", "", "AWS region for the emitted compose file and --mint calls, and whose partition the policy's ARNs "+
		"are in (default: the agent uses AWS_REGION, else the bucket's region; the policy's partition is the --kms-key-arn's, else "+
		"that of AWS_REGION, the profile or the config file's aws.region, else of us-east-1, which is in aws)")
	cmd.Flags().StringVar(&profile, "profile", "", "AWS profile to use for --mint, and whose region gives the policy's partition when --region and --kms-key-arn are unset"+awsProfileNote)
	cmd.Flags().BoolVar(&mint, "mint", false, "Provision the IAM identity live (create user + write-only policy + access key) and write credentials into the bundle; requires iam:Create* and iam:GetUser on the caller")
	_ = cmd.MarkFlagRequired("public-key")
	return cmd
}

// initBucketLifecycleJSON emits a bucket lifecycle policy that aborts incomplete
// multipart uploads (#715).
//
// Needed because a cancelled cycle leaves in-progress multipart uploads that are
// never aborted: the uploaded parts are billed as storage indefinitely, they are
// INVISIBLE to `aws s3 ls`, and they SURVIVE `aws s3 rm --recursive` — so a prefix
// can read as 0 objects while still accruing charges. That is how two of them went
// unnoticed on a real deployment. A NAS agent on a slow uplink with large chunks is
// the likely case to be interrupted mid-upload, not an edge case.
//
// Applied by the OPERATOR, not the writer. The writer's IAM policy deliberately
// excludes s3:AbortMultipartUpload to keep the delete-free guarantee simple and
// auditable, so the agent cannot clean up after itself even in principle. A
// lifecycle rule is the right layer: it is set once at provisioning time, needs no
// permission the writer holds, and self-heals regardless of how the agent dies —
// including SIGKILL, where no shutdown hook would run either.
//
// `cargoship fleet lock-status` reports this rule's absence as a warning, so the
// gap is detectable as well as fixable.
func initBucketLifecycleJSON() string {
	return `{
  "Rules": [
    {
      "ID": "abort-incomplete-multipart-uploads",
      "Status": "Enabled",
      "Filter": { "Prefix": "" },
      "AbortIncompleteMultipartUpload": { "DaysAfterInitiation": 7 }
    }
  ]
}
`
}

// initConfigYAML is the bundle's config skeleton. With a fleet key (#990) it
// sets s3_config.kms_key_id, so the agent stores data and manifests SSE-KMS
// under that key; --kms-key-arn used to shape the IAM policy only.
func initConfigYAML(id, bucket, base, kmsKeyARN string) string {
	kms := ""
	if kmsKeyARN != "" {
		kms = "  kms_key_id: " + kmsKeyARN + "   # data and manifests: SSE-KMS under the fleet key\n"
	}
	return fmt.Sprintf(`# CargoShip ghostship config for writer %q.
# 1. Set watch_paths below to the directories this box backs up.
# 2. Bump 'version' on every change.
# 3. Sign it:   cargoship ghostship sign-config config.yaml --key <your-private-key.pem> --config-url s3://%[2]s/%[3]s
# 4. Upload it: aws s3 cp config.yaml     s3://%[2]s/%[3]s/fleet/%[4]s/config.yaml
#               aws s3 cp config.yaml.sig s3://%s/%s/fleet/%s/config.yaml.sig
format_floor: v0.58   # every config for v0.58.0 and later carries this line
id: %s
writer_id: %s
version: 1
s3_config:
  bucket: %s
%s# encrypt_manifest: true   # with kms_key_id: also envelope-encrypt manifests, hiding file names
watch_paths:
  - path: /data   # TODO: set the directory to back up
scan_interval: 1h   # how often the agent backs up, 1m or more; an adopted change applies from the next cycle
`, id, bucket, base, id, bucket, base, id, id, id, bucket, kms)
}

// composeRegionArgs is the compose file's --region argument. Only an explicit
// `init --region` is baked in (#986); without one the agent resolves the region
// itself (AWS_REGION, else the bucket's own region), so the bundle never pins a
// region that isn't the bucket's.
func composeRegionArgs(region string) string {
	if region == "" {
		return "      # No --region: the agent uses AWS_REGION if set, else the bucket's own region.\n"
	}
	return "      - --region\n      - " + region + "\n"
}

func initComposeYAML(id, bucket, base, image, region string) string {
	return fmt.Sprintf(`# Deploy one write-only ghostship writer (see README.md in this bundle).
#
# Credentials come from a MOUNTED FILE, never environment variables: env vars leak into
# `+"`docker inspect`"+`, process listings and NAS UI panels.
#
# Paths target /home/cargoship because the image runs as the non-root user "cargoship"
# (uid 65532) — an agent never needs root on the NAS. The AWS SDK reads
# $HOME/.aws/credentials, so these must match the image's home or the agent starts with
# no credentials at all.
#
# IMPORTANT: aws-credentials is written 0600 owned by whoever ran 'ghostship init', so
# uid 65532 inside the container CANNOT read it and the agent starts with no credentials.
# On the host, after copying this bundle:
#
#     chown 65532:65532 aws-credentials      # keep 0600
#
# Without it the AWS SDK falls through to its last resort (EC2 IMDS) and the agent
# crash-loops on an error that names IMDS and not this file.
services:
  ghostship:
    image: %s
    # The agent's heartbeat records the host name, and 'cargoship fleet status' shows it
    # as HOST. Without this line that is the container id, which tells you nothing and
    # changes on every recreate (#703). Change it to the NAS's own name if you prefer.
%s    command:
      - ghostship
      - run
      - --config-url
      - s3://%s/%s
      - --public-key
      - /etc/cargoship/config-signing-public.pem
      - --writer-id
      - %q
%s    volumes:
      - ./config-signing-public.pem:/etc/cargoship/config-signing-public.pem:ro
      - ./aws-credentials:/home/cargoship/.aws/credentials:ro
      # Resume state AND the manifest cache. A named volume keeps both across container
      # recreates. KEEP IT: a writer that can't read its manifests (encrypt_manifest:
      # true, or a policy from before v0.51.0) diffs against the cache, so losing it
      # costs a full re-upload of the source.
      - cargoship-state:/home/cargoship/.cargoship
      # TODO: mount each directory this writer backs up, READ-ONLY, at the same path
      # named in config.yaml's watch_paths. Read-only is deliberate: the agent only
      # ever reads your data.
      # - /volume1/Documents:/volume1/Documents:ro
    restart: unless-stopped
    # The agent is outbound-only and opens no inbound port.
    # Hardening (#2630): it writes only to the cargoship-state volume above and to
    # /tmp, so the rest of the container's filesystem is read-only; it runs as a
    # non-root user and needs no Linux capability, and nothing in it may gain
    # privileges. These settings assume the image's own user, cargoship (uid 65532),
    # which owns that volume: the agent keeps its config baseline there, under
    # $HOME/.cargoship, and refuses a pulled config it can't save (#1419). Don't add
    # user: root under them: root's home is /root, on the read-only filesystem, and
    # with no capability root can't write a directory another user owns either.
    read_only: true
    tmpfs:
      - /tmp
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
volumes:
  cargoship-state:
`, image, composeHostnameLine(id), bucket, base, id, composeRegionArgs(region))
}

// composeHostname is the host name the compose file gives the agent (#703): the
// writer id, made a valid host name, since Docker refuses any other. A writer id
// is A-Z, a-z, 0-9, '.', '_' and '-' (pipeline.SanitizeWriterID), so '_' becomes
// '-', and each dot-separated label loses its leading and trailing '-'. It is ""
// when nothing is left.
func composeHostname(id string) string {
	mapped := strings.Map(func(r rune) rune {
		if r == '.' || r == '-' || ('0' <= r && r <= '9') || ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') {
			return r
		}
		return '-'
	}, id)
	var labels []string
	for _, l := range strings.Split(mapped, ".") {
		if l = strings.Trim(l, "-"); l != "" {
			labels = append(labels, l)
		}
	}
	return strings.Join(labels, ".")
}

// composeHostnameLine is the compose file's hostname: line for writer id, or a
// commented-out one to fill in when the id makes no host name.
func composeHostnameLine(id string) string {
	h := composeHostname(id)
	if h == "" {
		return fmt.Sprintf("    # hostname: nas-1   # TODO: writer id %q is not a valid host name; set one\n", id)
	}
	return fmt.Sprintf("    hostname: %q\n", h)
}

func initReadme(id, bucket, base string) string {
	return fmt.Sprintf("# ghostship writer bundle: %s\n\n"+
		"This bundle deploys one **write-only, delete-free** CargoShip backup agent.\n\n"+
		"## Files\n"+
		"- `iam-policy.json` — least-privilege, write-only IAM policy for this writer.\n"+
		"- `bucket-lifecycle.json` — bucket rule that aborts incomplete multipart uploads.\n"+
		"- `config.yaml` — config skeleton; fill in `watch_paths`, then sign + upload.\n"+
		"- `config-signing-public.pem` — the operator public key the agent verifies against.\n"+
		"- `compose.yaml` — runs the agent in signed config-over-S3 (pull) mode.\n\n"+
		"## Steps\n"+
		"1. **Create the identity** and attach `iam-policy.json` to it (IAM user or role).\n"+
		"2. Put its access key + secret in `./aws-credentials` (standard AWS credentials\n"+
		"   file format). It is mounted read-only into the container — never passed as env.\n"+
		"3. **Fill in** `config.yaml` `watch_paths`, then **sign** it with your private key:\n"+
		"   `cargoship ghostship sign-config config.yaml --key <private-key.pem> --config-url s3://%s/%s`\n"+
		"   The signature is bound to this writer and its control prefix, so it verifies nowhere else.\n"+
		"4. **Upload** the config + signature to the control prefix:\n"+
		"   - `aws s3 cp config.yaml     s3://%s/%s/fleet/%s/config.yaml`\n"+
		"   - `aws s3 cp config.yaml.sig s3://%s/%s/fleet/%s/config.yaml.sig`\n"+
		"5. **Make the credentials readable by the container user** on the host. The file is\n"+
		"   0600 owned by whoever ran `ghostship init`; the agent runs as uid 65532 and\n"+
		"   cannot read it, so without this it starts with NO credentials and crash-loops on\n"+
		"   an error that names EC2 IMDS rather than this file:\n"+
		"   `chown 65532:65532 aws-credentials`   (keep 0600)\n"+
		"6. **Apply the bucket lifecycle rule** (once per bucket, as an operator — the writer's\n"+
		"   own policy excludes `s3:AbortMultipartUpload` by design, so it cannot do this):\n"+
		"   `cargoship lifecycle --bucket %s --import bucket-lifecycle.json`\n"+
		"   This merges the rule into the bucket's lifecycle configuration and keeps every other\n"+
		"   rule on it. Don't apply the file with the AWS CLI: that replaces all the bucket's rules.\n"+
		"   Without it, a cycle interrupted mid-upload leaves incomplete multipart uploads that\n"+
		"   are billed indefinitely, are invisible to `aws s3 ls`, and survive\n"+
		"   `aws s3 rm --recursive`. Confirm with `cargoship fleet lock-status`.\n"+
		"7. **Deploy**: `docker compose up -d` — on Synology DSM use `docker-compose up -d`,\n"+
		"   which is a standalone binary there rather than a `docker` subcommand.\n\n"+
		"The agent pulls + verifies its config every cycle (keep-last-good), writes only to\n"+
		"its own `writers/%s/` prefix, and cannot read back, decrypt, or delete any data.\n"+
		"It can read its own manifests, nothing else under its prefix.\n",
		id, bucket, base, bucket, base, id, bucket, base, id, bucket, id)
}
