# Example 2: Finding files with ManifestQuery

(The directory name is older than the program.)

Builds a `manifest.ManifestQuery` over a manifest and uses it three ways:

- **An exact path**, with `FindFile`: an O(1) map lookup. It prints the file's
  size, time, chunk and the chunk's S3 key.
- **A glob**, with `ListFiles`. The pattern follows `filepath.Match` and is
  tried against the full path, then the base name, so `'*.go'` finds `src/main.go`.
  `*` doesn't cross a `/`, and `**` isn't supported.
- **A directory listing**, for an argument that ends in `/`: the files directly
  under that path prefix.

## Running it

```bash
go run . /path/to/manifest.json.gz /data/project/src/main.go   # exact path
go run . /path/to/manifest.json.gz '*.go'                       # glob
go run . /path/to/manifest.json.gz /data/project/src/           # directory
```

A file's `path` in the manifest is its absolute source path, in `/` form, so
exact paths and directories are given that way. Example 1 prints the first few.

The query API also finds files by content hash, Git commit and DVC stage; see
[Reading archives (Go library)](https://cargoship.app/reference/format/library-api#querying-files).
