# FAQ

## What format does CargoShip write?

Open, documented ones. An upload is a set of objects plus a gzip-compressed JSON
manifest that indexes every file:

- **Chunked uploads** pack files into `tar.zst` objects (tar compressed with
  Zstandard), or plain `.tar` when a chunk is mostly already-compressed data.
- **Direct uploads** store each file as its own object, uncompressed. CargoShip
  picks this for small uploads (up to 1000 files, under 500 MB in total, and an
  average under 5 MB).

The [archive layout](/reference/format/archive-layout) and
[manifest schema](/reference/format/manifest) specify both.

## Can I extract my data without CargoShip?

Yes, with standard tools, given an unencrypted manifest and access to its
objects and keys (see [recovering without CargoShip](/reference/format/#recovery-without-cargoship)). The
manifest tells you which object holds which file.

1. Download `manifest.json.gz` and read it with `gunzip -c manifest.json.gz | jq`.
2. Download the chunk that holds your file.
3. Unpack it: `zstd -dc chunk-0.tar.zst | tar -xf -` for a `.tar.zst` chunk, or
   `tar -xf chunk-0.tar` for a plain one. zstd is not preinstalled on macOS:
   `brew install zstd`.

Some cases need more than that:

- **Direct uploads** need no unpacking: each object is the file itself.
- **Large files** aren't split: a file larger than a chunk gets a chunk of its
  own, so it extracts whole. (The format can also describe a file split into
  `<path>.part0`, `<path>.part1`, …, concatenated in order, but the upload
  commands don't write one. See [Split files](/reference/format/split-files).)
- **Paths.** Tar member names are the files' absolute source paths. `tar` strips
  the leading `/`, so the files land under the full original path inside the
  extraction directory.
- **Encrypted manifests** (`manifest.encrypted.json.gz`) need `kms:Decrypt` on the
  key and the envelope format in [Encryption](/reference/format/encryption).

CargoShip makes selective, checksum-verified extraction convenient. With an
unencrypted manifest and access to its objects and keys, it isn't required to
get your data back.

## Is CargoShip a service or a subscription?

Neither. It's a self-contained Go command-line tool (Apache 2.0 licensed) that
runs on your machine and talks directly to your own S3 bucket using your own AWS
credentials. There is no CargoShip server, account, or hosted component in the
data path.

## Does CargoShip delete or modify my source files?

No. An upload only reads your source directory. The one exception is opt-in:
`upload --generate-dvc-files` writes `.dvc` sidecar files, by default into the
source directory (set `--dvc-output-dir` to put them elsewhere).

CargoShip does write small files of its own under `~/.cargoship/`: resume state,
the cost ledger and budget store, caches and history. S3-side deletion happens
only through explicit commands; see
[Destructive operations](/reference/commands/destructive).

## What AWS credentials does it use?

The standard AWS credential chain, the same one the AWS CLI uses: environment
variables, `AWS_PROFILE`, `~/.aws/*`, or an IAM role. If `aws s3 ls` works,
CargoShip works. CargoShip stores no credentials of its own. The region comes from
`--region`, then `AWS_REGION` or your profile, then the config file, then the
bucket's own region. See [AWS setup](/start/aws-setup).

## What S3 permissions do I need?

Read/write on the target bucket, including the multipart actions large uploads
use. The [minimal IAM policy](/start/aws-setup#minimal-iam-policy) lists exactly
what to grant (and which extra permissions Glacier restores and KMS need).

## What happens if an upload is interrupted?

The chunks already stored stay in S3, a partial manifest records them, and a state
file stays in `~/.cargoship/state/`. Re-run the same command with `--resume` to
continue. In a terminal, re-running without `--resume` asks first. In a script
there is no prompt, so a new upload starts and the partial one stays in S3, billed.
Since v0.51.0, `cargoship delete s3://BUCKET/PREFIX/uploads/<upload-id>` removes a
partial upload you won't resume, once it has been stopped for 5 minutes
(`--dry-run` previews it). `--force-restart` ignores the saved state on purpose. See the
[recovery runbook](/reference/recovery#retries-resume-and-what-a-re-run-does).

## Is it safe to retry a failed upload?

Yes, with two things to know:

- **A plain re-run is a new upload.** Each run gets its own upload ID and prefix,
  so it never overwrites an earlier upload, but it stores a second copy. After a
  failed chunk, `upload` deletes what that run stored, so a re-run starts clean.
- **Add `--resume` to a retry loop.** It continues an interrupted upload, and
  starts a new one when there is nothing to resume. If the upload it would
  resume already completed, it does nothing while the source is unchanged since
  that upload, and starts a new upload once the source changes. If it can't
  read the resume state directory, or a state file it can't read may be the
  upload's (none readable was found, the one found completed, or the file was
  saved after it), it exits `1` and uploads nothing (since v0.54.0). See
  [Recovery](/reference/recovery#already-completed-nothing-to-resume).

The AWS SDK retries individual failed requests. CargoShip doesn't retry a chunk
whose stream it has already started sending, because a retry could store only the
remainder; the chunk fails instead
([#901](https://github.com/scttfrdmn/cargoship/issues/901)).

## Why did my nightly job re-upload everything?

The usual causes:

- **`upload` in cron without `--resume`.** Each run is a new, full upload. For a
  directory you back up repeatedly, use [`cargoship sync`](/guides/sync), which
  uploads only new and changed files.
- **`sync` couldn't match the previous version.** It looks for the newest
  manifest with the same **absolute** source path. A moved or remounted source
  directory looks new.
- **`--force`** was passed, which uploads everything on purpose.

Since v0.44.0, a previous manifest that exists but can't be read (a 403, a KMS
denial) makes `sync` fail instead of silently re-uploading everything.

## How do I clean up a partial or unwanted upload?

Preview with `cargoship delete s3://my-bucket/archives/uploads/<upload-id> --dry-run`,
then run it without `--dry-run` to remove that one upload. Incomplete S3 multipart
uploads from a hard crash are listed and aborted with
`aws s3api list-multipart-uploads` and `abort-multipart-upload`. See
[Clean up](/start/cleanup).

## My data is in Glacier / Deep Archive — how do I get it back?

`cargoship restore` handles the thaw:

- **`--tier`** picks the retrieval speed: `standard` (the default; 3–5 hours from
  GLACIER, up to 12 from DEEP_ARCHIVE), `bulk` (5–12 hours, up to 48 from
  DEEP_ARCHIVE), or `expedited` (minutes, GLACIER only).
- **`--wait`** blocks until the objects are ready. Without it, the restore requests
  the retrieval, saves a job and exits `75`; finish it later with
  `cargoship restore jobs download`.
- **`--dry-run`** and **`--max-restore-cost`** show or cap the retrieval cost
  first.

See [Restoring files](/guides/restoring#glacier) and
[Exit codes](/reference/exit-codes).

## Will archives written today still be readable later?

From the [format freeze](/project/maturity#format-freeze) on (planned for v0.59.0, before beta),
yes: every release reads what releases since the freeze wrote. Until then, a
release may refuse data written by an older one; read
[Upgrading](/start/upgrading) before you upgrade. A
manifest from a newer major version is refused with "upgrade cargoship" rather
than misread, and since v0.51.0 so is one that requires a
[format feature](/reference/format/#format-features) the reader doesn't know. Since chunks are plain `tar.zst`, with an unencrypted manifest and access to
its objects and keys you can always fall back to standard tools (see
[recovering without CargoShip](/reference/format/#recovery-without-cargoship)).

## How much memory does it use?

Upload memory is bounded by chunk size × concurrent workers, not by the size of
your dataset, because data streams to S3 without a staging copy on disk. Restore
and `verify --deep` stream chunks too. To cap it, lower `--shard-count` or set
`--memory-limit`.

## Is CargoShip the right tool for a few large files?

Often not. CargoShip's speed advantage comes from packing many small files into
few objects. On a few large files a parallel mover such as `s5cmd` was faster in
our measurement (56 vs 47 MB/s). CargoShip still adds a manifest, `verify --deep`,
selective restore and cost tracking. See
[benchmarks](/reference/benchmarks) and [comparison](/reference/comparison).

## How do I keep costs predictable?

Run `cargoship estimate` before uploading, tag uploads with `--project` and set
[budgets and quotas](/guides/cost/budgets), and choose a
[storage class](/guides/cost/lifecycle) that matches your access pattern. Cold
classes store cheaply but cost more (and take longer) to retrieve. If you have
negotiated prices, set them under
[`cost_control.pricing`](/guides/cost/pricing#contract-pricing) so budgets count
what you pay.

## Why don't CargoShip's costs match my AWS bill?

They're estimates, made from AWS's prices, not read from your bill, and they
leave things out on purpose:

- **Compression.** CargoShip prices the size before compression; S3 bills the
  stored, compressed bytes.
- **Time.** CargoShip records one month's storage for each upload, once. The
  bill charges storage every month you keep it. Since v0.52.0 a cost budget is
  enforced on the accrual ledger, which books every month, in the budget's
  window ([The budget gate](/guides/cost/budgets#the-budget-gate)).
- **Your contract.** Without `cost_control.pricing`, every figure is the list
  price. EDP, PPA and GDEW credits may also land on the payer account, not yours.
- **Everything outside CargoShip:** retrieval and egress, other tools' requests,
  KMS, NAT, and storage you already had.

[How CargoShip prices](/guides/cost/pricing#reconciling-with-your-aws-bill) walks
through reconciling the two.

## What does the `⚠️ pricing: … built-in table` warning mean?

CargoShip couldn't read that price from the AWS Price List, so it used its
built-in table, which is dated (`verified YYYY-MM-DD`). The warning gives the
reason. Most often the credentials aren't allowed `pricing:GetProducts`, or the
run has no credentials or network. Allow `pricing:GetProducts` to price live.
Where there are no credentials, such as a CI job, `estimate --offline-pricing`
prices from the table on purpose (and still says so).
A few prices, such as retrieval and the INTELLIGENT_TIERING monitoring fee,
always come from the table. To have the budget gate refuse an upload rather than
enforce a budget on the table's prices, set `cost_control.require_live_pricing`.
See [where the prices come from](/guides/cost/pricing#where-the-prices-come-from).

## What should a bug report include?

`cargoship --version`, the exact command with secrets removed, what you expected
and what happened, your OS and architecture, and the rough file count and size.
The [tester brief](/project/beta-testing#what-a-useful-report-contains) has
the full list.

## See also

- [Concepts & terminology](/intro/concepts).
- [How it works](/intro/how-it-works).
- [Recovery runbook](/reference/recovery).
- [Troubleshooting](/reference/troubleshooting).
- [Glossary](/reference/glossary).
