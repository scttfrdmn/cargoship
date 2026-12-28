## cargoship shell

Navigate a CargoShip archive or start an interactive shell

### Synopsis

When called with an S3 URL, opens an interactive filesystem shell for
browsing and inspecting a CargoShip archive without downloading files.

  cargoship shell s3://my-bucket/uploads/20261201-a1b2c3d4e5f60718

When called without arguments, starts the generic CargoShip REPL.

Archive shell commands:
  ls [path]         List files and directories
  cd &lt;dir&gt;          Change current directory
  pwd               Print current directory
  cat &lt;file&gt;        Stream file content to stdout
  head &lt;file&gt; [n]   Print first n lines (default 10)
  stat &lt;file&gt;       Show file metadata (size, hash, chunk, DVC stage, git commit)
  find &lt;pattern&gt;    Find files by glob pattern (e.g. *.csv, data/*.parquet)
  stage list        List all DVC pipeline stages and their file counts
  stage &lt;name&gt;      List files belonging to a DVC stage
  get [-f] &lt;file&gt; [dst]  Extract file to a local path (default: current directory; -f replaces an existing file)
  help              Show this help
  exit / quit       Exit the shell

A plaintext manifest beside data stored under a KMS key must itself be stored
under that key, as CargoShip has stored it since v0.44.0. One stored without it
may have replaced an encrypted manifest (--encrypt-manifest), so cat, head and
get read nothing through it; --trust-plaintext-manifest accepts one you know
is genuine. One written before v0.44.0 gets a warning.

An upload copied or moved here, whose manifest records another upload ID, is
refused unless --allow-relocated is given; then it is read from its own
objects, as restore, browse and download read it.

A version whose chain's versions were uploaded from different source
directories, or a compacted chain of them, lists the older directories' files
under their whole path, with a file a newer version replaced among them. get
refuses such a file, as download does, unless it is given
--allow-mixed-roots: get --allow-mixed-roots &lt;file&gt; [dst]. So do cat and head
(cat --allow-mixed-roots &lt;file&gt;).

A command line, in the archive shell and the generic REPL, is split into
words as a POSIX shell splits it: quote a path that holds a space
("my file.txt" or 'my file.txt'), or put a backslash before the space
(my\ file.txt). A name that begins or ends with a space is named quoted too
(" lead.txt"). Inside double quotes, \" and \\ stand for " and \; inside
single quotes, nothing is special. Nothing is expanded: no variables, ~ or
globs (find matches its pattern itself). Any Unicode space separates words.

On Windows a backslash is a path separator, kept as written outside quotes
and in them (get a.txt C:\dest, upload \\nas\share\data ...), so put a
path with a space in quotes. It escapes only a double quote, as Windows
programs read their arguments: \" is a quote in the word, so a quoted path
that ends with a backslash is written with two, "C:\my dir\\".

```
cargoship shell [S3_URL] [flags]
```

### Options

```
      --allow-relocated              Read an upload copied or moved here whose manifest records another upload ID, from its own objects (keys under the recorded upload's uploads/<id>/ are read under this upload's)
      --cache-gb int                 LRU chunk cache size in GB (0 = default 10 GB) (default 10)
  -h, --help                         help for shell
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region)
      --trust-manifest-key key-arn   Trust an encrypted manifest sealed under this KMS key (a key ARN or key ID, not an alias; repeatable, or a comma list) as its dataset's, as after a key rotation; without it, one sealed under another key than the version it builds on, or its data, is not trusted
      --trust-plaintext-manifest     Accept a plaintext manifest that isn't stored under the KMS key of its upload's data (written by a CargoShip older than v0.44.0, or by hand); without it one is refused, as it may have replaced an encrypted manifest
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

