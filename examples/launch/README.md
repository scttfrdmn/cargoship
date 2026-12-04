# Legacy `ghost-ship` agent (developer-only, unreleased)

> **To back up a NAS or lab machine unattended, use `cargoship ghostship`, not
> this directory.** Releases ship one binary, `cargoship`. Its fleet mode
> (`cargoship ghostship init`, `sign-config`, `run`, and `cargoship fleet status`)
> is documented in:
>
> - [Fleet tutorial (end-to-end)](https://cargoship.app/enterprise/fleet-tutorial):
>   from the signing key to a running agent and a restore.
> - [ghostship reference](https://cargoship.app/enterprise/ghost-ship).
> - [QNAP / NAS deployment](https://cargoship.app/enterprise/qnap).
>
> `cargoship ghostship init` writes a deployment bundle for each writer: a
> config skeleton, a compose file, the write-only IAM policy, a bucket lifecycle
> rule and the public key. Start from that bundle, not from the files here.

This directory belongs to the in-repo `cmd/ghost-ship` binary, the agent that
came before `cargoship ghostship`. It isn't built by any release. It's kept for
development only.

| File | What it is |
|------|------------|
| `ghost_ship_config.yaml` | The config that `scripts/launch-ghost-ship.sh` passes to `cmd/ghost-ship`. |

## Running the example config with `cargoship ghostship run`

`cargoship ghostship run --config` reads the same YAML shape, and CI checks that
`ghost_ship_config.yaml` sets no key that nothing reads (#1306). It is not a
recommended fleet config, though:

- **`archival_rules` are ignored.** `ghostship run` syncs each `watch_paths`
  entry as a whole directory, and it warns that the rules are ignored. Leave
  files out with `exclude_patterns`.
- **The config isn't signed.** A fleet agent runs a signed config pulled with
  `--config-url`, verified against the fleet's public key. Sign one with
  `cargoship ghostship sign-config`.
- **The paths and bucket are placeholders** for one particular NAS.
- **Legacy-daemon tuning keys are left out.** The legacy daemon also reads
  `s3_config` upload tuning (`concurrency`, `multipart_threshold`,
  `multipart_chunk_size`, `use_transfer_acceleration`, `http_transport`),
  `optimization_config`, `max_concurrent_jobs`, `worker_pool_size`,
  `reporting_enabled` and `report_interval`. `cargoship ghostship run` reads none
  of them: it warns about them, `--strict` refuses them, and `ghostship
  sign-config` refuses a config that sets one (#1462). It writes a heartbeat to
  `writers/<id>/status.json` every cycle instead.

A fleet agent (`ghostship run --config` or `--config-url`) writes under
`writers/<writer-id>/` at the bucket root.
Inspect its uploads with the ordinary commands, using an upload ID from
`cargoship fleet status s3://BUCKET --json`:

```bash
cargoship fleet status s3://your-bucket
cargoship list   s3://your-bucket/writers/<writer-id>/uploads/<upload-id>
cargoship verify s3://your-bucket/writers/<writer-id>/uploads/<upload-id> --deep
```

## History

- **v0.20.0** removed the central controller (`cargoship controller`), the
  `webui` dashboard and the `cargoship-launch` agent binary. That subsystem was
  unfinished, and a security audit found an authentication bypass in it
  ([#340](https://github.com/scttfrdmn/cargoship/issues/340)).
- **[#347](https://github.com/scttfrdmn/cargoship/issues/347)** removed
  `pkg/launch/agent.go`, a second, unreachable implementation of the same agent.
- An earlier version of this page showed `curl …/metrics`. Neither agent
  serves metrics, or listens on any port
  ([#348](https://github.com/scttfrdmn/cargoship/issues/348)). A `ghost-ship`
  agent logs its status every `report_interval` when `reporting_enabled` is set.
