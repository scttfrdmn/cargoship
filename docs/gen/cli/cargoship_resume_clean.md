## cargoship resume clean

Clean up old or completed upload states

### Synopsis

Remove old state files to free up disk space.

By default, cleans up state files older than 24 hours.
Use --completed to remove only fully completed uploads, whatever their age.
Use --older-than to specify a custom age threshold. Give one or the other.
Give an upload ID to remove that upload's state alone, whatever its age, as
a refused resume says to. It removes a state file that can't be read too,
which the other forms skip, and warns that it couldn't be read. One a
release before v0.58.0 saved, which the format floor refuses, the other
forms leave: they clean the rest, then name it, and fail (exit 1). One a
later release saved, which the floor refuses too, no form removes, an
upload ID's included: each keeps it, its lock file and its budget
reservation, names it, says to upgrade cargoship, and fails (exit 1). A
state and the parent snapshot beside it are kept or removed as one: a
snapshot a later release saved keeps the state in every form, and one that
can't be read, or that a release before v0.58.0 saved, keeps it in the
forms without an upload ID. A snapshot no state is left for that can't be
read, or that the floor refuses, the forms without an upload ID keep,
name, and fail (exit 1).

A run that stopped after it stored data leaves a budget reservation, which
says to resume its upload. Removing an unfinished upload's state first marks
the reservation a run on this machine left for it as one no resume can
finish, with where the state says the upload is stored, and says so: the
refusals and budget status then say to check what it stored, delete it, and
release the reservation. Only a reservation the run left is marked, and only
one that names this machine's hostname, so machines that share a hostname, as
containers can, are taken as one. If the budget store can't be reached to
mark it, or this machine's hostname can't be had, no state is removed, and
the command fails. A state it couldn't remove has its reservation's mark
cleared again, so it says to resume the upload.

The state of an upload whose reservation a run on this machine holds, or
stopped renewing, as a run that crashed leaves it, is kept, as that
reservation says to resume it: the clean says so, and naming the upload's ID
fails. Once no run of it is running, resume it, or, to give it up, delete
what it stored, release its reservation (cargoship budget release ID), and
run the clean again.

Examples:
  # Clean states older than 24 hours (default)
  cargoship resume clean

  # Clean states older than 1 week
  cargoship resume clean --older-than 168h

  # Clean only completed uploads
  cargoship resume clean --completed

  # Remove one upload's state
  cargoship resume clean 20260721-a1b2c3d4e5f60718

State files, typically 10-50 KB, and lock files are in ~/.cargoship/state/.
It removes an upload's lock file with its state, under its lock, and keeps both while a run under this state directory holds it.


```
cargoship resume clean [upload-id] [flags]
```

### Options

```
      --completed           Clean only completed uploads
  -h, --help                help for clean
      --older-than string   Clean states older than duration (e.g., 24h, 7d, 168h)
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

