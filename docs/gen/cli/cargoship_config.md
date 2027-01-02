## cargoship config

Manage CargoShip configuration

### Synopsis

Manage CargoShip configuration files and settings.

CargoShip uses YAML configuration files to store settings for AWS, storage,
security, Magika file-type detection and cost control. A file that sets a key
CargoShip doesn't read stops every command with exit 2, naming the key;
--generate prints every key it reads. A setting comes from, in order of
precedence:

1. Command line flags (highest priority)
2. Configuration file
3. Built-in defaults (lowest priority)

No config key is read from the environment. For the region and the AWS
profile, AWS_REGION and AWS_PROFILE beat the file, as in the AWS CLI.

Give one of --generate, --validate (or --validate-detailed), --show and
--edit; two are a usage error (exit 2). --format goes with --show, and --file
with the others but --generate.

Configuration file locations (searched in order):
- ~/.cargoship.yaml
- $XDG_CONFIG_HOME/cargoship/.cargoship.yaml, when XDG_CONFIG_HOME is set
- ~/.config/cargoship/.cargoship.yaml
- ./.cargoship.yaml, only when you own it and no one else can write to it, and
  it has no other hard link; a symbolic link there only when you own the link,
  and --edit refuses to open one, or a new ~/.cargoship.yaml in place of one
  the search skips (name that with --file)

--edit runs your editor on the file itself, and checks it once the editor
exits. It resolves the path as the system does, link by link, and refuses,
and exits 1, when others can create entries, /tmp included, sticky or not, in
the directory the file ends in, or in a directory that holds a link the path
resolves through, the file's or a directory's: a link made or changed there
while the editor runs can send its save into another of your files. Move the
file to a directory only you can write to and edit it there, or open it in
your editor yourself. The directories above those are checked too: one others
can write to that isn't sticky is refused, as they can move the directory
below it aside while the editor runs and put one of theirs in its place; a
sticky one, such as /tmp, is accepted. Only the directory the file ends in
and those that hold a link are refused when sticky, or when a group that
isn't yours can write to them. A path it can't resolve, as one through a
loop of links or a directory you can't search is, is refused with what
failed.

Limits: directories are checked by their mode and owner, not their ACLs:
macOS doesn't show an ACL entry in the mode at all, and Linux shows a named
user's only through the group bits. A directory above those that another
user than you or root owns isn't checked, though that user can rename the
entries in it, nor is one its group can write to, on any platform. On
Windows none is checked. Editing a private copy and writing it back, as
sudoedit does, would close these
(https://github.com/scttfrdmn/cargoship/issues/2803).

Examples:
  # Generate example configuration file
  cargoship config --generate

  # Show current configuration
  cargoship config --show

  # Validate configuration file
  cargoship config --validate --file ~/.cargoship.yaml

  # Show configuration in JSON format
  cargoship config --show --format json

```
cargoship config [flags]
```

### Options

```
      --edit                Edit configuration file with default editor
      --file string         Configuration file path
      --format string       Output format (yaml, json) (default "yaml")
      --generate            Generate example configuration file
  -h, --help                help for config
      --show                Show current configuration
      --validate            Validate configuration file
      --validate-detailed   Validate configuration, and check the AWS credentials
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

