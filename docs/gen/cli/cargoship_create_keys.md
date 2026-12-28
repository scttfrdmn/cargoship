## cargoship create keys

Create a new private and public key pair

### Synopsis

Create a new GPG private and public key pair.

The private key is encrypted with a passphrase. Supply it interactively when
prompted, or set CARGOSHIP_GPG_PASSPHRASE for non-interactive use. To generate an
unencrypted private key, pass --no-passphrase explicitly.

Keys are written to the current directory unless --destination is given. An
existing private.key or public.key is never overwritten.

```
cargoship create keys [flags]
```

### Options

```
  -b, --bits int             Bit length of an RSA key: 1024 or more, or 0 for the default (4096); not with --type x25519 (default 4096)
  -d, --destination string   Directory to write files in to. Defaults to the current directory
  -e, --email string         Email of the key
  -h, --help                 help for keys
  -n, --name string          Name of the key
      --no-passphrase        Generate an UNENCRYPTED private key (not recommended; the file is plaintext key material)
      --type KeyType         key type (rsa, x25519) (default rsa)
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

