# Magika AI file detection

Magika is Google's deep-learning file-type detector. When enabled, CargoShip runs
it during the scan stage to identify content by what a file actually *is* rather
than by its extension — so it recognizes source code in a `.bin`, a misnamed file
with no extension, and 200+ content types that extension matching misses. Better
detection means CargoShip picks a better compression level for each chunk.

Magika is **opt-in** and disabled by default. It requires the Magika CLI on your
PATH:

```bash
pip install magika   # or: pipx install magika
magika --version
```

## Enabling Magika

Turn it on in your CargoShip configuration file:

```yaml
format_floor: v0.58
magika:
  enabled: true          # default: false (opt-in)
  batch_size: 100        # files per Magika invocation
  timeout: "30s"         # per-batch execution timeout
  enable_cache: true     # cache results by path within a run
```

CargoShip discovers the `magika` binary on your PATH automatically. Point at a
specific binary with `binary_path` if it lives outside PATH:

```yaml
format_floor: v0.58
magika:
  enabled: true
  binary_path: /opt/magika/bin/magika
```

All settings live in the [configuration schema](/reference/configuration).

| Setting | Default | Purpose |
|---------|---------|---------|
| `enabled` | `false` | Master switch (opt-in). |
| `binary_path` | *(auto-discover)* | Path to the `magika` binary; empty resolves via PATH. |
| `batch_size` | `100` | Files sent per Magika invocation. |
| `timeout` | `30s` | Per-batch execution timeout. |
| `enable_cache` | `true` | Cache detection results by path. |
| `use_mime_type` | `false` | Also record Magika's MIME type (`magika_mime`) beside the content label. Compression goes by the label either way. |
| `include_scores` | `false` | Retain Magika's confidence scores in results. |

A key under `magika:` that isn't one of these, such as a misspelt `enabeld`,
stops every command with exit `2`, naming the key and its line, as any key
CargoShip doesn't read does; before v0.58.0 each run only named it on stderr
([#3171](https://github.com/scttfrdmn/cargoship/issues/3171)). A value of the wrong
type (`batch_size: lots`), a `timeout` that isn't a duration above zero, or a
negative `batch_size` (`0` is the default) stops every command with exit `2`, as
a config file that can't be parsed does; before v0.57.0 a negative `batch_size`
was taken for the default. Before
v0.51.0 such a value turned detection off without a word, and a misspelt key
went unreported. The booleans take `true` or `false`, unquoted (`yes`/`no` and
`on`/`off` read the same), as the config file's other boolean keys do: a quoted
`"true"` or a `1` stops every command with exit `2`. In v0.55.0 either one
turned detection on, and `yes`, `on` or `off` stopped every command
([#2889](https://github.com/scttfrdmn/cargoship/issues/2889)).

## How detection drives compression

CargoShip batches scanned files, runs `magika --json` over each batch, and stores
the detected content label with the file. The compression selector then maps that
label to a content class. A chunk's level comes from the class that holds most of
its bytes:

| Detected content | Class | zstd level |
|------------------|-------|-------------|
| `python`, `go`, `javascript`, `json`, `yaml`, `sql`, ... | Code | 9 |
| `txt`, `markdown`, `csv`, `log`, `toml`, ... | Text | 6 |
| `pdf`, `docx`, `xlsx`, `epub`, ... | Document | 6 |
| `jpeg`, `png`, `webp`, `heic`, ... | Image | 1 |
| `mp4`, `mp3`, and other media / archives | Media / Archive | 1 |

Detection identifies content that extensions miss — code inside a `.bin`, or a
file with no extension at all — so the level fits what the chunk actually holds.
Magika doesn't change the separate decision to store a chunk as plain `.tar`
because most of its files are already compressed: that one goes by file
extension. See [Compression](/guides/features/compression) for both steps.


::: info Graceful fallback
Magika never blocks an upload. If the binary is missing, fails, or times out,
CargoShip logs a warning and falls back to extension-based detection — uploads
always work either way.
:::

Magika opens each file it is given itself, by its path. Since v0.52.0 a file the
upload's own read would refuse isn't handed to it: a link or a FIFO put in its
place since the scan, or another file renamed over it. Such a file keeps
extension-based detection, and the upload refuses to read it as before. The
check comes just before Magika runs, so a swap in the moment between the two
isn't caught: Magika then reports the other file's content type, though never
its bytes ([#1755](https://github.com/scttfrdmn/cargoship/issues/1755)).

## See also

- [Compression & content-aware](/guides/features/compression).
- [Concepts: file entry](/intro/concepts#file-entry) — where the detected type is stored.
- Reference: [Compression format](/reference/format/compression).
- Reference: [Configuration schema](/reference/configuration).
