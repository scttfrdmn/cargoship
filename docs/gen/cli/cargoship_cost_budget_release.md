## cargoship cost budget release

Remove the budget gate's reservation for an upload

### Synopsis

Remove the budget gate's reservation for an upload.

A cost budget's gate reserves what it lets through, and since v0.57.0 a volume
quota's does too, so other uploads count it until its record does. A run that
stopped after it stored data, with no record of it (it was interrupted, it
failed, or its record did), leaves its reservation for 7 days, and a refusal
that counts it names it, with the way on. Resuming the upload records it and
replaces the reservation, when that records where the upload is stored, as
every one since v0.57.0 does. One that records nowhere, as each v0.56.0 left,
stays counted beside the resume's: once the resume has completed, and budget
status shows it as the upload's only reservation, release it. A completed
upload whose record failed is recorded
by budget reconcile --adopt: first its dry run, which writes nothing, to check
that it adopts that upload and nothing you don't expect, and then with
--apply. A failed ghostship cycle's data stays in S3, and
the writer's later cycles keep its reservation counted. Once the data is
deleted instead, or counted otherwise, this removes the reservation. It takes
the upload's ID, or the reservation's own ID for one that names no upload.

Any machine that shares the budget store can write a reservation, and delete
removes a completed upload as readily as a stopped one. So before you delete
what a reservation names, check that it is your stopped run's, as the refusal
and budget status say: its run's warning named it, or its host and when it
stopped are that run's. Then run delete with --dry-run, which reads the upload
as the delete would. 'Will delete upload: ID' means it read the final
manifest: the upload is complete, to be recorded, not deleted. Only 'Will
delete interrupted upload: ID' or 'Will delete upload with no manifest: ID' is
of one that didn't complete; a dry run that fails can't tell, so find out why
first, with the uploader's key or credentials. A delete refuses one written to
in the last few minutes, as a run still storing it may be: wait, and run it
again. Any line the dry run marks ⚠️ but its 'Will delete' line, such as
'⚠️ Not looked at:', '⚠️ Not listed:' or '⚠️ Kept:', means stop: something of
the upload may be where it didn't look, or stay stored or open after the
delete, or there is something to check first. A 'Kept:' line it doesn't
mark keeps what other uploads name, which their records count. Release only
once a dry run listed objects of the upload, and a second
of that same URL, after the delete, says nothing else is stored under its
uploads/ID/. Delete says that of a wrong bucket or prefix too: if the first
dry run already says it, the URL is wrong or the upload is stored elsewhere,
so don't release; budget status shows the upload's location when the
reservation records one, and otherwise the run's own warning or its log names
it. A reservation a gate of v0.57.0 or later made records it from the start
(#3018). Only for one whose line in budget status, or a refusal, says S3
confirmed none of its chunks or files as stored, which they say of no other,
and which that run left, does a first dry run of that location's URL that
already says nothing else is stored mean the run left nothing there that
stayed, as when Ctrl-C stopped it during its first chunk: once a second, 15
minutes after the run stopped, says it again, release it. For any other, don't
release: a run S3 confirmed data of stored it, and one that stopped renewing
its reservation without leaving it may still be storing. A release while the
data is still stored leaves it counted by no record: until its upload is
resumed, for one that didn't complete, which budget reconcile --adopt can't
record (it reports it no_final_manifest); or until budget reconcile --adopt
records it, after its dry run, for one that did.

--unreadable removes every reservation that can't be counted at all, whatever
names it: one a gate refuses for, as damaged, that names neither an id nor an
upload. It keeps two whose id is one, which can each be counted, though every
gate refuses for that id, and names the id and the release by it, after the
checks budget status gives for them.

An upload's ID doesn't remove a reservation of it that a run still holds, as
a running resume's: that one counts what the upload stored, so release keeps
it and says so, with its own ID. Giving that ID removes it all the same, and
other gates then leave the upload out until its next renewal puts it back,
within 5 minutes. One whose run stopped renewing it without leaving it, as a
killed run does, is no longer held once it expires: it is kept 7 days for
the data that run stored, and the upload's ID removes it. The upload's ID
removes every other reservation of the upload that no run holds too,
wherever each records the upload is stored, or if it records nowhere. When
budget status gives a reservation's own ID as the way to release it, the
upload has another reservation beside it: give that ID, which removes that
one alone, and release each other one only once its own checks pass. A
release by the upload's ID that removes reservations at different locations,
or one with no location, names each one it removed.

An ID that is a reservation's own names the reservations with that ID, and no
upload's, whatever its ID. When one of them can't be counted, only those that
can't be go: one that shares the ID and can be counted is kept, and said, and
giving the ID again removes it. Otherwise every one with that ID goes, as no
gate can tell them apart.

Examples:
  # Remove the reservation an interrupted upload left
  cargoship budget release 20261227-0761351203073b89

  # Remove the reservations that can't be read
  cargoship budget release --unreadable


```
cargoship cost budget release [upload-id] [flags]
```

### Options

```
  -h, --help         help for release
      --unreadable   Remove every reservation that can't be counted at all, whatever names it
```

### Options inherited from parent commands

```
      --allow-public-observability   Permit the pprof/Prometheus endpoints to bind a non-loopback (public) interface; they are unauthenticated, so this exposes them to the network
      --context string               Override execution context (local, repl)
      --cpu-profile                  Write a CPU profile of the run to a file in the temp directory, whose path is logged. Not --profile, which names the AWS profile on the commands that have one
      --json                         Output as JSON
      --memory-limit string          Soft memory limit for the run, such as 4GiB (Go's runtime limit). The run is slower, but less likely to run out of memory; set it only if a run has memory problems
      --pprof                        Enable runtime profiling HTTP endpoint at localhost:6060
      --pprof-addr string            Address for runtime profiling HTTP endpoint (default "localhost:6060")
  -r, --region string                AWS region (default: AWS_REGION / profile, else the config file's aws.region, else us-east-1; cost upload: else the bucket's region); not for cost budget or cost history, which read no prices
      --store string                 Budget store location: a local file path, or s3://bucket/prefix for a shared, durable store (default: $CARGOSHIP_BUDGET_STORE, else the config file's cost_control.budget_store_location, else the local default file). upload, sync and the other budget-checked commands enforce from that default, not from --store
  -t, --trace                        Enable trace messages in output
  -v, --verbose                      Enable verbose output
```

