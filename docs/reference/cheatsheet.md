# Cheat sheet

A one-page crib of the commands you'll reach for most. Every command links out to
a fuller guide from the [command reference](/reference/). Upload IDs look like
`20261203-9f3a6c2e1b0d4f57` (the date, then 16 hex digits, or 8 for an upload
made before v0.51.0); `upload` prints the full `s3://…/uploads/<id>` URL that the
other commands take.

## Upload

```bash
# Basic upload
cargoship upload ./my-data s3://my-bucket/archives/

# Pick a storage class
cargoship upload ./my-data s3://my-bucket/archives/ --storage-class INTELLIGENT_TIERING

# Pin maximum compression, tag to a project for cost tracking
cargoship upload ./my-data s3://my-bucket/archives/ --compression-level 9 --project genomics-2026

# Scripts and cron: quiet, and resume an interrupted run instead of starting over
cargoship upload ./my-data s3://my-bucket/archives/ --quiet --resume

# Scripts: one JSON result object on stdout (upload_id, manifest_key, counts)
cargoship upload ./my-data s3://my-bucket/archives/ --json
```

## Estimate

```bash
cargoship estimate ./my-data
cargoship estimate ./my-data --storage-class GLACIER_IR --show-comparison
cargoship estimate ./my-data --offline-pricing        # no AWS credentials: the built-in table
cargoship estimate ./my-data --format json
```

## Incremental sync

```bash
cargoship sync ./my-data s3://my-bucket/backups/
cargoship sync ./my-data s3://my-bucket/backups/ --dry-run
cargoship sync ./my-data s3://my-bucket/backups/ --track-deletes
```

## Inspect

```bash
cargoship info    s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
cargoship list    s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 --pattern "*.csv"
cargoship balance s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
cargoship dataset list s3://my-bucket/backups/
```

## Verify

```bash
cargoship verify s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57          # the manifest only
cargoship verify s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 --deep   # re-download & re-hash the data
# exit 0 = passed, 1 = failed, 2 = bad invocation
```

## Download & restore

Restore refuses to replace files that already exist. Restore into an empty
directory, or add `--skip-existing` or `--overwrite`.

```bash
# Download from a readable storage class
cargoship download s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 ./out --pattern "*.log"

# Restore every file (handles Glacier; verifies each file as it writes)
cargoship restore s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 ./out --all

# Restore one file, by its path suffix
cargoship restore s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 ./out --file data/train.csv

# Flatten restored files into ./out by basename (no directory tree)
cargoship restore s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 ./out --file data/train.csv --flatten

# Restore from Glacier, wait for the thaw, cap the cost
cargoship restore s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 ./out \
  --dvc-stage train --tier standard --wait --max-restore-cost 5.00
# without --wait: exit 75 = retrieval requested; finish with `restore jobs download`

# Browse interactively before restoring
cargoship browse s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 ./out
cargoship shell  s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
```

## Resume

```bash
cargoship resume list
cargoship resume 20261203-9f3a6c2e1b0d4f57
cargoship upload ./my-data s3://my-bucket/archives/ --resume          # no prompt
cargoship upload ./my-data s3://my-bucket/archives/ --force-restart   # ignore saved state
```

## Clean up

```bash
cargoship delete s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 --dry-run
cargoship delete s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
cargoship resume clean --completed
```

## Budget & cost

```bash
cargoship budget set genomics-2026 --cost 1000 --volume 500 --period yearly   # USD a calendar year / GB in all; 0 = unlimited
cargoship budget set nsf-grant --cost 90000 --period fixed --start 2026-09-01 --end 2029-08-31   # a grant's dates
# Without --period a new budget's cost is counted per calendar month (UTC)
cargoship budget status genomics-2026
cargoship budget status --global                              # the org-wide ceiling
cargoship budget reconcile genomics-2026 --location s3://my-bucket/archives           # a dry run: what it would change
cargoship budget reconcile genomics-2026 --location s3://my-bucket/archives --apply   # write it
cargoship budget release 20261203-9f3a6c2e1b0d4f57   # a stopped run's reservation, once what it stored is deleted or counted
cargoship cost projects
cargoship cost forecast --model ensemble
cargoship analyze s3://my-bucket
```

Before a `budget release`, check that what the run stored is deleted or
counted, as [uploads in flight](/guides/cost/budgets#uploads-in-flight) says:
a release while it is still stored leaves it counted by no record.

Share one budget store between machines, and price on your contract, in each
machine's `~/.cargoship.yaml`
([contract pricing](/guides/cost/estimate#contract-pricing)):

```yaml
format_floor: v0.58
cost_control:
  budget_store_location: s3://my-bucket/budgets   # or CARGOSHIP_BUDGET_STORE
  pricing:
    discounts:
      - name: EDP
        percent: 8
    egress_waiver:
      program: gdew    # only if your institution is covered
```

## Fleet (ghostship)

```bash
# Control machine, once per fleet: the config-signing key pair
cargoship ghostship config-keygen --out ./keys

# A bundle for one writer (IAM policy, compose.yaml, config skeleton)
cargoship ghostship init s3://my-bucket/nas --writer-id lab-nas-1 \
  --public-key ./keys/config-signing-public.pem --out ./lab-nas-1

# Check a change against the deployed config, then sign it
cargoship ghostship validate-config box.yaml --baseline deployed.yaml
cargoship ghostship sign-config box.yaml --key ./keys/config-signing-private.pem \
  --config-url s3://my-bucket/nas

# Watch the fleet (signed-config agents report at the bucket root)
cargoship fleet status s3://my-bucket
cargoship fleet status s3://my-bucket --json
cargoship fleet monitor s3://my-bucket --once
cargoship fleet lock-status s3://my-bucket
```

## See also

- [Command reference overview](/reference/).
- [Uploading data](/guides/uploading).
- [Destructive operations](/reference/commands/destructive).
- [Glossary](/reference/glossary).
