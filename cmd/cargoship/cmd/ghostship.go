package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// NewGhostshipCmd creates the 'ghostship' command group for running CargoShip as
// a fleet of unattended, writer-isolated backup agents (#604).
func NewGhostshipCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ghostship",
		Short: "Fleet mode: run CargoShip as unattended, writer-isolated backup agents",
		Long: `Ghostship groups the commands for running CargoShip as a fleet of unattended
backup agents that share one S3 bucket without colliding (writer isolation, #520).

Subcommands:
  init              Scaffold a deployable, write-only writer bundle (--mint provisions IAM)
  scuttle           Revoke a minted writer's IAM identity (optionally purge its data)
  run               Run an unattended, writer-isolated incremental backup on a schedule
  iam-policy        Emit the least-privilege IAM policy for one writer
  validate-config   Check a ghostship config (and optionally its scope) before deploy
  config-keygen     Generate an ed25519 keypair for signing fleet configs
  sign-config       Sign a config so agents can verify it`,
	}
	cmd.AddCommand(
		newGhostshipInitCmd(),
		newGhostshipScuttleCmd(),
		newGhostshipRunCmd(),
		newGhostshipIAMPolicyCmd(),
		newGhostshipValidateConfigCmd(),
		newGhostshipConfigKeygenCmd(),
		newGhostshipSignConfigCmd(),
	)
	return cmd
}

// ghostshipIAMPolicyLong is ghostship iam-policy's help.
const ghostshipIAMPolicyLong = `Emit the least-privilege AWS IAM policy for one ghostship writer of the fleet at
s3://BUCKET/PREFIX. Attach the emitted policy to the IAM user or role that your
writer runs as — a ghostship agent, or a cron'd 'cargoship sync --writer-id'.

Where the writer's data goes depends on how it runs:
  ghostship run --config-url s3://BUCKET/PREFIX  data at s3://BUCKET/writers/<id>/ (the default here,
                                                and what 'ghostship init' emits; --write-only is
                                                byte-for-byte init's policy)
  cargoship sync / ghostship run SOURCE S3_URL   data at s3://BUCKET/PREFIX/writers/<id>/
                                                (pass --data-under-base)
Either way the signed config is read from PREFIX/fleet/<id>/.

The policy grants only what a writer needs: PutObject/PutObjectTagging/GetObject/
AbortMultipartUpload scoped to writers/<id>/, plus ListBucket gated to that prefix
and to its rooted twin, /writers/<id>/ (since v0.58.0), where a release before
v0.58.0 may have stored the writer's uploads, which an agent lists one key of to
refuse such an upload rather than take it for absent (a listing alone, in a
statement of its own, WriterListPreFloorTrees; a policy made before v0.58.0
lacks it, and its writer warns every cycle, naming that statement, to add to the
writer's policy with nothing else in it changed), and to the uploads/ trees under
the other spellings of that prefix, such as writers//<id>/uploads/ (since v0.58.0,
a listing alone, WriterListOtherSpellings), which an agent lists one key of the
new version's root in to check that its ID is unused, and
GetEncryptionConfiguration on the bucket, which reads its default encryption
and no object data (PutObjectTagging is used only when the writer opts in to
lifecycle chunk tags with tag_chunks / --tag-chunks). It is deliberately delete-free and cannot reach
another writer's data: a compromised writer can't delete anything, but PutObject
lets it overwrite its own objects, chunks and manifests included. Only S3
Versioning or Object Lock on the bucket keeps the overwritten bytes (audit with
'cargoship fleet lock-status'). With --write-only, GetObject is only on the
writer's own manifests, by exact name: writers/<id>/uploads/*/NAME for
manifest.json.gz, manifest.json, manifest.encrypted.json.gz,
manifest.encrypted.json, manifest.partial.json.gz and
manifest.partial.encrypted.json.gz. It is denied on a direct upload's files
(uploads/*/files/*), so the only data still readable is a file of a
direct upload in the layout before v0.44.0 (uploads/<id>/<path>) whose name is
exactly one of those six. An agent reads back a manifest whose PUT response
was lost, and lists its own prefix to see that the version it builds on is
still stored. To give an existing writer this policy, put it in place of the one
attached to its IAM identity (for a minted writer, a new default version of
the managed policy 'ghostship init --mint' created). With --kms-key-arn it
also grants kms:GenerateDataKey and kms:Decrypt on that one key (AWS requires both to
multipart-upload SSE-KMS objects).

The policy's ARNs are in the AWS partition of the --kms-key-arn, else of --region
(arn:aws-cn:s3:::... for cn-north-1, arn:aws-us-gov:s3:::... for us-gov-west-1), else
of the region the AWS SDK finds, else of us-east-1, which is in aws. A --region and a
--kms-key-arn in different partitions, and a --region not written in lower case with
no spaces, are usage errors; a profile it can't load is an error.

Examples:
  cargoship ghostship iam-policy s3://my-bucket/backups --writer-id lab-nas-1
  cargoship ghostship iam-policy s3://my-bucket/backups --writer-id auto \
    --kms-key-arn arn:aws:kms:us-west-2:123456789012:key/abcd-1234 -o policy.json`

func newGhostshipIAMPolicyCmd() *cobra.Command {
	var (
		writerID  string
		kmsKeyARN string
		output    string
		writeOnly bool
		underBase bool   // #997
		region    string // #1763
	)
	cmd := &cobra.Command{
		Use:   "iam-policy S3_URL",
		Short: "Emit a least-privilege, delete-free IAM policy for a fleet writer",
		Long:  ghostshipIAMPolicyLong,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, prefix, err := parseFleetURL(args[0]) // #1309, #1611
			if err != nil {
				return fleetURLUsage("S3 URL", err)
			}
			resolvedWriterID, err := pipeline.ResolveWriterID(writerID, cmd.Flags().Changed("writer-id"))
			if err != nil {
				return fmt.Errorf("%w: invalid --writer-id: %w", ErrUsage, err) // #1651: it exited 1
			}
			eff := iamPolicyDataPrefix(prefix, resolvedWriterID, underBase)
			var ctrl string
			if resolvedWriterID != "" {
				// #1424: the control prefix must be outside every writer's data.
				if err := fleet.ValidateBase(prefix); err != nil {
					return fmt.Errorf("%w: %w", ErrUsage, err)
				}
				ctrl = fleet.ControlPrefix(prefix, resolvedWriterID)
			}

			policyRegion, err := writerPolicyRegion(cmd.Context(), "", region, kmsKeyARN) // #1763
			if err != nil {
				return err
			}
			policy, err := fleet.WriterIAMPolicy(fleet.WriterPolicyOptions{
				Bucket: bucket, DataPrefix: eff, ControlPrefix: ctrl, KMSKeyARN: kmsKeyARN, WriteOnly: writeOnly,
				Region: policyRegion,
			})
			// #1613: a base with no writer id isn't ValidateBase'd. #1651: a
			// --kms-key-arn that isn't a key ARN went into the policy. #1763:
			// a --region and a --kms-key-arn in different partitions, or a
			// --region not written as one.
			if isWriterPolicyUsage(err) {
				return fmt.Errorf("%w: %w", ErrUsage, err)
			}
			if err != nil {
				return err
			}

			if output != "" {
				if err := os.WriteFile(output, []byte(policy+"\n"), 0o644); err != nil {
					return fmt.Errorf("write policy file: %w", err)
				}
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Wrote IAM policy to %s\n", output)
			} else {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), policy)
			}

			who := resolvedWriterID
			if who == "" {
				who = "(single-writer / base prefix)"
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"\nAttach this policy to the IAM user/role writer %q runs as. It is delete-free and scoped to s3://%s/%s/: "+
					"a compromised writer can't delete anything, but it can overwrite its own objects. "+
					"Only S3 Versioning or Object Lock keeps the old bytes (check with 'cargoship fleet lock-status').\n",
				who, bucket, eff)
			return nil
		},
	}
	cmd.Flags().BoolVar(&underBase, "data-under-base", false,
		"Scope data to PREFIX/writers/<id>/, where 'cargoship sync --writer-id' and 'ghostship run SOURCE_DIR S3_URL' write, "+
			"instead of the bucket-root writers/<id>/ a --config-url agent writes to")
	cmd.Flags().StringVar(&writerID, "writer-id", "", "Writer identity to scope the policy to (writers/<id>/). 'auto' derives a stable per-host id; empty scopes to the base prefix. "+
		"Default: CARGOSHIP_WRITER_ID, else empty; an empty --writer-id with it set is refused")
	cmd.Flags().StringVar(&kmsKeyARN, "kms-key-arn", "", "KMS key ARN for encrypted uploads (arn:aws:kms:REGION:ACCOUNT:key/KEY-ID, not an alias); "+
		"adds kms:GenerateDataKey and kms:Decrypt (only through S3 with --write-only) scoped to that key")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Write the policy JSON to this file instead of stdout")
	cmd.Flags().BoolVar(&writeOnly, "write-only", false, "Emit the strict write-only policy: only PutObject and PutObjectTagging on data, GetObject only on its own manifests, and kms:Decrypt only through S3")
	cmd.Flags().StringVarP(&region, "region", "r", "", "AWS region of the bucket, whose partition the policy's ARNs are in (arn:aws-cn:… for cn-*, "+
		"arn:aws-us-gov:… for us-gov-*) (default: the --kms-key-arn's partition, else that of AWS_REGION, the profile or the config "+
		"file's aws.region, else of us-east-1, which is in aws)")
	return cmd
}

func newGhostshipValidateConfigCmd() *cobra.Command {
	var (
		baseline  string
		strict    bool
		publicKey string
		sigPath   string
	)
	cmd := &cobra.Command{
		Use:   "validate-config CONFIG_FILE",
		Short: "Validate a ghostship config, and optionally check it doesn't widen scope",
		Long: `Validate a ghostship config file before deploying it. Reports errors (an
invalid config) and warnings (permitted settings that likely aren't what was
meant, e.g. delete_after_archive on a broad rule, which nothing acts on: no
cargoship agent deletes a source file).

An unknown key, such as exclude_pattern where exclude_patterns was meant, is a
warning naming the key's path and line: the agent would ignore it. So is
include_patterns, min_age or recursive on a watch path: the agent doesn't
implement them, and backs up every file under the path whatever they say. So
are the settings only the legacy ghost-ship daemon reads (#1462): s3_config's
use_transfer_acceleration, concurrency, multipart_threshold,
multipart_chunk_size and http_transport, optimization_config,
max_concurrent_jobs, worker_pool_size, reporting_enabled and report_interval.
--strict fails on any of them, and sign-config refuses to sign a config that
has one.

When CONFIG_FILE.sig (or --signature, which must exist) does, it fails on a
signature in format 1, the old, unbound format, or one this release doesn't
read, which every agent refuses: re-sign it with sign-config --config-url.

With --baseline, also checks CONFIG_FILE against the currently-deployed config
as an agent running it checks a pulled config. It reports how CONFIG_FILE widens
what a writer reads (new/broadened watch paths, recursive flips, added
includes, removed excludes), which needs
allow_scope_expansion. It fails on what the agent refuses outright: a version
below the baseline's, a different config under the baseline's version, and a
signature it refuses, as above. It warns of a move of s3_config.kms_key_id,
with encrypt_manifest, that trust_manifest_keys doesn't cover: every cycle would
refuse the chain sealed under the baseline's key (--strict fails on it).
A weaker encryption is a widening too: s3_config.kms_key_id removed, or moved
from a customer managed key to the AWS managed key alias/aws/s3 (or its alias
ARN), which every principal in the account may use through S3, or
encrypt_manifest turned off.

Read-only: no AWS calls, no network.

Examples:
  cargoship ghostship validate-config ghost_ship.yaml
  cargoship ghostship validate-config new.yaml --baseline deployed.yaml --strict`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, cfg, unknown, err := readGhostshipConfig(args[0])
			if err != nil {
				return fleetConfigFloorRefusal(err, fleetConfigFileWayOn)
			}
			inert, err := inertKeys(raw, args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()

			// Signature verification (fail-closed): with --public-key, the config's
			// detached signature must verify against the trusted key, or this errors.
			var (
				sig    fleet.ConfigSignature
				signed bool // sig was read: verified, or parsed
			)
			if publicKey != "" {
				sig, err = verifyConfigSignature(raw, args[0], publicKey, sigPath)
				if err != nil {
					return fmt.Errorf("signature: %w", err)
				}
				signed = true
				// #1027: say what the signature is bound to, since that decides which
				// agent accepts it.
				_, _ = fmt.Fprintf(out, "SIGNATURE: ok (bound to writer %q at %s)\n", sig.WriterID, sig.Control)
			} else if sig, signed, err = readConfigSidecar(args[0], sigPath); err != nil {
				return err
			}

			// #1306: a key no config field reads is ignored by the agent. #710: so
			// is a watch path's include_patterns, min_age or recursive, and #1462
			// the settings only the legacy daemon reads.
			for _, k := range unknown {
				_, _ = fmt.Fprintf(out, "WARNING: %s\n", k)
			}
			for _, k := range inert {
				_, _ = fmt.Fprintf(out, "WARNING: %s\n", k)
			}
			var errCount, warnCount int
			for _, is := range validateGhostshipConfig(cfg) { // #1650
				if is.Severity == launch.SeverityError {
					errCount++
				} else {
					warnCount++
				}
				_, _ = fmt.Fprintf(out, "%s: %s: %s\n", strings.ToUpper(string(is.Severity)), is.Field, is.Message)
			}

			var widenings, refusals []string
			sigRefused := "" // without --baseline; with it, among refusals
			if baseline != "" {
				baseRaw, base, _, err := readGhostshipConfig(baseline) // the deployed config's unknown keys don't matter here
				if err != nil {
					return baselineReadError(baseline, args[0], err)
				}
				widenings = launch.WatchScopeWidenings(base, cfg)
				for _, wd := range widenings {
					_, _ = fmt.Fprintf(out, "WIDENS-SCOPE: %s\n", wd)
				}
				// #2612: a move of the fleet key that every cycle of cfg refuses.
				moves, notes := launch.KeyMoveIssues(base, cfg)
				for _, is := range moves {
					warnCount++
					_, _ = fmt.Fprintf(out, "%s: %s: %s\n", strings.ToUpper(string(is.Severity)), is.Field, is.Message)
				}
				for _, n := range notes {
					_, _ = fmt.Fprintf(out, "NOTE: %s\n", n)
				}
				// #1354: what an agent running the baseline refuses outright.
				refusals = baselineRefusals(newConfigReference(base, baseRaw), cfg, raw, sig, signed)
				for _, r := range refusals {
					_, _ = fmt.Fprintf(out, "ERROR: %s\n", r)
				}
			} else if err := sig.CheckFormat(); signed && err != nil {
				sigRefused = "signature: " + err.Error()
				_, _ = fmt.Fprintf(out, "ERROR: %s\n", sigRefused)
			}

			if errCount+warnCount+len(widenings)+len(unknown)+len(inert)+len(refusals) == 0 && sigRefused == "" {
				_, _ = fmt.Fprintln(out, "OK: config is valid")
			}
			if len(unknown) > 0 && !strict {
				_, _ = fmt.Fprintln(out, "NOTE: sign-config refuses a config with unknown keys; fix or remove them")
			}
			if len(inert) > 0 && !strict {
				_, _ = fmt.Fprintf(out, "NOTE: sign-config refuses a config that sets a key the agent ignores (%s); remove them\n",
					fleet.InertKeysSummary(inert))
			}
			var failures []string
			if errCount > 0 {
				failures = append(failures, fmt.Sprintf("%d validation error(s)", errCount))
			}
			if len(refusals) > 0 {
				failures = append(failures, fmt.Sprintf("%d error(s) against the baseline", len(refusals)))
			}
			if sigRefused != "" {
				failures = append(failures, sigRefused)
			}
			if len(failures) > 0 {
				return errors.New(strings.Join(failures, " and "))
			}
			// #1533: the count is of every WARNING: line printed above. The
			// unknown and unimplemented keys were left out of it, so the summary
			// said "0 warning(s)" right after printing them.
			if warnings := warnCount + len(unknown) + len(inert); strict && (warnings > 0 || len(widenings) > 0) {
				return fmt.Errorf("--strict: %d warning(s) (%d unknown key(s), %d unimplemented key(s)) and %d scope-widening(s)",
					warnings, len(unknown), len(inert), len(widenings))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&baseline, "baseline", "",
		"Path to the currently-deployed config; report how CONFIG_FILE widens watch scope vs it, fail on a rollback or a reused version, and warn of a KMS key move trust_manifest_keys doesn't cover")
	cmd.Flags().BoolVar(&strict, "strict", false, "Treat unknown keys, warnings and scope-widenings as failures (non-zero exit)")
	cmd.Flags().StringVar(&publicKey, "public-key", "", "Verify the config's detached signature against this PEM ed25519 public key (fails if invalid)")
	cmd.Flags().StringVar(&sigPath, "signature", "", "Path to the signature sidecar, which must exist (default CONFIG_FILE.sig, when it exists); its format is checked with or without --public-key")
	return cmd
}

// verifyConfigSignature verifies raw config bytes against a trusted PEM public key,
// reading the detached signature from sigPath (default configPath + ".sig"), and
// returns the signature. A bound signature is checked against the writer and
// location it names.
func verifyConfigSignature(raw []byte, configPath, publicKeyPath, sigPath string) (fleet.ConfigSignature, error) {
	pubPEM, err := os.ReadFile(publicKeyPath)
	if err != nil {
		return fleet.ConfigSignature{}, fmt.Errorf("read public key %s: %w", publicKeyPath, err)
	}
	pub, err := fleet.LoadConfigPublicKey(pubPEM)
	if err != nil {
		return fleet.ConfigSignature{}, err
	}
	if sigPath == "" {
		sigPath = configPath + ".sig"
	}
	sigData, err := os.ReadFile(sigPath)
	if err != nil {
		return fleet.ConfigSignature{}, fmt.Errorf("read signature %s: %w", sigPath, err)
	}
	sig, err := fleet.ParseConfigSignature(sigData)
	if err != nil {
		return fleet.ConfigSignature{}, err
	}
	return sig, fleet.VerifyConfigBytes(pub, raw, sig)
}

// readConfigSidecar parses, for its format, the signature sidecar of the
// fleet config at configPath: sigPath, which must exist, or, when it is "",
// configPath's .sig, which need not. #3171 review: validate-config reads it
// whatever its flags, since every agent refuses one in format 1; only
// --baseline read it, so a plain validate-config said OK of such a config.
func readConfigSidecar(configPath, sigPath string) (sig fleet.ConfigSignature, signed bool, err error) {
	named := sigPath != ""
	if !named {
		sigPath = configPath + ".sig"
	}
	if sig, signed, err = readSignatureSidecar(sigPath); err != nil {
		return sig, false, fmt.Errorf("signature: %w", err)
	}
	if named && !signed {
		return sig, false, fmt.Errorf("signature: %s does not exist", sigPath)
	}
	return sig, signed, nil
}

// readSignatureSidecar parses the signature sidecar at path, without
// verifying it, for its format. signed is false when there is no file; one
// that is there but doesn't parse is an error.
func readSignatureSidecar(path string) (sig fleet.ConfigSignature, signed bool, err error) {
	data, err := os.ReadFile(path) // #nosec G304 -- an operator-supplied sidecar next to the config (CLI arg)
	if errors.Is(err, fs.ErrNotExist) {
		return fleet.ConfigSignature{}, false, nil
	}
	if err != nil {
		return fleet.ConfigSignature{}, false, fmt.Errorf("read %s: %w", path, err)
	}
	sig, err = fleet.ParseConfigSignature(data)
	if err != nil {
		return fleet.ConfigSignature{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return sig, true, nil
}

// baselineReadError is validate-config's refusal of --baseline FILE,
// baseline, which it couldn't read as a fleet config, err, to compare
// config with. #3166 review round 2: a FILE without the format floor is a
// local copy of a config a release before v0.58.0 deployed, which the floor
// refuses as every fleet config: the refusal says to add the floor line to
// that copy before comparing.
func baselineReadError(baseline, config string, err error) error {
	if errors.Is(err, floor.ErrBelow) { // #3166 review round 9: the way on through floor.WithWay
		return floor.WithWay(fmt.Errorf("baseline: %w", err), fmt.Sprintf("to compare %s with it, add the top-level "+
			"line `%s: %s` to that local copy, %s, first", config, floor.Key, floor.Mark, baseline))
	}
	return fmt.Errorf("baseline: %w", err)
}

// baselineRefusals returns why an agent that adopted the baseline ref would
// refuse next, as the exact bytes raw signed with sig, apart from a scope
// widening, which is reported on its own (#1354). These are the checks of
// refusePulledConfig, and the agent's refusal of a signature in a format it
// doesn't accept (#3171), made only when signed: the config has a sidecar.
func baselineRefusals(ref *configReference, next *launch.GhostShipConfig, raw []byte, sig fleet.ConfigSignature, signed bool) []string {
	var out []string
	if err := sig.CheckFormat(); signed && err != nil {
		out = append(out, "signature: "+err.Error())
	}
	if ref.rollsBack(next) {
		out = append(out, fmt.Sprintf("version: version %d is below the baseline's version %d: an agent that adopted the "+
			"baseline refuses it as a rollback (#1027); set version: %d or above", next.Version, ref.cfg.Version, ref.cfg.Version+1))
	}
	if d, reused := ref.reusesVersion(next, raw); reused {
		out = append(out, fmt.Sprintf("version: version %d is the baseline's version, but the content differs (sha256 %s; "+
			"baseline sha256 %s): an agent that adopted the baseline refuses it (#1337); set version: %d or above",
			next.Version, d, ref.digest, ref.cfg.Version+1))
	}
	return out
}

func newGhostshipConfigKeygenCmd() *cobra.Command {
	var outDir string
	cmd := &cobra.Command{
		Use:   "config-keygen",
		Short: "Generate an ed25519 keypair for signing fleet configs (#614)",
		Long: `Generate an ed25519 signing keypair for the config-over-S3 trust path. The
operator keeps the private key and signs configs with 'ghostship sign-config'; only
the public key is baked into an agent at deploy, and the agent refuses any config that
doesn't verify against it.

Writes config-signing-private.pem (0600) and config-signing-public.pem; neither is
overwritten if it already exists. This keypair signs configs — it is separate from the
GPG keys 'cargoship create keys' makes for file encryption.

Example:
  cargoship ghostship config-keygen --out ./fleet-keys`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			privPEM, pubPEM, err := fleet.GenerateConfigKeypair()
			if err != nil {
				return err
			}
			dir := outDir
			if dir == "" {
				dir = "."
			}
			// Create the directory, as `ghostship init --out` does. Without this,
			// `config-keygen --out ./keys` failed on a fresh machine ("no such file or
			// directory") — which is step ONE of the documented fleet setup, so the
			// first command a new operator ran did not work.
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create key output dir %s: %w", dir, err)
			}
			privPath := filepath.Join(dir, "config-signing-private.pem")
			pubPath := filepath.Join(dir, "config-signing-public.pem")
			// #921: check both before writing either. Writing the private key and
			// then failing on an existing public key left a mismatched pair.
			for _, p := range []string{privPath, pubPath} {
				if _, err := os.Lstat(p); err == nil {
					return fmt.Errorf("%s already exists; refusing to overwrite a signing key (move it or use another --out)", p)
				}
			}
			if err := writeNewFile(privPath, privPEM, 0o600); err != nil {
				return err
			}
			if err := writeNewFile(pubPath, pubPEM, 0o644); err != nil {
				_ = os.Remove(privPath) // don't leave half a pair behind
				return err
			}
			pub, _ := fleet.LoadConfigPublicKey(pubPEM)
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"Wrote %s (keep secret) and %s\nKey id: %s\nBake the public key into agents; sign configs with 'ghostship sign-config'.\n",
				privPath, pubPath, fleet.ConfigKeyID(pub))
			return nil
		},
	}
	cmd.Flags().StringVar(&outDir, "out", "", "Directory to write the keypair into (default current directory)")
	return cmd
}

func newGhostshipSignConfigCmd() *cobra.Command {
	var (
		keyPath   string
		outPath   string
		configURL string
		writerID  string
	)
	cmd := &cobra.Command{
		Use:   "sign-config CONFIG_FILE",
		Short: "Sign a ghostship config with an ed25519 private key (#614)",
		Long: `Produce a detached signature over a ghostship config so agents can verify it
came from the operator. The config is validated first — a config with validation
errors is refused, so you never sign a broken config. So is a config with an
unknown key (each is named with its path and line), since the agent would ignore
it: a misspelled exclude_patterns would exclude nothing. So is a config that sets
include_patterns, min_age or recursive on a watch path: the agent doesn't
implement them, and backs up every file under the path whatever they say. So is
one that sets a setting only the legacy ghost-ship daemon reads, such as
s3_config.concurrency, optimization_config or max_concurrent_jobs (#1462; see
'ghostship validate-config' for the list).

The signature is bound to one writer and the control prefix it pulls from
(BASE/fleet/<id>/ in --config-url), so the config verifies only there (#1027): a
copy under another writer's prefix, or in another bucket, is refused. The writer
is --writer-id, else the config's writer_id, else its id.

Writes a signature sidecar (default CONFIG_FILE.sig) that travels with the config.
Bump the config's 'version' field before signing: each rollout is identifiable in
writer heartbeats, and an agent refuses a version lower than the one it runs, or
a different config under the same version. A config with no version is signed
with a warning: once an agent adopts it, its next change needs version: 1.

Example:
  cargoship ghostship sign-config ghost_ship.yaml --key config-signing-private.pem \
    --config-url s3://backups/nas`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, cfg, unknown, err := readGhostshipConfig(args[0])
			if err != nil {
				return fleetConfigFloorRefusal(err, fleetConfigFileWayOn)
			}
			if configURL == "" {
				return fmt.Errorf("%w: --config-url is required: the signature binds the config to its writer and to "+
					"the control prefix the agent pulls it from (#1027); pass the s3://BUCKET/BASE given to 'ghostship init' "+
					"and 'ghostship run --config-url'", ErrUsage)
			}
			bucket, base, err := parseFleetBase(configURL) // #1424, #1611
			if err != nil {
				return fleetURLUsage("--config-url", err)
			}
			id := writerID
			for _, candidate := range []string{cfg.WriterID, cfg.ID} {
				if id == "" {
					id = candidate
				}
			}
			if id == "auto" {
				return fmt.Errorf("%w: --writer-id auto derives an id from the host it runs on; give the writer's own id", ErrUsage)
			}
			if id, err = pipeline.SanitizeWriterID(id); err != nil {
				return fmt.Errorf("%w: the writer to bind the signature to (--writer-id, else the config's writer_id or id): %w", ErrUsage, err)
			}
			control := fleet.ControlLocation(bucket, fleet.ControlPrefix(base, id))
			inert, err := inertKeys(raw, args[0])
			if err != nil {
				return err
			}
			// #1306: never sign a config with a key the agent would ignore. #710,
			// #1462: nor one that sets a key the agent doesn't implement.
			for _, k := range unknown {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "ERROR: %s\n", k)
			}
			for _, k := range inert {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "ERROR: %s\n", k)
			}
			var errCount int
			for _, is := range validateGhostshipConfig(cfg) { // #1650
				if is.Severity == launch.SeverityError {
					errCount++
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "ERROR: %s: %s\n", is.Field, is.Message)
				}
			}
			var refusals []string
			if len(unknown) > 0 {
				refusals = append(refusals, fmt.Sprintf("%d unknown key(s), which the agent would ignore", len(unknown)))
			}
			if len(inert) > 0 {
				refusals = append(refusals, fmt.Sprintf("%d unimplemented key(s) (%s), which the agent would ignore",
					len(inert), fleet.InertKeysSummary(inert)))
			}
			if errCount > 0 {
				refusals = append(refusals, fmt.Sprintf("%d validation error(s)", errCount))
			}
			if len(refusals) > 0 {
				return fmt.Errorf("refusing to sign: %s", strings.Join(refusals, " and "))
			}
			// #1354: a warning, not a refusal. An unversioned config is valid and
			// safe to run; it just can't be changed under the same number (#1337).
			if cfg.Version <= 0 {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARNING: version: the config is unversioned (version %d). An agent that "+
					"adopts it refuses any other config at version %d (#1337), so its next change needs version: %d or above; "+
					"set version: 1 now\n", cfg.Version, cfg.Version, cfg.Version+1)
			}
			privPEM, err := os.ReadFile(keyPath)
			if err != nil {
				return fmt.Errorf("read private key %s: %w", keyPath, err)
			}
			priv, err := fleet.LoadConfigPrivateKey(privPEM)
			if err != nil {
				return err
			}
			sig := fleet.SignBoundConfig(priv, raw, id, control)
			sigData, err := sig.Marshal()
			if err != nil {
				return err
			}
			if outPath == "" {
				outPath = args[0] + ".sig"
			}
			// #nosec G304,G703 -- operator-supplied signature output path on the control
			// machine (CLI arg); writing the sidecar there is the command's purpose.
			if err := os.WriteFile(outPath, append(sigData, '\n'), 0o644); err != nil {
				return fmt.Errorf("write signature %s: %w", outPath, err)
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Wrote signature %s (key id %s, config version %d, bound to writer %q at %s)\n",
				outPath, sig.KeyID, cfg.Version, id, control)
			return nil
		},
	}
	cmd.Flags().StringVar(&keyPath, "key", "", "Path to the ed25519 private key PEM (required)")
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "Write the signature to this path (default CONFIG_FILE.sig)")
	cmd.Flags().StringVar(&configURL, "config-url", "",
		"The fleet's s3://BUCKET/BASE, as given to 'ghostship run --config-url' (required): the signature is bound to BASE/fleet/<id>/")
	cmd.Flags().StringVar(&writerID, "writer-id", "", "Writer to bind the signature to (default: the config's writer_id, else its id)")
	_ = cmd.MarkFlagRequired("key")
	return cmd
}

// iamPolicyDataPrefix is the data prefix `ghostship iam-policy` scopes a writer
// to (#997). A --config-url agent, the one `ghostship init` provisions, writes at
// the bucket-root writers/<id>/ (buildRunPlan, ghostship_init.go), so that is
// the default; the policy used to scope prefix/writers/<id>/ and denied every
// write such an agent made. underBase selects prefix/writers/<id>/, where `sync
// --writer-id` and a flag-mode `ghostship run` write. With no writer id the data
// is the prefix itself. #958 tracks moving config-mode data under the prefix.
func iamPolicyDataPrefix(prefix, writerID string, underBase bool) string {
	if writerID == "" || underBase {
		return pipeline.WriterPrefix(prefix, writerID)
	}
	return pipeline.WriterPrefix("", writerID)
}

// writeNewFile writes data to path with perm, failing if the file already exists
// (never clobbers an existing key). Mirrors pkg/gpg's key-file safety.
func writeNewFile(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", path, err)
	}
	return f.Close()
}

// readGhostshipConfig returns the raw config bytes (needed for signature
// verification, which must hash the exact bytes on disk), the parsed config,
// and the keys in it that no config field reads (#1306).
func readGhostshipConfig(path string) ([]byte, *launch.GhostShipConfig, []fleet.UnknownKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, unknown, err := unmarshalGhostshipConfig(data)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w (%s)", err, path)
	}
	return data, cfg, unknown, nil
}

// fleetConfigWayOn is the way on from the signed fleet config an agent
// pulls, which a release before v0.58.0 wrote (#3166 review round 6):
// floor.ErrBelow's text, the fact alone, gives none, and the one it gave, a
// manifest's, to restore and upload again, doesn't work for a config. The
// baseline an agent saved, and validate-config's --baseline FILE, have
// their own (floorBaseline, baselineReadError).
const fleetConfigWayOn = "add the top-level line `" + floor.Key + ": " + floor.Mark + "` to the config, sign it " +
	"again with `cargoship ghostship sign-config`, and publish it"

// fleetConfigFileWayOn is the way on from a fleet config file a release
// before v0.58.0 wrote, given to validate-config, sign-config or run
// --config (#3166 review round 7): to add the line to it. The command then
// reads it, and sign-config signs it. It was fleetConfigWayOn, a pulled
// config's, whose signing and publishing do nothing for a file that
// validate-config checks as a draft, or that run --config runs with no
// signature and no pull.
const fleetConfigFileWayOn = "add the top-level line `" + floor.Key + ": " + floor.Mark + "` to it"

// fleetConfigFloorRefusal is err, a read of a fleet config, with way, the
// way on from one the format floor refused as for a release before v0.58.0:
// fleetConfigFileWayOn for the file validate-config, sign-config and run
// --config are given, fleetConfigWayOn for a pull's. One of a later
// release's says to upgrade, as err does.
func fleetConfigFloorRefusal(err error, way string) error {
	if errors.Is(err, floor.ErrBelow) {
		return floor.WithWay(err, way)
	}
	return err
}

// unmarshalGhostshipConfig YAML-decodes raw config bytes (from a file or an S3
// pull) and returns the keys in them that no config field reads. yaml.v3
// drops those silently, so a misspelled key was ignored without a word: an
// exclude_pattern meant to keep .ssh out of a backup excluded nothing
// (#1306). Each caller decides what an unknown key costs: sign-config and
// --strict refuse the config, the rest warn.
func unmarshalGhostshipConfig(raw []byte) (*launch.GhostShipConfig, []fleet.UnknownKey, error) {
	var cfg launch.GhostShipConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, nil, fmt.Errorf("parse config: %w", err)
	}
	// #3166: one for a release before v0.58.0, which carries no format floor,
	// is refused, wherever it is read: a file, a pull, a baseline.
	if err := floor.Check("fleet config", cfg.FormatFloor); err != nil {
		return nil, nil, err
	}
	unknown, err := fleet.UnknownKeys(raw, &cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("parse config: %w", err)
	}
	return &cfg, unknown, nil
}

// checkUnknownKeys prints a config's unknown keys on w as warnings or, with
// strict, as errors, and then refuses the config. what names the config, e.g.
// "config box.yaml".
func checkUnknownKeys(w io.Writer, what string, unknown []fleet.UnknownKey, strict bool) error {
	if len(unknown) == 0 {
		return nil
	}
	if !strict {
		for _, k := range unknown {
			_, _ = fmt.Fprintf(w, "warning: %s: %s\n", what, k)
		}
		return nil
	}
	for _, k := range unknown {
		_, _ = fmt.Fprintf(w, "config error: %s\n", k)
	}
	return unknownKeysRefusal(what, unknown)
}

// unknownKeysRefusal is the error refusing a config under --strict for its
// unknown keys.
func unknownKeysRefusal(what string, unknown []fleet.UnknownKey) error {
	return fmt.Errorf("refusing %s under --strict: %d unknown key(s), which the agent would ignore (%s)",
		what, len(unknown), fleet.UnknownKeysSummary(unknown))
}

// inertKeys returns the keys the config bytes raw, read from path, sets and no
// ghostship agent acts on: include_patterns, min_age and recursive on a watch
// path (#710), and the settings only the legacy daemon reads (#1462).
func inertKeys(raw []byte, path string) ([]fleet.InertKey, error) {
	inert, err := fleet.InertKeys(raw)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w (%s)", err, path)
	}
	return inert, nil
}

// checkInertKeys prints a config's unimplemented keys (#710, #1462) on w as
// warnings or, with strict, as errors, and then refuses the config, as
// checkUnknownKeys does for unknown keys.
func checkInertKeys(w io.Writer, what string, inert []fleet.InertKey, strict bool) error {
	if len(inert) == 0 {
		return nil
	}
	if !strict {
		for _, k := range inert {
			_, _ = fmt.Fprintf(w, "warning: %s: %s\n", what, k)
		}
		return nil
	}
	for _, k := range inert {
		_, _ = fmt.Fprintf(w, "config error: %s\n", k)
	}
	return inertKeysRefusal(what, inert)
}

// inertKeysRefusal is the error refusing a config under --strict for its
// unimplemented keys (#710, #1462).
func inertKeysRefusal(what string, inert []fleet.InertKey) error {
	return fmt.Errorf("refusing %s under --strict: %d unimplemented key(s), which the agent would ignore (%s)",
		what, len(inert), fleet.InertKeysSummary(inert))
}
