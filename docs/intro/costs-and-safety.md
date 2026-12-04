# Costs & safety guarantees

CargoShip is built so you can predict what an archive will cost **before** you run
it, and so that destructive actions never happen by accident.

## What you pay for

CargoShip uploads to **your own** AWS account — there's no CargoShip service fee.
Your costs are ordinary AWS costs:

- **Storage** — per GB-month, varying by [storage class](/guides/cost/lifecycle).
  Compression reduces this; colder classes (Glacier, Deep Archive) cost far less
  to store but more to retrieve.
- **Requests** — PUT on upload, GET on restore and on `verify --deep`. Packing many
  files into chunks keeps request counts low.
- **Retrieval** — Glacier and Deep Archive restores add a per-GB retrieval charge
  and a thaw delay.
- **Data transfer out** — restoring to a machine outside AWS, or in another region,
  is billed per GB. Off EC2 this is usually the largest part of a restore's cost.
  Uploading into S3 is free.

Less obvious charges:

- **Minimum storage durations.** STANDARD_IA and ONEZONE_IA bill at least 30 days,
  GLACIER_IR and GLACIER 90 days, DEEP_ARCHIVE 180 days, so deleting earlier still
  costs the remainder.
- **Per-object minimums.** STANDARD_IA, ONEZONE_IA and GLACIER_IR bill every object
  as at least 128 KB. GLACIER and DEEP_ARCHIVE add about 40 KB of index data per
  object, part of it billed at the STANDARD rate. Packing small files into chunks
  is what keeps these from dominating; a [direct upload](/intro/concepts#direct-upload)
  stores one object per file.
- **INTELLIGENT_TIERING** charges a small monthly monitoring fee per object of
  128 KB or more.
- **KMS requests.** With `--kms-key-id`, S3 calls KMS for objects it writes and
  reads, and KMS bills per request (S3 Bucket Keys reduce this).
- **NAT gateways.** From a private subnet without an S3 gateway endpoint, every
  uploaded byte pays NAT processing. See [Running on EC2](/guides/features/ec2).
- **Leftovers.** Parts of a killed multipart upload, and old object versions on a
  versioned bucket, are billed until something removes them; see
  [What is and isn't backed up](/intro/data-safety#what-cargoship-does-not-guarantee).

Estimate storage and request cost up front:

```bash
cargoship estimate ./my-data --show-comparison
```

`estimate` prices the **uncompressed** size in every storage class. It doesn't
model compression (so the real bill is usually lower), retrieval, data transfer
out, KMS, NAT, per-object minimums or monitoring fees. See
[Estimating costs](/guides/cost/estimate), and set guardrails with
[budgets & volume quotas](/guides/cost/budgets). Where CargoShip's prices come
from, and what it leaves out, is on [How CargoShip prices](/guides/cost/pricing).

::: info Research institutions (EDP, PPA, GDEW)
- **Every CargoShip figure is AWS's list price** unless you set your contract
  pricing under [`cost_control.pricing`](/guides/cost/pricing#contract-pricing).
  Leaving it unset budgets conservatively.
- **An EDP or PPA** goes under `discounts` or `price_overrides`; budgets are then
  enforced on the net figure.
- **GDEW changes only the restore and browse "Data transfer out" estimate,**
  because budgets never count egress or retrieval. AWS applies the waiver at the
  payer account, as a credit on the next month's bill.
- **Ask your cloud office** for the percentages. CargoShip can't check them.

See [research institutions](/guides/cost/pricing#research-institutions-edp-ppa-gdew).
:::

## Safety guarantees

- **Your source is only read.** Uploading never modifies or deletes source files.
  The one exception is `upload --generate-dvc-files`, which writes `.dvc` files into
  the source directory unless you pass `--dvc-output-dir`.
- **Integrity is verifiable.** By default every upload records a SHA-256 for each
  chunk and each file. [`cargoship verify --deep`](/guides/verifying) re-downloads
  the stored bytes and re-hashes them to prove the archive still matches, and
  [restore checks each file as it writes it](/guides/restoring), so it doesn't hand
  back corrupt data. Uploads made with `--no-file-checksums`, restores run with
  `--no-verify`, and some manifests from old releases check less. See the
  [Integrity model](/project/integrity) for the exact, bounded claim.
- **Releases are tested against real S3.** Every release tag runs a verification
  suite against real S3, and its report is attached to the release shortly after
  it is published. A failing run is recorded, not hidden, but it doesn't block the
  release; see [Verification reports](/project/verification-reports).
- **Destructive commands ask first.** `delete` and `scuttle` prompt before acting
  and support `--dry-run` to preview.

What a backup includes and leaves out (symbolic links, ownership, empty
directories, and more), and what each `verify` mode proves, is on
[What is and isn't backed up](/intro/data-safety).

::: danger Commands that remove data
These can't be undone:

- [`cargoship delete`](/reference/commands/destructive) removes one upload. It
  refuses while another version or upload depends on it.
- [`cargoship scuttle`](/reference/commands/destructive) deletes **every object**
  under a prefix, or in the whole bucket, CargoShip's or not (typed confirmation).
- `cargoship dataset prune` deletes old versions of a dataset.
- `cargoship ghostship scuttle --purge-data` deletes a fleet writer's data and
  config.
- `cargoship balance --execute` deletes the chunks it has rewritten, and
  `cargoship migrate --delete-original` deletes the archive it migrated.
- `cargoship lifecycle --template compliance-retention` adds a rule that deletes
  everything under the prefix after 7 years.
- `cargoship restore --overwrite` replaces local files.

`delete`, `scuttle`, `dataset prune`, `balance` and `migrate` support `--dry-run`;
run it first. `delete --yes` skips the prompt but none of the safety checks;
`scuttle --force` skips every confirmation, so reserve it for automation you trust.
:::

## Opt-in features that touch external services

Some capabilities are off by default because they need credentials or extra
setup:

- **Alerts** (email/SMTP, Slack, webhooks, CloudWatch) send nothing until you
  [configure a channel](/guides/cost/alerts).
- **Magika AI detection** needs a separate `pip install magika`; without it,
  CargoShip falls back to extension-based detection.
- **KMS encryption** requires a key you control.

## Next

- [Quick Start](/start/quickstart) — a safe, self-contained first run.
- [What is and isn't backed up](/intro/data-safety) — the limits of a backup.
- [Estimating costs](/guides/cost/estimate) — model spend before uploading.
- [How CargoShip prices](/guides/cost/pricing) — list, net and contract pricing.
