## cargoship setup

Interactive setup wizard for CargoShip configuration

### Synopsis

Interactive setup wizard that guides you through CargoShip configuration.

This wizard will help you:
  • Choose an AWS region and profile (or leave them to AWS_REGION / AWS_PROFILE)
  • Verify your credentials and access to an S3 bucket
  • Choose a default storage class and KMS key for upload and sync
  • Test your configuration

It writes only the settings you choose, all of them keys CargoShip reads; an
empty answer leaves a setting unset (or, for an existing file, as it was).

The wizard writes the config file CargoShip reads: the first of
~/.cargoship.yaml, ~/.cargoship.yml, $XDG_CONFIG_HOME/cargoship/.cargoship.yaml
(or .yml) when XDG_CONFIG_HOME is set, ~/.config/cargoship/.cargoship.yaml (or
.yml) and ./.cargoship.yaml (or .yml) when you own it and no one else can write
to it,
else a new ~/.cargoship.yaml. A symlinked
config is updated through the link, but not one in the working directory, which
setup refuses to write. Nor does it write a new ~/.cargoship.yaml in place of a
./.cargoship.yaml the search skips: it exits 1, naming the file and why; name
the file to write with --output. If the file exists, its current values are
the defaults, setup asks before changing it (or needs --force), only the
settings it asks about are updated, and the previous file is kept as .bak. An
existing file that sets a key CargoShip doesn't read is refused, exit 2, as
every command refuses it, and left as it is: remove or rename the key first.

Examples:
  # Run interactive setup
  cargoship setup

  # Accept every default without prompting (needs --force to update an existing file)
  cargoship setup --non-interactive

  # Save configuration to custom location
  cargoship setup --output /path/to/config.yaml

```
cargoship setup [flags]
```

### Options

```
      --force             Update an existing configuration file without asking
  -h, --help              help for setup
      --non-interactive   Accept every default without prompting (the existing file's values, if any)
      --output string     Configuration file to write (default: the config file in use, else ~/.cargoship.yaml)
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

