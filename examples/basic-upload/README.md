# Basic upload with the `pkg/aws/s3` Transporter

A small program that uploads one generated object to S3 with CargoShip's
`Transporter`, then checks it with `Exists` and `GetObjectInfo`. It shows the
library API, not the `cargoship` CLI: it doesn't chunk, compress or write a
manifest. For that, use `cargoship upload`.

## Running it

The example is a package in the root module, so there is no `go.mod` here and
nothing to initialise. From the root of a clone:

```bash
go run ./examples/basic-upload -bucket my-bucket
go run ./examples/basic-upload -bucket my-bucket -key my-file.dat -size 10240
go run ./examples/basic-upload -bucket my-bucket -profile production -region us-east-1
```

It writes a real object, in INTELLIGENT_TIERING, to a bucket you can write to,
with your AWS credentials. Delete the object afterwards.

| Flag | Meaning | Default |
|------|---------|---------|
| `-bucket` | Bucket to write to (required) | |
| `-key` | Object key | `test-upload.dat` |
| `-size` | Object size in KB | `1024` |
| `-profile` | AWS profile | the default chain |
| `-region` | AWS region | `us-west-2` |

`go build ./...` from the root builds it, as part of the module. Don't commit
the binary that `go build` writes here; it is in `.gitignore`.

## The API

```go
cfg, err := config.LoadDefaultConfig(ctx)
if err != nil {
	return fmt.Errorf("load AWS config: %w", err)
}
t := cargos3.NewTransporter(s3.NewFromConfig(cfg), cargoconfig.S3Config{
	Bucket:             bucket,
	StorageClass:       cargoconfig.StorageClassIntelligentTiering,
	MultipartChunkSize: 10 * 1024 * 1024, // part size
	Concurrency:        4,                // parts in flight
})

res, err := t.Upload(ctx, cargos3.Archive{
	Key:    key,
	Reader: bytes.NewReader(data),
	Size:   int64(len(data)),
})
if err != nil {
	return fmt.Errorf("upload %s: %w", key, err)
}
fmt.Println(res.Location, res.ETag, res.StorageClass, res.Duration, res.Throughput)

ok, err := t.Exists(ctx, key)          // HeadObject; false when not found
info, err := t.GetObjectInfo(ctx, key) // the *s3.HeadObjectOutput
```

Reuse one `Transporter` for many uploads.

### Settings it reads

- **`MultipartChunkSize` and `Concurrency`** set the transfer manager's part
  size and the number of parts in flight.
- **`MultipartThreshold`** is the object size at which an upload goes
  multipart; 0 keeps the transfer manager's default (16 MiB). Before v0.51.0
  it wasn't read.
- **`KMSKeyID`** stores the object SSE-KMS under that key.
- **`StorageClass`** is the default class.

`UseTransferAcceleration` isn't supported: `S3Config.Validate` refuses `true`.
S3 Transfer Acceleration bills extra per GB and needs the bucket set up for it.
To use it anyway, set `UseAccelerate` on the S3 client's options.

### Choosing a storage class

`Upload` picks each object's class in this order:

1. `Archive.StorageClass`, when it is set;
2. the config's `StorageClass`, when the archive sets neither `AccessPattern`
   nor `RetentionDays`;
3. otherwise, a rule on those two fields:
   - DEEP_ARCHIVE for `AccessPattern: "archive"` with `RetentionDays` over 365;
   - GLACIER for `RetentionDays` over 90, or `AccessPattern: "rare"`;
   - STANDARD_IA for `AccessPattern: "infrequent"`;
   - INTELLIGENT_TIERING for `"unknown"` or no `AccessPattern`;
   - STANDARD for any other value.

`res.StorageClass` is the class used.

## See also

- [`examples/library-usage`](../library-usage/): reading CargoShip archives,
  meaning manifests and chunks, with `pkg/manifest`.
- [API stability & versioning](https://cargoship.app/project/versioning):
  `pkg/aws/s3` and `pkg/aws/config` are the stable library packages.
- [Reading archives (Go library)](https://cargoship.app/reference/format/library-api).

## License

Part of CargoShip, under the [Apache License 2.0](../../LICENSE).
