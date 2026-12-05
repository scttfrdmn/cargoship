---
next:
  text: Install
  link: /start/install
---

# Quick Start

Zero to a proven round trip in a few minutes: install, upload, prove the data is
in S3, and get a file back. This page is the whole path on one screen. The pages
that follow it in the sidebar explain each step in full.

## 1. Install

::: code-group

```bash [Homebrew]
brew tap scttfrdmn/tap && brew trust scttfrdmn/tap
brew install scttfrdmn/tap/cargoship
```

```bash [Go]
go install github.com/scttfrdmn/cargoship/cmd/cargoship@latest
```

:::

Verify it's on your PATH:

```bash
cargoship --version
```

More options on the [Install](/start/install) page.

## 2. Point it at AWS

CargoShip uses your standard AWS credentials (same as the AWS CLI). If you can run
`aws s3 ls`, you're ready. If not:

```bash
aws configure   # or set AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY
```

You don't need to set a region. CargoShip uses `--region` if you pass it, then
`AWS_REGION` or your profile's region, and otherwise asks S3 where the bucket is.
See [AWS setup & credentials](/start/aws-setup) for the full order and the minimal
IAM policy.

## 3. Upload a directory

```bash
cargoship upload ./my-data s3://my-bucket/archives/
```

CargoShip scans the directory, packs and compresses it, uploads in parallel, and
ends with a summary and the commands for the next steps:

```
✅ Upload complete!
...
📍 Location:
   S3 URL:            s3://my-bucket/archives
   Manifest:          s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57/manifest.json.gz

💡 Next steps:
   • Verify upload:     cargoship verify s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 --deep
   • View info:         cargoship info s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
   • List files:        cargoship list s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
```

`20261203-9f3a6c2e1b0d4f57` is the **upload ID**: the date plus 16 hex digits
(an upload made before v0.51.0 has 8). The
`s3://…/uploads/<upload-id>` URL is how every later command refers to this
upload, so keep it. `--quiet` prints none of this; in a script, use `--json`,
which prints the ID as `upload_id`. You can also find it later with
`aws s3 ls s3://my-bucket/archives/uploads/`.

::: tip
Not sure what it'll cost first? Run `cargoship estimate ./my-data` before
uploading.
:::

## 4. Prove it's really there

```bash
cargoship info s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
cargoship verify --deep s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57
```

`info` summarises the manifest. `verify --deep` downloads every stored object and
re-hashes it against the checksums recorded at upload, so a pass means the bytes in
S3 are the bytes you uploaded. Plain `verify`, without `--deep`, only checks that
the manifest is consistent and reads none of your data.

## 5. Restore a file back

```bash
cargoship restore s3://my-bucket/archives/uploads/20261203-9f3a6c2e1b0d4f57 ./restored \
  --file path/inside/dataset.txt
```

If that file comes back byte-for-byte, you've proven the full round trip. Restore
never replaces a file silently: if `./restored` already holds it, the restore is
refused until you add `--overwrite` or `--skip-existing`.

## Next

- [Your first upload](/start/first-upload) — the same flow explained line by line.
- [Verify & restore it](/start/verify-and-restore) — integrity and retrieval in depth.
- Pick a [use-case tutorial](/tutorials/) if you have a specific kind of data.
