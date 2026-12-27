# Browsing archives

You can explore an upload interactively before restoring anything. CargoShip
offers two ways in: a filesystem-style shell and a full terminal UI. Both read
the manifest, so navigation is instant and no chunks download until you extract a
file. The full flag lists live in the [command reference](/reference/commands/inspect).

Both take the upload's URL as `upload` prints it:
`s3://BUCKET/PREFIX/uploads/UPLOAD_ID`, or `s3://BUCKET/uploads/UPLOAD_ID` at the
root of a bucket. A URL without `uploads/UPLOAD_ID` is a usage error (exit 2).

Since v0.51.0 both refuse to read data through a plaintext manifest that isn't
stored under the KMS key of the data, since it may have replaced an encrypted
one: `browse` restores nothing, and the shell's `get`, `cat` and `head` fail.
Find out how it got there, then pass `--trust-plaintext-manifest` if it's
genuine (see [Recovery](/reference/recovery#a-restore-refuses-the-manifest-as-not-trusted)).
Both also refuse an upload copied or moved from another upload ID, unless
`--allow-relocated` is given (`shell` has the flag since v0.52.0).

## Shell

`cargoship shell` opens an interactive prompt against an archive. It behaves like
a tiny Unix shell over the manifest:

```bash
cargoship shell s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718
```

Commands available at the prompt:

| Command | What it does |
|---------|--------------|
| `ls [path]` | List files and directories |
| `cd DIR` / `pwd` | Change / print the current directory |
| `cat FILE` | Stream a file's contents to stdout (on a terminal, its control characters show as escapes) |
| `head FILE [n]` | Print the first `n` lines (default 10), as `cat` does |
| `stat FILE` | Show size, hash, chunk, DVC stage, Git commit |
| `find PATTERN` | Glob search (e.g. `*.csv`, `data/*.parquet`) |
| `stage list` | List all DVC pipeline stages and their file counts |
| `stage NAME` | List files belonging to a DVC stage |
| `get [-f] FILE [dst]` | Extract a single file into `dst` (default: current directory), at its relative path; `-f` replaces an existing file |
| `help` | Show the command list |
| `exit` / `quit` | Leave the shell |

Since v0.55.0 ([#2815](https://github.com/scttfrdmn/cargoship/issues/2815)),
`cat` and `head` on a terminal show a file's control characters as escapes,
such as `\x1b` and `\r`, so `cat` shows a CRLF file's lines ending in `\r`.
A file anyone who may store objects under the prefix planted could otherwise
clear your screen or draw a prompt. Piped or redirected, they write the
file's bytes as they are. `get` downloads the file as it is. Since v0.56.0
([#2879](https://github.com/scttfrdmn/cargoship/issues/2879)), `ls`, `find`,
`stage` and `stat` on a terminal show a newline or a tab in a name as `\n` or
`\t`, so a name can't start a row that passes for another file.

A short session looks like this:

```
CargoShip Archive Shell  —  type 'help' for commands, 'exit' to quit.

archive:/> ls
  sub/
  a.txt                                            6 B  [hash:b1946ac9…]
  run.sh                                          18 B  [hash:46bbbe8a…]
archive:/> stat sub/b.txt
  Path:      sub/b.txt
  Size:      7 B
  Modified:  2026-11-30 20:37:52
  Hash:      59d0d19fc45ca69230d858f60a5557f8
  Chunk:     archives/uploads/20260721-a1b2c3d4e5f60718/files/sub/b.txt
archive:/> get sub/b.txt ./got
✅ Restored → got/sub/b.txt
archive:/> exit
Goodbye.
```

`Hash` is the file's MD5. Paths in the shell are relative to the uploaded
directory: each is the path `restore` writes the file at. That includes an
archive written on Windows before v0.45.0, whose manifest records `\`-separated
paths. Since v0.52.0 the shell and `restore` show such an archive as its
directory tree, whatever root it records: absolute (`C:\data`), UNC, or
relative (`.\data`, `data`, `.`, or none). Before that, on macOS and Linux the
shell showed flat names holding the whole Windows path, `cat` and `head`
couldn't open them, and `get` reported the wrong location. `restore` wrote a
relative root's files as flat names too. Like `restore`, `get` refuses to
replace an existing file unless you pass `-f`. Like `download`, it refuses a
file outside the version's source root, of a chain uploaded from more than one
directory, unless you pass `--allow-mixed-roots` (`get --allow-mixed-roots
FILE`, since v0.54.0,
[#2302](https://github.com/scttfrdmn/cargoship/issues/2302); see
[Integrity: verified as it restores](/guides/restoring#integrity-verified-as-it-restores)).
`cat` and `head` refuse such a file too, since what they show may be a copy a
newer version replaced: `cat --allow-mixed-roots FILE` shows it anyway (since
v0.54.0, [#2366](https://github.com/scttfrdmn/cargoship/issues/2366)).

Ctrl-C (`SIGINT`) or `SIGTERM` during a `get` stops it, as it stops a
`restore` ([Stopping a restore](/guides/restoring#stopping-a-restore)), since
v0.55.0 ([#2661](https://github.com/scttfrdmn/cargoship/issues/2661)). The
temporary file of the file it was writing is removed, and the shell ends.
`cargoship shell` then exits as the `get` did: `130` or `143` when the signal
stopped it, `1` when it failed on its own (the warning says the signal came),
and `0` when it had finished. To finish, open the shell again and run the same
`get`. Before, the signal killed the shell and left the file `get` was writing
as a `.cargoship-restore-<hex>.tmp` file at its destination. A signal during a
`cat` or a `head` stops it the same way, as it reads the file or as it prints
it, and the shell exits `130` or `143`. The `cargoship-cat-*` or
`cargoship-head-*` directory it read the file into, in the system's
temporary directory, is removed. Before, the signal killed the shell and left
that directory with the file in it. Elsewhere in the shell, a signal ends it
at once, as before.

Since v0.56.0 ([#2878](https://github.com/scttfrdmn/cargoship/issues/2878)),
a `cat` or a `head` whose read or write fails with no signal says so
(`head: data/a.json: …`), and the shell goes on. Before, it printed nothing.
`head` shows a line of any length. Before, a first line over 64 KiB, as
minified JSON or a binary file can hold, printed nothing.

The shell splits a command line into words as a POSIX shell does, so a path
with a space can be named (since v0.54.0,
[#2366](https://github.com/scttfrdmn/cargoship/issues/2366); before, it split
on white space alone). Quote it, `cat "my file.txt"` or `cat 'my file.txt'`, or
put a backslash before the space, `cat my\ file.txt`. A name is looked up as
written, so one that begins or ends with a space is named quoted too
(`cat " lead.txt"`, `cat 'trail.txt '`). Inside double quotes,
`\"` and `\\` stand for `"` and `\`; inside single quotes nothing is special.
Outside quotes a backslash keeps the next character as written, so a name with
a backslash in it is written `\\` or quoted. Nothing is expanded: no variables,
`~` or globs (`find` matches its own pattern). An unterminated quote, or a line
that ends in a backslash, is refused, and the command isn't run. Any Unicode
space, a pasted no-break space too, separates words. The generic REPL,
`cargoship shell` with no URL, splits its lines the same way
(`upload "my data" s3://bucket/prefix`).

On Windows a backslash is a path separator, so it is kept as written, outside
quotes and in them: `get a.txt C:\dest`, `upload \\nas\share\data s3://…`. Put a
path with a space in quotes there, as `my\ file.txt` names `my\` and
`file.txt`. A backslash escapes only a double quote, as Windows programs read
their arguments: `\"` is a quote in the word, so a quoted path that ends with a
backslash is written with two, `"C:\my dir\\"`.

Flags: `-r`/`--region` (default: `AWS_REGION` or the profile, else the bucket's region) and `--cache-gb` to size the LRU
chunk cache (default 10 GB, which `0` also means). Below 0, or above 8589934591 (the
most GB whose size in bytes fits in 64 bits), is a usage error, exit `2`, on `shell`
(with or without an S3 URL), `browse`, `restore` and `restore jobs download`; before
v0.52.0 it became the default. Only the shell keeps a cache: its later commands
read the chunks an earlier one downloaded. On `browse`, `restore` and `restore jobs
download` the flag is deprecated and has no effect. Each restores in one pass, which
reads each chunk once, and keeps no chunk in memory once its files are written;
before v0.52.0 they kept every chunk they read, up to `--cache-gb`. Called without
an S3 URL, `cargoship shell` starts the generic CargoShip REPL instead of an
archive shell.

## Browse (TUI)

`cargoship browse` opens a full-screen terminal UI to navigate the file list,
select files, search, filter by DVC stage or Git commit, and confirm a restore:

```bash
cargoship browse s3://my-bucket/archives/uploads/20260721-a1b2c3d4e5f60718 ./restored
```

Keyboard controls:

| Key | Action |
|-----|--------|
| `↑` / `↓` | Move through the file list |
| `space` | Toggle selection on the highlighted file |
| `enter` | Confirm restore of selected files |
| `/` | Incremental search |
| `d` | Cycle the DVC-stage filter |
| `g` | Cycle the Git-commit filter |
| `a` | Select all visible files |
| `c` | Clear the selection |
| `q` / `ctrl+c` | Quit without restoring |

The output directory, when given, pre-fills the destination prompt. After you
confirm, the browser closes and `browse` restores the selection once, with the
same existing-file handling as `restore` (`--overwrite`, `--skip-existing`).
From then on, Ctrl-C (`SIGINT`) or `SIGTERM` stops the restore as it stops
`restore` ([Stopping a restore](/guides/restoring#stopping-a-restore)), since
v0.55.0 ([#2661](https://github.com/scttfrdmn/cargoship/issues/2661)). The
files it finished are kept, the temporary files of those it was writing are
removed, and it exits `130` or `143`. To finish, run the same `browse` command
again and select the files again, with `--skip-existing` unless it had
`--overwrite` or `--skip-existing`, as the error says. Before, the signal
killed it and left the file it was writing as a `.cargoship-restore-<hex>.tmp`
file.

Because `browse` restores, it supports the same Glacier options as
[`restore`](/guides/restoring#glacier) — retrieval works even when files are in
Glacier or Deep Archive. Without `--wait`, a selection that is still archived exits
`75` with a saved job, as `restore` does:


```bash
# Restore from Glacier, standard tier, wait for the thaw
cargoship browse s3://my-bucket/.../20260721-a1b2c3d4e5f60718 --tier standard --wait
```

- `--tier` — `expedited` (not for DEEP_ARCHIVE), `standard` (default), `bulk`.
- `--overwrite` / `--skip-existing` — as for `restore`; without either, a restore
  that would replace a file is refused.
- `--allow-mixed-roots` — restore a selection that holds files outside the
  version's source root, of a chain uploaded from more than one directory.
  Without it, such a selection is refused before anything is restored or
  retrieved, as `download` refuses it; a selection under the root gets a
  warning only (since v0.54.0,
  [#2302](https://github.com/scttfrdmn/cargoship/issues/2302)).
- `--dataset-id` with `--version N` or `--as-of YYYY-MM-DD` — browse a version of a
  `sync` dataset; `S3_URL` is then the bucket and prefix (see
  [Restoring a dataset version](/guides/restoring#restoring-a-dataset-version)).
- `--wait` — block until the Glacier thaw completes, then download.
- `--restore-days` — days to keep the restored copy (default 7; 1 or more).
- `--max-restore-cost` — abort if the estimated retrieval cost exceeds this USD limit.
  Leave it out for no cap; a value must be more than 0, and finite (`0` turned the cap
  off before v0.52.0, and is now a usage error, exit `2`, as in `restore`).
  The check runs before any retrieval is requested, against the net cost after your
  [contract pricing](/guides/cost/pricing#contract-pricing). The summary after the
  restore also estimates the
  [data transfer out](/guides/restoring#glacier) of what it downloaded.
- `-r`/`--region` — as for `shell`. `--cache-gb` is deprecated here and has no
  effect: a restore keeps no chunk in memory once its files are written.

## Which one to use

- **`shell`** — scripting-adjacent, precise: inspect metadata, `cat`/`head` to
  peek at contents, and `get` individual files. Best when you know roughly what
  you're after.
- **`browse`** — visual, multi-select: skim a large file list, filter by
  stage/commit, and restore a batch in one confirm. Best for exploratory picks.

## Best practices

::: tip
- **Browse before a big restore** to select exactly the files you need and avoid
  paying to retrieve chunks you'll discard.
- **Set `--max-restore-cost`** in `browse` when the archive may be in Glacier —
  it's your guard against a costly accidental thaw.
- **Bump the shell's `--cache-gb`** for large archives so repeated `cat`/`get`
  calls reuse already-downloaded chunks.
- **Use `stat` / `stage list`** in the shell to confirm provenance before you
  extract.
:::

## See also

- [Restoring files (incl. Glacier)](/guides/restoring).
- [Downloading & extracting](/guides/downloading).
- [Concepts: manifest](/intro/concepts#manifest).
- Reference: [Inspection & retrieval](/reference/commands/inspect).
