# Glossary

Quick alphabetical lookup of CargoShip terms. For the same terms explained in
context, see [Concepts & terminology](/intro/concepts).

<a id="accrual-entry"></a>**Accrual entry** — One record in the
[accrual ledger](#accrual-ledger): one recorded upload's data in one storage
class, with its location, the size S3 stores, the size before compression and
the rate it is priced at. It is open while the data is stored. `delete`,
`dataset prune`, `scuttle`, `ghostship scuttle --purge-data`,
`budget reconcile --apply` and `budget entry close` close it;
`budget entry reattribute` makes its data another project's.

<a id="accrual-ledger"></a>**Accrual ledger** — Since v0.52.0, the
[budget store](#budget-store)'s record of what each upload's data costs for as
long as it stays stored: storage, requests and [early deletions](#early-deletion).
A [cost budget](#cost-budget) is enforced on what it accrued in the
[budget window](#budget-window). An S3 store keeps it under `accrual/`, a local
store in `budgets.accrual.json` beside its file. See
[the accrual ledger](/guides/cost/budgets#the-accrual-ledger).

**Agent** — A running `cargoship ghostship run` process: the unattended backup
loop of one [writer](#writer) in [fleet mode](/enterprise/ghost-ship).

**Archive** — The storage format: chunk objects (or direct-upload objects) plus a
manifest, as specified in the [format spec](/reference/format/). Not a synonym
for upload or dataset.

<a id="baseline"></a>**Baseline** — A fleet agent's saved copy of the last
[signed config](#signed-config) it adopted, with its signature, under
`~/.cargoship/fleet-baseline/` (`--config-baseline-dir`). Every pulled config is
checked against it: no lower `version`, no different config under the same
`version`, no return to the old signature format, and no
[scope expansion](#scope-expansion) unless the new config allows it. It also
keeps the writer's [pins](#pin). `ghostship validate-config --baseline` runs the
same checks before you deploy. See
[signed config](/enterprise/ghost-ship#signed-config-over-s3-pull-mode).

<a id="budget-store"></a>**Budget store** — Where budgets and recorded spend are
kept: `~/.cargoship/budgets.json` by default, or the local path or
`s3://bucket/prefix` that `CARGOSHIP_BUDGET_STORE` or
`cost_control.budget_store_location` names. Machines that should count toward
the same budgets must name the same store; `budget --store` affects only that
one command. See [where budgets are stored](/guides/cost/budgets#where-budgets-are-stored).

<a id="budget-store-mirror"></a>**Budget-store mirror** — A machine's local copy
of an S3 [budget store](#budget-store) and its accrual ledger,
`~/.cargoship/budget-mirrors/<id>/` (under `$XDG_DATA_HOME/cargoship` when that
is set), one for each bucket and prefix. It is written on each save to the store
and read only while S3 can't be. An upload that a cost budget or volume quota
applies to is refused while only the mirror can be read. Before v0.52.0 every S3
store's copy was the default local store's file
([#1776](https://github.com/scttfrdmn/cargoship/issues/1776)).

<a id="budget-window"></a>**Budget window** — The span a
[cost budget](#cost-budget) counts cost over, set with `budget set --period`:
the calendar month (a new budget's), quarter or year that holds now, a fixed
span (`--start` to `--end`, both counted), or lifetime. Every bound is a UTC
midnight. A budget set before v0.52.0 has none, which is lifetime.
`budget status` gives it on its `Window:` line. See
[budget windows](/guides/cost/budgets#budget-windows).

<a id="built-in-price-table"></a>**Built-in price table** — CargoShip's dated
table of AWS prices, used for any price it can't read [live](#live-pricing). Each
price taken from it is named on stderr:
`⚠️  pricing: … priced from CargoShip's built-in table (verified DATE, N days old): REASON`.
See [where the prices come from](/guides/cost/pricing#where-the-prices-come-from).

<a id="carried-forward-totals"></a>**Carried-forward totals** — When the
[budget store](#budget-store) passes 10,000 spend records, the oldest are folded
into one total per project (spend, volume, record count, first and last date).
Totals and burn rates stay the same; only the per-record detail is gone.

<a id="change-of-key"></a>**Change of key** — Since v0.54.0, an encrypted version
sealed under another KMS key than the version it builds on, or than the data at
or below it, down to the next encrypted version
([#2300](https://github.com/scttfrdmn/cargoship/issues/2300), [#2515](https://github.com/scttfrdmn/cargoship/issues/2515)). A move to a new key (`sync --kms-key-id
NEW --encrypt-manifest`, or an alias re-pointed at a new key) looks the same as a
version someone else sealed under their own key. So reads refuse it, naming both
keys, and the writers refuse to build on it, until both keys are
[trusted](#trusted-key) (a writer's own key is) or a [full version](#full-version)
is written under the new key. AWS KMS automatic rotation keeps the key, so it is
no change of key. See
[Encrypted manifests and the key they are sealed under](/project/security#encrypted-manifests-and-the-key-they-are-sealed-under).

**Chunk** — The unit that becomes one S3 object in a chunked upload. The chunker
groups source files into chunks (targeting a size range) and the archiver writes
each as a `tar.zst` object, or a plain `.tar` when most of its files are already
compressed. A chunk holds up to 1,000 files, and a file larger than the chunk
size gets a chunk of its own. (The format can also split a file across chunks,
as [split-file records](/reference/format/split-files), and readers handle them,
but today's upload commands don't split files.) Chunk IDs are unique within an
upload but not necessarily contiguous.

<a id="cleaned-prefix"></a>**Cleaned prefix** — A prefix with an interior `//`,
or a `.` or `..` segment, as `path.Join` cleans it: `x/y` for `x//y`. A direct
upload that a release from v0.31.0 to v0.51.1 made to `s3://b/x//y` stored its
files under `x/y/uploads/<id>/` (in its `files/` from v0.44.0), beside its
manifest under `x//y/uploads/<id>/`. Since v0.52.0 a resume of such an upload
can keep objects there too, and since v0.54.0 a `delete` of one that was
interrupted deletes its files there ([#2568](https://github.com/scttfrdmn/cargoship/issues/2568)). See
[Prefixes with doubled slashes or dot segments](/start/upgrading#v0-54-0-prefixes-with-doubled-slashes-or-dot-segments).

<a id="committed"></a>**Committed** — In a cost budget's refusal, the part of a
term that is storage inside a [minimum storage duration](#minimum-storage-duration).
Deleting the data wouldn't save it, since S3 bills the rest of the minimum
anyway. See [the budget gate](/guides/cost/budgets#the-budget-gate).

<a id="compaction"></a>**Compaction, compacted version** — The manifest
`dataset prune` writes for a [version](#version) it keeps whose parent it
removes: the version merged with the versions it builds on, so it stands alone.
Each merged file stays in the chunk of the upload that stored it, so a
compacted version names its pruned ancestors' objects in their
[upload roots](#upload-root), which hold no manifest. Prune first backs the
version's manifest up to `manifest.json.gz.pre-compact.bak` beside it, and
records on that backup when its check finds the compaction good. Since v0.55.0
a compaction also records itself in the manifest's `compaction` field
([#2659](https://github.com/scttfrdmn/cargoship/issues/2659)). See
[datasets and versions](/guides/inspecting#datasets-and-versions).

<a id="contract-pricing"></a>**Contract pricing** — Your negotiated AWS prices,
set under `cost_control.pricing`: [discounts](#discount),
[price overrides](#price-override) and an [egress waiver](#egress-waiver-gdew).
Every estimate, cost record and budget check is then [net](#net) of them. See
[contract pricing](/guides/cost/pricing#contract-pricing).

<a id="cost-budget"></a>**Cost budget** — A project's, or the
[global ceiling](#global-ceiling)'s, cost limit in USD over its
[budget window](#budget-window), compared on [net](#net). An upload is refused
when what the [accrual ledger](#accrual-ledger) accrued in the window, the data
stored now kept to the window's end, and the upload would together pass it.
Contrast with [volume quota](#volume-quota). An upload that would pass either
limit is refused before it writes anything.

<a id="dataset"></a>**Dataset** — A chain of [versions](#version) of one source directory, made by
repeated `cargoship sync` runs (or `upload --incremental`). Each version records
its predecessor, and restore merges the chain newest-wins. `cargoship dataset …`
lists, diffs and prunes datasets.

**Deep verify** — `cargoship verify --deep`: downloads the stored objects and
re-hashes them against the manifest. Plain `verify` checks only that the manifest
is internally consistent; it reads no data.

**Delta / incremental** — A version that stores only the files that are new or
changed since the previous version, judged by size and modification time.
`sync` is incremental after its first run.

**Direct upload** — The small-upload path: each file is stored as its own,
uncompressed S3 object under `uploads/<id>/files/`, with no chunks or shards.
CargoShip chooses it for up to 1000 files, under 500 MB in total and an average
under 5 MB; `--direct-upload=false` turns it off.

<a id="discount"></a>**Discount** — A `cost_control.pricing.discounts` entry: a
percentage off the [list price](#list-price), optionally only for some storage
classes or parts of the bill. Discounts apply one after another.

**Download** — Pulling files that are already in an immediately-readable storage
class ([`cargoship download`](/guides/downloading)). Contrast with *restore*.

<a id="early-deletion"></a>**Early deletion** — The charge S3 makes for data
deleted before its [minimum storage duration](#minimum-storage-duration) ends:
the rest of the minimum. The [accrual ledger](#accrual-ledger) books it, net,
when an entry is closed early, so deleting young data can raise a
[budget window](#budget-window)'s total. See
[deleting data closes its entries](/guides/cost/budgets#deleting-data-closes-its-entries).

<a id="egress-waiver-gdew"></a>**Egress waiver (GDEW)** — AWS's Global Data Egress
Waiver for qualifying research and education institutions, set with
`cost_control.pricing.egress_waiver`. It changes only the `restore` and `browse`
estimate of data transfer out. AWS applies it at the payer account, as a credit
on the next month's bill. See [GDEW](/guides/cost/pricing#egress-waiver-gdew).

**Execution context** — The mode CargoShip runs in (`local` or `repl`), saved by
`cargoship context switch`, or set for one command with `--context`. See [Execution contexts](/guides/config/contexts).

**File entry** — One record in the manifest for one source file: its path (the
absolute source path, from which restore recreates the tree relative to the
upload's source directory), size, modification time, where it is stored (chunk,
shard and S3 key), and optional hashes and metadata (AI-detected type, DVC
provenance). Manifests are plaintext unless `--encrypt-manifest` is used, so
anyone who can read one sees these paths, including user names in them.

**Fleet** — The writers that share one config-signing key and back up into one
bucket. See [Fleet mode (ghostship)](/enterprise/ghost-ship).

**Fleet base** — The `s3://BUCKET/BASE` a fleet is set up against. It holds each
writer's signed config under `BASE/fleet/<id>/`. An agent started with
`--config-url` writes its data to `writers/<id>/` at the bucket root, not under
the base ([#958](https://github.com/scttfrdmn/cargoship/issues/958)).

<a id="follow-root-symlink"></a>**`follow_root_symlink`** — A fleet `watch_paths`
key. `true` lets an agent back up a watch path that is a symbolic link to a
directory; the agent [pins](#pin) the directory it resolves to. Without it, a
watch path that is a link fails every cycle. See
[a watch path that is a symbolic link](/enterprise/ghost-ship#a-watch-path-that-is-a-symbolic-link).

<a id="format-feature"></a>**Format feature / required feature** — A named part of
the archive format an upload uses, such as `versioning`, `frames`, `direct` or
`encrypted-manifest`, listed in the manifest's `format_features`. Those a reader
must understand to read the upload correctly are also listed in
`required_features`. Since v0.51.0 a reader refuses a manifest that requires a
feature it doesn't know, with "this archive needs a newer cargoship". See
[format features](/reference/format/#format-features).

**Frame** — An independently decodable zstd frame inside a chunk. Chunks are cut
into frames every 16 MiB by default (`--frame-size`), and the manifest's frame
index lets restore fetch one file with a ranged GET.

<a id="full-version"></a>**Full version** — A [version](#version) that builds on
no earlier one: it records every file its scan finds, and a file its scan
doesn't find drops out of the [dataset](#dataset). A dataset's first version is
one, and so is what `sync --force`, or an `upload` without `--incremental`,
stores. A ghostship cycle stores one when it can't build on its last version,
and checks it against the writer's [`.lastscan` anchor](#lastscan-anchor) first.

<a id="global-ceiling"></a>**Global ceiling** — The org-wide cost budget and volume
quota (`budget set --global`), checked for every upload whether or not it has
`--project`. Once a [budget store](#budget-store) exists, every completed upload
and sync counts toward it.

<a id="heartbeat"></a>**Heartbeat** — The status a fleet agent writes after each
backup cycle, `writers/<id>/status.json`: its host, release, config version,
health, sources and last error. `fleet status` and `fleet monitor` read it. See
[monitoring](/enterprise/ghost-ship#monitoring).

<a id="held-as-booked"></a>**Held as booked (`manifest_only`)** — `budget
reconcile`'s code for an upload it can't measure on a run. Its entries are left
as booked, neither cut nor closed, and a warning and the reason say why. For
example, a direct upload before v0.31.0 stored its files outside its
[upload root](#upload-root), or S3 denies the run a listing of a root the
upload may be in. Such an upload is reconciled once the run can measure it. See
[reconciling the ledger with S3](/guides/cost/budgets#reconciling-the-ledger-with-s3).

<a id="held-rooted"></a>**Held rooted** — An upload whose manifest records a
prefix that starts with `/`, such as `/p`, while objects of it are under
`/p/uploads/<id>/` (or the listing there fails). A release before v0.44.0
stored such an upload for `s3://b//p`, and `create upload` before v0.45.0 for
`--prefix /p`. Its `sync` stored one for `s3://b//p/` that records `/p/`,
under `/p//uploads/<id>/`
([#2545](https://github.com/scttfrdmn/cargoship/issues/2545)). Since v0.52.0 the readers restore it, but `dataset prune`
refuses it, and `sync`, `upload --incremental` and a ghostship cycle refused to
build on it ([#2132](https://github.com/scttfrdmn/cargoship/issues/2132)).
Since v0.54.0 `delete` removes it whole, its objects under `/p/uploads/<id>/`
too, and those commands store a [full version](#full-version) in place of a
version built on it, or on a version chained to it, and say why: one re-upload
of the dataset, on which later versions build
([#2141](https://github.com/scttfrdmn/cargoship/issues/2141)). When the
listing there fails, `delete` refuses, and so do those commands, unless S3
refused the listing (`AccessDenied`): then they store the full version too. A
resume of an interrupted `upload --incremental` on such a chain refuses.

<a id="interrupted-upload"></a>**Interrupted upload** — An upload stopped before it
wrote its final manifest (Ctrl-C, a crash, a lost connection). Its chunks and
[partial manifest](#partial-manifest) stay in S3, billed, until it is resumed
(`--resume`, or `cargoship resume`) or deleted. Since v0.51.0 `cargoship delete`
removes one by its URL, once its partial manifest is 5 minutes old. See
[Resuming interrupted uploads](/guides/resuming).

<a id="lastscan-anchor"></a>**`.lastscan` anchor** — A ghostship writer's record
of how many files its cycles found for a watch path,
`~/.cargoship/manifest-cache/<hash>.lastscan`, beside its manifest cache entry
([#1923](https://github.com/scttfrdmn/cargoship/issues/1923)). The anchor is the
count of the writer's last [full version](#full-version), raised by any cycle
that finds more and lowered by the deletions versions record. A full version
more than `max_delete_percent` (50% by default) below it is refused. See
[a full version is checked against the writer's last count](/enterprise/ghost-ship#a-full-version-is-checked-against-the-writer-s-last-count).

<a id="ledger-format-2"></a>**Ledger format 2** — The format v0.54.0 writes an
[accrual ledger](#accrual-ledger) file in once it holds a resumed upload's entry,
an entry in `STANDARD_IA`, `ONEZONE_IA` or `GLACIER_IR` that records its small
objects, or a carried-forward entry re-priced to its ceiling
([#2306](https://github.com/scttfrdmn/cargoship/issues/2306)). Any other file stays format 1. v0.52.0 through v0.53.0
refuse a format-2 file, and every upload a cost budget applies to, so upgrade
every machine that shares a [budget store](#budget-store) together. See
[the accrual ledger](/guides/cost/budgets#the-accrual-ledger).

<a id="left-out"></a>**Left out** — Since v0.53.0, a file the scan found that a
run couldn't store as it was: it vanished, was replaced, or changed on each of
its reads
([#1766](https://github.com/scttfrdmn/cargoship/issues/1766)). The run stores
the rest, writes its manifest without the file, names it on stderr and in
`--json`'s `skipped_files`, and exits `1`. Not the same as
[not scanned](#not-scanned). See
[Files that change during the upload](/intro/data-safety#files-that-change-during-the-upload).

<a id="list-price"></a>**List price** — AWS's published price, read
[live](#live-pricing) or from the [built-in table](#built-in-price-table).
Without [contract pricing](#contract-pricing), every CargoShip figure is at list.

<a id="live-pricing"></a>**Live pricing** — Reading prices from the AWS Price List
API at run time, CargoShip's default. It needs credentials allowed
`pricing:GetProducts`; `cost_control.require_live_pricing` makes the budget gate
refuse an upload it would price otherwise.

**Manifest** — The JSON index of an upload (`manifest.json.gz`, gzip-compressed;
`manifest.encrypted.json.gz` with `--encrypt-manifest`). It maps every file entry
to where it is stored and records totals, compression, encryption, and optional
Git/DVC metadata. The current format is 2.3; since v0.58.0 a manifest without the
[format floor](/reference/format/#format-floor-since-v0-58-0) is refused, whatever its version, and so is a 3.x
manifest. It is the source of truth for all later operations — see
the [manifest schema](/reference/format/manifest).

<a id="minimum-billable-object-size"></a>**Minimum billable object size** — The
size S3 bills a smaller object of some storage classes at: 128 KB in
STANDARD_IA, ONEZONE_IA and GLACIER_IR. INTELLIGENT_TIERING charges its
monitoring fee only on objects of 128 KB or more. Since v0.53.0 the cost
CargoShip records, and its budget gate, bill each object whose size they know
this way ([#2198](https://github.com/scttfrdmn/cargoship/issues/2198)). See
also [minimum storage duration](#minimum-storage-duration).

<a id="minimum-storage-duration"></a>**Minimum storage duration** — The days S3
bills an object of some storage classes for, however soon it is deleted: 30 for
STANDARD_IA and ONEZONE_IA, 90 for GLACIER_IR and GLACIER, 180 for
DEEP_ARCHIVE. See [early deletion](#early-deletion) and [committed](#committed).

<a id="misbalanced"></a>**MISBALANCED** — A `verify --deep` result for a file that
a `balance --execute` of v0.31.0 to v0.51.1 moved after `dataset prune` had
compacted its version: its bytes differ from its checksum, or from its copy in
its original chunk
([#1940](https://github.com/scttfrdmn/cargoship/issues/1940)). Restoring it
restores those bytes. `cargoship balance <version> --repair`, then the same with
`--execute`, points it back at its original chunk when that chunk still holds
its own bytes. Since v0.54.0 `dataset prune`, `delete` and `balance --execute`
refuse a version with one until it is repaired
([#1940](https://github.com/scttfrdmn/cargoship/issues/1940), [#2450](https://github.com/scttfrdmn/cargoship/issues/2450)). See [verifying](/guides/verifying#files-an-old-balance-moved).

<a id="mixed-roots"></a>**Mixed roots** — A version chain whose versions record
different [source roots](#source-root), as an `upload --incremental` of a parent
uploaded from another directory makes. Since v0.52.0 `restore` refuses it, and
`restore`, `list` and `verify` name each root and the versions that record it;
`--allow-mixed-roots` restores it anyway
([#1713](https://github.com/scttfrdmn/cargoship/issues/1713)).

<a id="nested-upload"></a>**Nested upload** — An upload stored inside another
upload's [root](#upload-root), as one to `<prefix>/uploads/<A>/sub` is. Since
v0.55.0 `budget reconcile` counts it in its own entry, when that entry records
its location and the run lists it, and leaves it out of A's
([#2694](https://github.com/scttfrdmn/cargoship/issues/2694)). The record of a
`delete`, `dataset prune`, `scuttle` or `balance --execute` books its objects
to it too, when its entry records that location ([#2687](https://github.com/scttfrdmn/cargoship/issues/2687)). Run
`budget reconcile` as a dry run before its first `--apply` where you have one
([#2729](https://github.com/scttfrdmn/cargoship/issues/2729)). Since v0.56.0
`delete` and `dataset prune` refuse (exit `1`, in a dry run too) when what
they would delete is in, or beside, such a root and the root holds an object
an upload writes there, such as a manifest, a chunk or a file under `files/`
([#2877](https://github.com/scttfrdmn/cargoship/issues/2877),
[#2935](https://github.com/scttfrdmn/cargoship/issues/2935),
[#2964](https://github.com/scttfrdmn/cargoship/issues/2964)). Once the checks
in [Clean up](/start/cleanup#delete-one-upload) show that nothing there is
wanted, `--allow-nested-uploads` deletes it with the outer upload.

<a id="net"></a>**Net** — A price or cost after your
[contract pricing](#contract-pricing). Budgets are enforced on net. Without
contract pricing, net equals [list](#list-price); the **savings** are list less
net.

<a id="not-scanned"></a>**Not scanned** — An entry no upload backs up: a symbolic
link inside the tree, a FIFO, socket or device, or a file deleted while the
scan ran. `--json` counts the links and special files under `skipped`. On its
own, an entry not scanned doesn't change the exit code. Not the same as
[left out](#left-out). See
[What an upload records](/intro/data-safety#what-an-upload-records).

<a id="order-unknown"></a>**ORDER UNKNOWN** — A `verify --deep` warning, exit `0`,
for a file a balance of v0.31.0 to v0.51.1 moved whose balance can't be ordered
against its version's compaction, and that nothing vouches for. Since v0.54.0
`dataset prune`, `delete` and `balance --execute` refuse its version until given
`--accept-unresolved` ([#2432](https://github.com/scttfrdmn/cargoship/issues/2432), [#2450](https://github.com/scttfrdmn/cargoship/issues/2450)). See
[MISBALANCED](#misbalanced).

<a id="orphaned-objects"></a>**Orphaned objects** — Objects under an upload's
`uploads/<id>/` that no manifest describes, left by an upload that failed and
couldn't delete what it stored (often for lack of `s3:DeleteObject`). They are
billed, and no restore reads them. Since v0.51.0 `cargoship delete` removes them
by the upload's URL, keeping any object another upload names. Unfinished
multipart uploads are a different leftover: see
[orphaned multipart uploads](/reference/recovery#orphaned-s3-multipart-uploads).

<a id="outside-object"></a>**Outside object, in no upload root** — An object a
manifest names whose key is in no [upload root](#upload-root), in any spelling
of the prefix and at any depth under it: its key has no `uploads/<segment>/` in
it. A direct upload before v0.31.0 stored its files so, at `<prefix>/<path>`,
and a manifest planted under the prefix can name any object of the bucket.
Since v0.55.0 `delete` and `dataset prune` refuse to delete one, and
`lifecycle tag-existing` keeps it untagged, until `--allow-outside-objects`.
Pass it once you have checked who wrote the manifests
([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted);
[#2653](https://github.com/scttfrdmn/cargoship/issues/2653),
[#2662](https://github.com/scttfrdmn/cargoship/issues/2662),
[#2770](https://github.com/scttfrdmn/cargoship/issues/2770)).

<a id="parent-snapshot"></a>**Parent snapshot** — What an `--incremental` upload
saves, beside its local resume state (`<upload-id>.parent`), of the version it
builds on: that version's manifest and data objects, by ETag. Its resume
compares the version with it, and refuses one that changed or was deleted since
the upload started
([#1625](https://github.com/scttfrdmn/cargoship/issues/1625),
[#1740](https://github.com/scttfrdmn/cargoship/issues/1740)). `resume clean`
removes it with the state. See [resuming](/guides/resuming).

<a id="partial-manifest"></a>**Partial manifest** — The manifest an upload saves while it runs
(`manifest.partial.json.gz`, or `manifest.partial.encrypted.json.gz`), recording
the chunks stored so far so an interrupted upload can be resumed. It is removed
when the upload completes.

<a id="pin"></a>**Pin** — The directory a
[`follow_root_symlink`](#follow-root-symlink) watch path resolved to on the
agent's first cycle, kept in the [baseline](#baseline) as `root_links`. Once the
link points anywhere else, the agent refuses that path, until a config version
that sets `allow_scope_expansion: true` lets it pin afresh. The baseline keeps
the dropped pin as `repin_from` until the next cycle that backs the path up. That
cycle logs a move at WARN: a pin of another directory, or a path that is now a
directory, not a link, which is then pinned to itself, in the baseline's
`dir_pins`, so a link made there later is refused as a move (#2731). An agent
before v0.55.0 ignores `dir_pins`. The move is kept in the baseline as `repins`, and every
heartbeat reports it as `repinned_from`, `repinned_to` and `repinned_at`, with a
warning, until the writer adopts a later config version (#2712).

<a id="pinned-watch-root"></a>**Pinned watch root** — The directory a fleet watch
path is held to. For a path set with `follow_root_symlink`, it is the
directory the link resolved to on the first cycle, its [pin](#pin), and since
v0.53.0 that includes a junction or volume mount point on Windows
([#2205](https://github.com/scttfrdmn/cargoship/issues/2205)). Since v0.53.0
each cycle also checks the watch directory again before its scan, after it and
before its upload, and stores nothing if a link appeared on the path or the
directory was replaced in between
([#2206](https://github.com/scttfrdmn/cargoship/issues/2206)). Since v0.54.0
the directory it records is the one it holds open, and what it stores is read
through that handle ([#2273](https://github.com/scttfrdmn/cargoship/issues/2273)). See
[A watch path that is a symbolic link](/enterprise/ghost-ship#a-watch-path-that-is-a-symbolic-link).

<a id="plaintext-manifest"></a>**Plaintext manifest (trusted, untrusted)** — A
manifest written without `--encrypt-manifest`. Nothing signs it. When the upload's
data is under a KMS key, readers trust a plaintext manifest only if its object is
stored under that key too, as CargoShip has stored it since v0.44.0; one that
isn't is *untrusted*, and since v0.51.0 `restore`, `download`, `browse`, the
archive shell and `verify --deep` refuse it unless `--trust-plaintext-manifest`
is given. See
[Plaintext manifests over KMS-encrypted data](/project/security#plaintext-manifests-over-kms-encrypted-data).

<a id="price-override"></a>**Price override** — A fixed negotiated rate for one
storage class, under `cost_control.pricing.price_overrides`. It replaces the
[list price](#list-price), and no [discount](#discount) applies on top.

**Project** — A cost-tracking label. Assigning `--project ID` on upload or sync
groups spend so you can set [budgets and quotas](/guides/cost/budgets) and
generate per-project [cost reports](/guides/cost/management).

<a id="reconcile"></a>**Reconcile** — `cargoship budget reconcile`: checks the
[accrual ledger](#accrual-ledger)'s open entries against an S3 listing of where
their data is, and with `--apply` corrects them, for data deleted or moved
outside CargoShip, moved to another class by a lifecycle rule, or stored at a
size its record didn't measure
([#1477](https://github.com/scttfrdmn/cargoship/issues/1477)). Without
`--apply` it is a dry run, which writes nothing. See
[reconciling the ledger with S3](/guides/cost/budgets#reconciling-the-ledger-with-s3).

<a id="relocated-copy"></a>**Relocated copy** — An upload copied or moved to another
upload ID: its manifest still records the original ID, and the keys it names are
the original's. Since v0.51.0 commands that read an upload refuse one, and
`--allow-relocated` reads it from its own objects. See
[a copied or moved upload](/guides/inspecting#a-copied-or-moved-upload).

<a id="reservation"></a>**Reservation** — What the budget gate holds for an
upload it let through, so that other gates count the upload before its record
does: its projected cost, and since v0.57.0 its size for a volume quota
([#2880](https://github.com/scttfrdmn/cargoship/issues/2880),
[#2947](https://github.com/scttfrdmn/cargoship/issues/2947)). It is kept in
the budget store, in `accrual/v1/reservations.json` for an S3 store or
`budgets.reservations.json` beside a local `budgets.json`. While its run is
**in flight** it lasts 15 minutes and is renewed every 5, and the upload's
record releases it. A run that stops with data stored that no record counts
**leaves** it, kept and counted for 7 days, and so does one that **stopped
renewing** it holding such data, as a killed run does. A resume of the upload
replaces it, and `cargoship budget release` removes it once that data is
deleted or counted. See
[Uploads in flight](/guides/cost/budgets#uploads-in-flight).

**Restore** — Getting files back out, additionally handling Glacier / Deep Archive
retrieval (a thaw step with retrieval cost) and selection by path (`--file`),
hash, Git commit, DVC stage, or everything (`--all`)
([`cargoship restore`](/guides/restoring)). Contrast with *download*.

<a id="rooted-root"></a>**Rooted root** — An upload's root under a prefix that
starts with `/`: `/PREFIX/uploads/<id>/`, where a release before v0.44.0 stored
an upload to `s3://BUCKET//PREFIX`, or `/PREFIX//uploads/<id>/`, where its `sync`
stored one to `s3://BUCKET//PREFIX/`. For a prefix such as `x//y` it is also
`/x/y/uploads/<id>/`, the root `path.Join` cleans such a prefix to. An upload
whose objects are there is [held rooted](#held-rooted). Since v0.54.0 `delete`
and `scuttle` look there too ([#2141](https://github.com/scttfrdmn/cargoship/issues/2141), [#2545](https://github.com/scttfrdmn/cargoship/issues/2545)), so a role
whose `s3:ListBucket` covers only `PREFIX/*` can be refused.

<a id="savings"></a>**Savings** — [List](#list-price) less [net](#net): what
your contract pricing is worth on a figure.

<a id="scope-expansion"></a>**Scope expansion** — A fleet config change that
widens what a writer reads: a new or broader watch path, fewer excludes,
following a link, or dropping encryption. An agent refuses such a config unless it sets
`allow_scope_expansion: true`; `validate-config --baseline` reports each one as
`WIDENS-SCOPE`.

<a id="seal-key"></a>**Seal key, sealed manifest** — An encrypted manifest
(`--encrypt-manifest`) is sealed: encrypted and authenticated with AES-256-GCM
under a data key that KMS wraps, bound to its upload ID. Its seal key is the KMS
key that unwraps that data key, as KMS reports it. Opening the manifest shows
only that its writer could use that key, so since v0.54.0 readers and writers
judge the seal key against the dataset's (see [change of key](#change-of-key)),
and `info` and `verify` name it: `encrypted (KMS envelope, authenticated as
sealed under arn:aws:kms:…)`. See
[Encrypted manifests and the key they are sealed under](/project/security#encrypted-manifests-and-the-key-they-are-sealed-under).

<a id="settlement"></a>**Settlement** — How the [accrual ledger](#accrual-ledger)
stays bounded. A save of the ledger folds the accrual from before the start of
the previous month (1 March, on 15 April) into each project's digest, day by
day, and drops each entry that was closed in full before then. Totals over
whole UTC days don't change. Since v0.54.0 the project keeps the upload ID and
location of a record it drops, for as long as an entry of that upload is open
([#2587](https://github.com/scttfrdmn/cargoship/issues/2587)).

**Shard** — An S3 key prefix (`shard-0`, `shard-1`, …) that chunks are spread
across. Each shard gets its own upload workers, so the **shard count** mainly sets
upload concurrency (shards × 2 workers × 4 parts in flight). S3's per-prefix
request limits apply only after S3 has scaled a prefix. The count is chosen
[adaptively](/guides/features/sharding) (4–32) or set with `--shard-count`;
`--shard-strategy` (round-robin, hash, size, type, directory) decides which shard
a chunk lands in. Older docs and help call this "CargoHold".

<a id="signed-config"></a>**Signed config** — A fleet writer's config, signed with
the fleet's ed25519 key (`ghostship sign-config`) and pulled by the agent from
`BASE/fleet/<id>/`. The agent refuses a config that doesn't verify against the
public key it was deployed with, or that is bound to another writer, base or
bucket.

<a id="source-root"></a>**Source root** — The directory an upload or
[version](#version) records as its source, the `Source:` that `cargoship info`
shows; its files are recorded by their paths under it. Since v0.52.0
`upload --incremental` and the resumes check it against the version they build
on, and a chain of two is [mixed roots](#mixed-roots)
([#1713](https://github.com/scttfrdmn/cargoship/issues/1713),
[#1827](https://github.com/scttfrdmn/cargoship/issues/1827)).

<a id="source-link"></a>**`source_link`** — The manifest field that records the
symbolic link an upload's source was given as, when the source was a link to a
directory (on Windows, also a junction or a volume mount point, since v0.53.0);
`source_path` is the directory it pointed to. See the
[manifest schema](/reference/format/manifest).

<a id="stale-writer"></a>**Stale writer** — A fleet writer that hasn't checked in
within the stale threshold: `2h` by default (`--threshold`), or twice the cycle
its heartbeat reports when that is longer. `fleet monitor` alerts on it, and
since v0.53.0 `fleet status` shows it as HEALTHY `NO (stale)`, with
`"stale": true` in `--json`
([#2207](https://github.com/scttfrdmn/cargoship/issues/2207)).

**Storage class / tier** — The S3 storage class an object is written with
(STANDARD, INTELLIGENT_TIERING, GLACIER, DEEP_ARCHIVE, …). CargoShip can assign
classes per chunk based on file age with
[tier-aware storage](/guides/features/tiering).

<a id="stored-over"></a>**Stored over** — Since v0.54.0, a plaintext version's
data object that S3 dates after the version's manifest, and that is outside KMS
([#2397](https://github.com/scttfrdmn/cargoship/issues/2397)) or, where the manifest records no KMS key, under a key
the manifest isn't stored under ([#2562](https://github.com/scttfrdmn/cargoship/issues/2562)). Genuine data is stored
before its manifest, so such an object shows nothing of how the version was
stored, and is never taken as evidence of its key. Plain `verify` reports it,
and below an encrypted version it leaves that version [unchecked](#unchecked).

<a id="terminal-safe-output"></a>**Terminal-safe output** — Since v0.55.0, what
the CLI prints, its log and the error a command exits with escape the
characters a terminal acts on: control characters, C1 controls and bidi
overrides. That holds on stderr always, and on stdout when it is a terminal,
`--json` included. Piped or redirected stdout is unchanged. So a key or file
name planted under the prefix can't act on your terminal
([#2815](https://github.com/scttfrdmn/cargoship/issues/2815)).

**Transporter** — The component that sends chunks to S3 (`--transporter basic`,
the default, `optimized`, or `none`).

<a id="trusted-key"></a>**Trusted key** — A KMS key a read or a writer is told to
accept as a [seal key](#seal-key) of its dataset: with `--trust-manifest-key` (a
key ARN or key ID, not an alias; on `dataset prune`, where it is a
[vouch](#vouch) for a change of key, it also takes an alias exactly as a
manifest records it, or `none`), or, for a fleet agent, in its signed config's
`trust_manifest_keys`. A writer's own `--kms-key-id` counts as trusted. A
[change of key](#change-of-key) is trusted only when both keys are
([#2363](https://github.com/scttfrdmn/cargoship/issues/2363), [#2415](https://github.com/scttfrdmn/cargoship/issues/2415), [#2416](https://github.com/scttfrdmn/cargoship/issues/2416)).

<a id="unchecked"></a>**Unchecked** — Since v0.54.0, an encrypted version sealed
over data that can't be checked: a plaintext version below it shows none of its
data (the objects are missing, or S3 refuses their `HEAD`s), a `HEAD` there
fails (a throttle or 5xx the retries didn't outlast, or a network failure), or
the data there was [stored over](#stored-over). No flag can name a key that
isn't shown, so reads refuse it whatever is [trusted](#trusted-key), and the
writers refuse to build on it ([#2515](https://github.com/scttfrdmn/cargoship/issues/2515), [#2541](https://github.com/scttfrdmn/cargoship/issues/2541), [#2569](https://github.com/scttfrdmn/cargoship/issues/2569)).
A writer that S3 refuses those `HEAD`s (403), as it refuses a write-only fleet
writer, can't tell whether the data is there: it builds on the version, judged
by the key its manifest records, and notes that it couldn't check the data
([#2569](https://github.com/scttfrdmn/cargoship/issues/2569)). After a failure S3 may not repeat, run the command again.

<a id="unresolved"></a>**UNRESOLVED** — A `verify --deep` result for a file a
balance of v0.31.0 to v0.51.1 moved that nothing vouches for: it has no
checksum, and no stored chunk holds it with its size and mtime, or two hold it
with different bytes, or a chunk it needs is archived and not restored. It fails
`--deep`, exit `1`, as [MISBALANCED](#misbalanced) does. Since v0.54.0
`dataset prune`, `delete` and `balance --execute` refuse its version until
`balance <version> --repair --execute --accept-unresolved` marks it checked
([#2450](https://github.com/scttfrdmn/cargoship/issues/2450)).

**Upload** — A single run of `cargoship upload` (or one `sync` run). One upload
produces one set of objects and one manifest, grouped under a unique upload ID.

**Upload ID** — The identifier that namespaces everything an upload produces in
S3, under `…/uploads/<upload-id>/`: the UTC date and 16 random hex digits, e.g.
`20261203-9f3a6c2e1b0d4f57` (8 for an upload made before v0.51.0, such as
`20260721-a1b2c3d4`). You pass it, usually inside the `s3://…/uploads/<id>` URL
that `upload` prints, to inspection and restore commands.

<a id="upload-root"></a>**Upload root** — An upload's own `<prefix>/uploads/<id>/`,
where CargoShip has stored every object of an upload since v0.31.0: its
manifests, its chunks and a direct upload's files (at `uploads/<id>/<path>` from
v0.31.0 to v0.43.x, and under `uploads/<id>/files/` from v0.44.0). A version
`dataset prune` [compacted](#compaction) names its pruned ancestors' objects in
their roots. Since v0.55.0 `delete`, `dataset prune` and
`lifecycle tag-existing` take only the objects they can show are in the naming
upload's roots, with `--allow-outside-objects` also those in no upload root,
and never another upload's ([#2653](https://github.com/scttfrdmn/cargoship/issues/2653),
[#2662](https://github.com/scttfrdmn/cargoship/issues/2662),
[#2770](https://github.com/scttfrdmn/cargoship/issues/2770)). See also
[rooted root](#rooted-root) and [outside object](#outside-object).

<a id="version"></a>**Version** — One upload within a [dataset](#dataset), with a 1-based ordinal.
`restore --dataset-id ID` with `--version N` or `--as-of YYYY-MM-DD` selects one.

<a id="volume-quota"></a>**Volume quota** — A project's, or the
[global ceiling](#global-ceiling)'s, maximum recorded volume in GB, measured
before compression. Contrast with [cost budget](#cost-budget).

<a id="vouch"></a>**Vouch** — To tell a command, for one run, that something it
can't show is genuine. Since v0.55.0 `dataset prune` takes
`--trust-manifest-key` for a [change of key](#change-of-key) the kept versions
don't show ([#2657](https://github.com/scttfrdmn/cargoship/issues/2657));
`--kms-key-id` for the key a compaction is stored under
([#2697](https://github.com/scttfrdmn/cargoship/issues/2697)), and
`--trust-manifest-key` too where that key is one the chain's base doesn't show
([#2752](https://github.com/scttfrdmn/cargoship/issues/2752)). `delete`,
`dataset prune` and `lifecycle tag-existing` take `--allow-outside-objects` as
one for [outside objects](#outside-object). A vouch changes nothing the run
stores, and the next run judges again. Vouch only for what you know: for a
change of key, the refusal names the version's upload ID, so check with
`dataset versions`, or your sync's log, that your own sync wrote it; for
outside objects, find out who wrote the manifests that name them, by
CloudTrail data events against your own record of the uploads
([recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)).
See
[Delete, prune, balance and scuttle](/start/upgrading#v0-55-0-delete-prune-balance-and-scuttle).

<a id="writer"></a>**Writer** — An identity that writes into a shared bucket under its own
`writers/<id>/` key segment, set with `--writer-id` (or a fleet config's
`writer_id`). In fleet mode each writer has its own write-only IAM identity, and
its budget project is its writer ID.

## See also

- [Concepts & terminology](/intro/concepts) — the same terms in context.
- [How CargoShip prices](/guides/cost/pricing) — the pricing terms in context.
- [How it works](/intro/how-it-works).
- [Cheat sheet](/reference/cheatsheet).
