## cargoship dashboard

Launch the CargoShip TUI dashboard

### Synopsis

Launch the CargoShip terminal dashboard — a read-only view over your real
data. It fabricates nothing; when a source has no data it says so.

Views (local, always available):
- 🏠 Overview: this month's recorded spend, budget used, in-progress uploads
- 💰 Costs:    recorded spend this month by storage class, plus budget status
- 📦 Uploads:  in-progress / resumable uploads and their progress

Passing an S3 target adds three bucket-backed views:
- 🗂️  Inventory: completed uploads, read from the manifests under the prefix
- 🔎 Analyze:   an on-demand bucket cost/savings scan (press 'a'; not automatic)
- 🚢 Fleet:     ghostship writers reporting under the prefix (heartbeat, #615)

Local data comes from the cost ledger (see 'cargoship cost') and upload state
(see 'cargoship resume'). To browse and restore archived data, use
'cargoship browse'.

The cost views read the budget store the budget gates enforce from, with the
credentials and region the budget gates use. --profile and --region apply to
the S3 target's views only, so they need an S3 target.

Navigation:
  Tab / ← →   Switch view      1-6   Jump to a view
  ↑ ↓         Move in a table   a     Analyze (with an S3 target)
  R           Refresh now       Q / Ctrl+C   Quit

```
cargoship dashboard [s3://bucket[/prefix]] [flags]
```

### Examples

```
  cargoship dashboard
  cargoship dashboard --view costs
  cargoship dashboard s3://my-bucket/backups   # adds Inventory + Analyze + Fleet
```

### Options

```
  -h, --help               help for dashboard
      --profile string     AWS profile for the S3 target's views (Inventory, Analyze, Fleet) (not CPU profiling, which is --cpu-profile)
      --refresh duration   Data refresh interval (e.g. 5s, 1m; default 5s)
      --region string      AWS region of the S3 target's views (Inventory, Analyze, Fleet); default: AWS_REGION / profile, else the config file's aws.region, else the bucket's region
      --view string        Initial view (overview, costs, uploads, inventory, analyze, fleet) (default "overview")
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

