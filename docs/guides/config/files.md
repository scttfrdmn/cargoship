# Config files & precedence

Most of the time you drive CargoShip with flags. For settings you'd otherwise
repeat on every run — your region, AWS profile, storage class and KMS key —
put them in a YAML config file instead. The `cargoship config` command generates,
inspects, and validates it. See the
[config command reference](/reference/commands/config) for the full flag list.

## What the file sets

CargoShip reads only a few keys from the config file: the region and AWS profile,
the default storage class, the KMS key, `security.require_encryption` and
`storage.sse_encryption`, Magika
detection, and under `cost_control` the budget store, the upload history,
`require_live_pricing` and your contract pricing. A flag on the command line always wins over the file. The full
list, with what each key does and which commands read it, is
[Which keys are read](/reference/configuration#which-keys-are-read) in the
configuration reference.

Every other key is accepted, and `config --validate` checks its value (a value
that isn't valid is a warning, since no command refuses it), but it has
**no effect**: no command reads it. So that a setting you rely on isn't silently
ignored, each run names the file's unread keys on stderr, and
`cargoship config --validate` lists them all and counts each as a warning (it
still exits 0, so an existing config keeps working). The exceptions are the
settings the commands below refuse: a budget, a `security` policy key nothing
enforces, `security.require_encryption` beside `storage.sse_encryption: false`,
a `cost_control.budget_store_location` that isn't an absolute path, `~/path` or
`s3://bucket/prefix` (unless `CARGOSHIP_BUDGET_STORE` overrides it, when it is a
warning), and a `storage.default_storage_class` of `GLACIER_IR` beside the
six-class list an older setup wrote (see below). `config --validate` reports each
as an error and exits `2`, as the commands do. Before v0.54.0 it passed such a
file, with a warning or none
([#2330](https://github.com/scttfrdmn/cargoship/issues/2330)).

`config --validate` reads the file as the other commands read it, so it refuses,
exit `2`, exactly the files one of them refuses to run with, and passes the rest.
Before v0.55.0 it decoded the file its own way
([#2616](https://github.com/scttfrdmn/cargoship/issues/2616)): it called a file
with a `magika.timeout` of `0s` valid while every command refused it, failed with
exit `1` and no report on a `security.require_encryption: yes` that the commands
read and enforce, and failed on values of keys no command reads. It now also
checks `cost_control.upload_history_location` as `cost history` does: a relative
path is an error.

`config --show` and `config --edit` agree with it. `--show` prints the keys the
commands read from a file every command can read (a value of a key no command
reads that doesn't decode is warned of on stderr). It refuses a file the
commands can't read, exit `2`, as `--validate` does. `--edit` opens the
editor on any file, one that doesn't load included, and checks the result as the
commands do. Before v0.55.0 both loaded the file with checks of their own first
([#2616](https://github.com/scttfrdmn/cargoship/issues/2616)). `--show` failed,
exit `1`, on a value `--validate` only warned of, such as a `logging.level` of
`loud` or an `upload.max_concurrency` of `0`. It printed a file the commands
refuse, such as one with a quoted `"true"`, with a warning. `--edit --file`
failed on such a value too, or on a file that didn't parse, and never opened
the editor.

The rest of `cost_control` is not read either. Budgets live in the budget store: set them with
`cargoship budget set <project> --cost USD --volume GB`, or `budget set --global`
for the org-wide ceiling. See [Budgets & volume quotas](/guides/cost/budgets).

A file that sets a budget is refused by the commands that check budgets
(`upload`, `create upload`, `sync`, `resume`, `migrate` and `ghostship run`),
with exit `2`. A budget there would never be enforced. The keys are
`cost_control.project_budgets`, `global_budget`, `budget_periods`,
`max_monthly_budget` and `alert_threshold`, and the global budget this page
showed through v0.45.0: `enabled`, `max_budget`, `max_volume_gb`,
`volume_alert_threshold`, `period_type`, `period_start`, `period_end`,
`grant_name` and `enable_rollover` (refused since v0.57.0). The error names the
keys the file sets. Set each budget with `cargoship budget set`, which still runs, then
remove the keys from the file. Or pass `--ignore-budget` to run without the
budget check. Every other command only warns about the keys.

The command refuses before it prints or checks anything else, so a run with
nothing to upload is refused too. A `sync --dry-run` or `migrate --dry-run`
writes nothing, and isn't refused.

The `security` keys `allowed_regions`, `allowed_storage_classes`,
`blocked_extensions` and `max_file_size` read as policy, but nothing enforces
them: no file is left out for its extension or size, and no region or storage
class is refused. A file that sets any of them is refused, exit `2`, by those
same commands, with `--ignore-budget` too, since they aren't budgets
([#2318](https://github.com/scttfrdmn/cargoship/issues/2318)). Remove them from
the file; `security.require_encryption` is enforced and can stay. Every run's
warning names them as policies the writers refuse, not among the keys with no
effect (before v0.55.0 it said they had none,
[#2628](https://github.com/scttfrdmn/cargoship/issues/2628)). Every other
command only warns about them, a dry run included, and so do `balance --execute`
and `dataset prune`, which repack or rewrite what is already stored. A key set to
a value that restricts nothing (no value, an empty list, or a `max_file_size` of
`0`) isn't refused either: every command only warns about it. Before v0.46.0,
`config --edit` wrote an example into a new file, and `config --generate`
printed it to be saved as the config file; it set `allowed_regions`,
`max_file_size` and `blocked_extensions`, and a file that came from it is
refused until they are removed.

The six-class `allowed_storage_classes` list that `cargoship setup` wrote before
v0.42.0 (and `config --show` before v0.41.1) is CargoShip's default, not a
policy, so it is only warned about, and can be removed. It doesn't list
`GLACIER_IR`, so while it is in the file a write to `GLACIER_IR` is refused,
exit `2`, wherever the class comes from; remove the list and the write proceeds.
`ghostship run --config-url` refuses a pulled config that stores in
`GLACIER_IR` and runs the last config the writer adopted, with the refusal in
its heartbeat; it exits `2` only with no config to fall back to.
See [Configuration](/reference/configuration#security).

::: warning Changed in v0.52.0
Before v0.52.0 these commands only warned about a budget in the config file,
then ran with no budget enforced.
:::

## File locations

CargoShip searches these paths in order and uses the first that exists:

1. `~/.cargoship.yaml`
2. `$XDG_CONFIG_HOME/cargoship/.cargoship.yaml`, when `XDG_CONFIG_HOME` is set
   to an absolute path
3. `~/.config/cargoship/.cargoship.yaml`. When both this file and the one in
   `$XDG_CONFIG_HOME/cargoship/` exist, the `$XDG_CONFIG_HOME` one is read,
   with a warning naming this one.
4. `./.cargoship.yaml` (current directory), only when you own it, no one
   else can write to it, and it has no other hard link; a symbolic link
   there only when you own the link

`.cargoship.yml` is accepted in each location too. Only the first file found is
used; files are not merged. So a project-local `./.cargoship.yaml` is read only
on a machine with neither `~/.cargoship.yaml` nor a file in either user config
directory; where either exists, the local file is ignored. `cargoship config
--show` prints the file in use.

A config file sets the KMS key and encryption policy that commands use, the
AWS profile and region, the budget store, and the program an upload runs for Magika
(`magika.binary_path`), so since v0.55.0 a `./.cargoship.yaml` is read only
when it is safe to, as git
does a repository's configuration under `safe.directory`
([#2709](https://github.com/scttfrdmn/cargoship/issues/2709)). On Linux and
macOS it must be owned by the user CargoShip runs as, and not writable by
others (`chmod o-w .cargoship.yaml`), nor by its group unless that group is
your own: your primary group, named as you are, the group of your own that
Debian, Ubuntu, Fedora and RHEL give each user with a umask of 002, so a file
you create there is `0664`. Your primary group is the one the user database
gives you, even when you run CargoShip as another group, after `newgrp` or
`sg`. Where CargoShip can't look you or the group up, as
for an LDAP, SSSD or AD user, a group numbered as your uid is enough (SSSD's
`auto_private_groups` numbers the group so). A group named as you isn't yours
when `/etc/group` lists anyone else in it, or `/etc/passwd` makes it anyone
else's primary group, where those files can be read. CargoShip can't see members
a directory service (LDAP, SSSD) adds, nor any of a group it takes by its
number, so if others are in your group that way, `chmod g-w` the file. Any
other group, macOS's `staff`
included, must not be able to write to it (`chmod g-w .cargoship.yaml`); the
warning says why the group isn't yours. A file on a FAT, exFAT or
SMB mount shows as writable by everyone (`0777`), so one there is never read.
Run as root through `sudo`, a file or a symbolic link owned by the user who ran
`sudo` (`SUDO_UID`) counts as yours too, and their own group (`SUDO_GID`) as
your own, as git's `safe.directory` takes them. A config file `setup` rewrites
as root keeps its owner and group, so it stays yours. Where the filesystem
doesn't let root give a file away (FAT, exFAT, NFS with `root_squash`), it is
written root's, and `setup` warns, giving the `chown` that gives it back.
ACLs, POSIX or macOS's, aren't checked, so a file of yours that an ACL lets
others write to is read. On
Windows it must be owned by that user, or by the Administrators group when
CargoShip runs elevated; its ACL isn't checked. A file that fails is skipped with one warning that names it
and says why, and the search goes on. A shared project tree, or `/tmp`, can't
set your settings that way. Before you make a skipped file readable with the
`chmod` its warning names, or move its settings to `~/.cargoship.yaml`, check
its AWS profile and region, `storage.default_storage_class`,
`storage.kms_key_id`, `storage.sse_encryption`, `security.*`,
`magika.binary_path` and `cost_control.*` settings: anyone who could write to
it may have changed them. The warning says to check those, in those words,
before what it says to run; before v0.56.0 it gave only the `chmod`
([#2898](https://github.com/scttfrdmn/cargoship/issues/2898)), and v0.56.0's
left out the storage class and `storage.sse_encryption`
([#3020](https://github.com/scttfrdmn/cargoship/issues/3020)).
Since v0.56.0 `config --validate` lists the file under
`Config File:` as `⚠️  Skipped: <path> (none of its settings apply)`, counts
it as a warning, and ends with `⚠️  <path> was skipped, so it was not checked
and none of its settings apply …` in place of `✅ Configuration is valid!`,
still exit `0` ([#2897](https://github.com/scttfrdmn/cargoship/issues/2897)).
v0.55.0's report showed the skip only in that warning, on stderr, and said the
configuration is valid, for the file it read in its place, or for none. A file that passes but can't be read, such as one
of yours with mode `0200`, isn't skipped: like any config file that can't be
read, it stops every command (see below).

A link there could be someone else's way to one of your own files, which
passes those checks. So a symbolic link at `./.cargoship.yaml` is followed
only when you own the link itself, and a file there with more than one hard
link is skipped, with the same warning. `cargoship setup` and `cargoship
config --edit` don't write a `./.cargoship.yaml` that is a symbolic link,
even your own: they refuse, naming it (exit `1`). Edit the file it links
to, or name that file with `setup --output` or `config --file`.

`--file` points `cargoship config` (for `--show`, `--validate` and `--edit`) at an
explicit file. Other commands have no flag for this: they always use the search
above.

The config file is **YAML only**. A `.cargoship.toml`, `.json` or other format
is ignored with a warning saying what to rename it to, and `--file` with a
non-YAML extension is a usage error.

If a YAML config exists but can't be read or parsed, every command refuses to
run (exit `2`), naming the file and the parse error. Running without it would
drop every key in it, `security.require_encryption` and the budget store
included. `cargoship config --validate` and `config --edit` still run, so you
can find and fix the problem (`config --show` refuses the file as the commands
do, exit `2`); help and shell completion work too. With no
config file at all, commands use their defaults.

::: warning Changed in v0.47.0
Such a file used to be reported with a warning, then ignored for the run
([#1349](https://github.com/scttfrdmn/cargoship/issues/1349)). A syntax error
anywhere in the file turned off `security.require_encryption`, so `upload` and
`sync` ran without a KMS key.
:::

## Generate a starter config

```bash
cargoship config --generate
```

Prints an example configuration: the
[format floor line](/reference/configuration#format-floor), `format_floor: v0.58`,
which every config file for v0.58.0 and later carries and which sets nothing
else, then every key CargoShip reads, commented out, so saved as-is it changes
nothing. Uncomment the keys you want. To keep it, save it to a new file
(`cargoship config --generate > cargoship-example.yaml`) and copy the keys you want
into your config, or run [`cargoship setup`](/guides/config/setup), which updates
your config and keeps what it doesn't ask about. It refuses a config without the
floor line, as it refuses any configuration it can't read, so add the line to
such a file first. Don't redirect it onto an existing
config: `>` empties the file before the example is written. A config with those
keys set looks like:

```yaml
format_floor: v0.58   # every config for v0.58.0 and later carries this line
aws:
  region: us-west-2
  profile: default
storage:
  default_storage_class: INTELLIGENT_TIERING
  kms_key_id: alias/archive
security:
  require_encryption: true
```

## Show the active configuration

```bash
cargoship config --show
cargoship config --show --format json
```

Prints each key the commands read from the config file, in the sections `aws`,
`storage`, `security`, `magika` and `cost_control`, under the file's own key
names, with the value the commands take from the file. A key the file doesn't
set shows its default: `false` for an off switch, `sse_encryption: true`, the
`magika` defaults, and an empty value where the command chooses: AWS's own
region and profile, the writers' `STANDARD` storage class, no KMS key, and the
default budget store. `upload_history_location` is `false`, `true` (the default
history file) or the history file's path. Default output is YAML; `--format
json` for machine parsing, with the same key names.

Keys that nothing reads aren't shown, so no credential is: no command reads
`aws.secret_access_key` or `aws.session_token` from the file. To see which keys
of the file take no effect, run `cargoship config --validate`. It shows the
file, not what a command will end up using: it doesn't apply flags or
environment variables such as `AWS_REGION` or `CARGOSHIP_BUDGET_STORE`.

Before v0.56.0 `--show` printed every key of CargoShip's schema, 27 of which
nothing reads, left out every `cost_control` key, and with `--format json` used
Go's field names (`AWS`, `DefaultStorageClass`) instead of the file's
([#2896](https://github.com/scttfrdmn/cargoship/issues/2896)).

## Validate before you rely on it

```bash
# Syntax and schema check
cargoship config --validate --file ~/.cargoship.yaml

# Also verify AWS connectivity and bucket access
cargoship config --validate-detailed
```

`--validate` checks the file as the other commands do, refusing (exit `2`) what
they refuse, and lists which of its keys CargoShip reads and which have no effect. `--validate-detailed` does the
same and also tests your AWS credentials (before v0.51.0 it didn't read the
file on its own, so it reported a region the file sets as not set). It tests
bucket access only for a `storage.default_bucket` in the file, a key nothing
else reads; use `cargoship access-check s3://BUCKET/PREFIX` to check a bucket you
actually use. A key no command reads (`storage.default_bucket`, and every
`upload`, `metrics`, `logging` and `cargohold` key, defaults included) is shown
with ℹ️ rather than ✅, and says it isn't read; its value is still checked, and
one that isn't valid is a ⚠️ warning (before v0.55.0, an error, exit `1`). The summary's warning count
is the ⚠️ check lines above it plus each key listed as set and not read. Before
v0.52.0 it left those keys out, so a file whose keys were all unread could report
`Warnings: 0` under the list of them, and it ticked ✅ beside defaults nothing reads
([#1630](https://github.com/scttfrdmn/cargoship/issues/1630)). Each config file
the search found and didn't read is a counted warning too, named with why: a
`./.cargoship.yaml` it skipped, or one in another format. When it skipped the
file it would have read, the report ends with that, not "Configuration is
valid!", and exits `0`, as the commands run without the file. In v0.55.0 it
said `Warnings: 0` and that the configuration is valid
([#2897](https://github.com/scttfrdmn/cargoship/issues/2897)).

`config` takes one mode at a time: `--generate`, `--validate` (or
`--validate-detailed`), `--show` or `--edit`. Since v0.53.0 two of them are a
usage error (exit 2), as are `--format` without `--show` and `--file` with no
mode. Before, `--validate --show` validated and dropped the show, and
`config --format json` alone printed the help and exited 0.

## Editing

```bash
cargoship config --edit
```

Opens the config file in use in your editor, `$VISUAL`, else `$EDITOR`: the
one the search above finds, or `--file`. The variable is a command line, run as
git runs it: one with no shell syntax (none of ``|&;<>()$`\"'``, a space, a tab,
a newline or `*?[#~=%`) is run as the program it names, and any other is run
through `/bin/sh`, with the file as `"$1"`. So `code --wait`, `subl -w` and
`emacsclient -t` work, and the shell expands `~/bin/vim` and `$HOME/bin/vim`.
A value that is, as a whole, the name of a program runs as that program, as
before v0.56.0, when it is an absolute path or its only shell syntax is spaces
or tabs. So an unquoted program path with a space in it works, and needs quotes
only when it is given with arguments (`"/path/my editor" -w`). On
Windows, a value with arguments is split into words as Windows splits a command
line, and the file is passed after them. On Unix the editor is looked up, and
runs, in either form, with `PATH`'s absolute entries, or `/usr/bin:/bin` if it
has none (when it is empty, unset or all relative), so neither the lookup, nor
`/bin/sh`, nor anything the editor starts (`env`, `nice`, `sudo`, a script) can
find a program in the current directory through a `.`, empty or other relative
entry. A note on stderr names the entries dropped and the `PATH` used. A
value with no shell syntax found nowhere on that `PATH` isn't run (exit `1`).
On Windows,
an editor found only in the current directory isn't run, as Go refuses to
(exit `1`), and one that is a `.cmd` or `.bat` file (`code` runs `code.cmd`) runs
through `cmd.exe`, which reads the command line again, so it isn't run on a
config file whose path holds one of `&`, `|`, `<`, `>`, `^`, `%`, `!`, `"`, `(`
or `)` (exit `1`): set the variable to the editor's `.exe`.
Before v0.56.0 the value was run as one
program's name, so an editor with arguments failed with exit `1`, and `$EDITOR`
was read before `$VISUAL`
([#2892](https://github.com/scttfrdmn/cargoship/issues/2892)). With no config anywhere it creates
`~/.cargoship.yaml` from the example first, once it has found and checked the
editor (an editor it refuses, or none, creates nothing), readable by you alone (`0600`, since
v0.55.0; it was `0644`), as it can hold an SMTP password or a webhook URL. It
creates the file only where nothing is there yet, not even a link, and
otherwise exits `1`, leaving what is there unchanged. If the editor then fails
(exits non-zero, as the shell does with `127` for `code --wait` when `code`
isn't installed, or can't start), the command exits `1`, and the file it
created is removed if it still holds the example unchanged, with a note on
stderr saying so. A file the editor changed, or one that was there before, is
kept. Without `$VISUAL` or `$EDITOR` it
tries `nano`, `vim`, `vi` and `emacs`, and on Windows `notepad` first.

When the editor exits, the file is checked as every command reads a config
(`config --validate`). An invalid file is left as saved, and the command exits
`1`, naming the problem. A `./.cargoship.yaml` is also checked as commands run in
its directory check it: if the editor saved it so that others, or a group not
your own, can write to it, or, run with `sudo`, left it root's, those commands
skip it. The command exits `1` then, saying why and what to run. If the editor returns at once with the file
unchanged, as some do unless told to wait, the check ran before you saved: the
command warns, so run `cargoship config --validate` once you have saved.

The editor edits the file itself. `config --edit` refuses a
`./.cargoship.yaml` that is a link before the editor runs, and one the search
skips: it exits `1`, naming the file and why, rather than open a new
`~/.cargoship.yaml` in its place (name that with `--file`). If the file is a link
once the editor exits (in the working directory, a symbolic or a hard link;
elsewhere, a symbolic link where there was none), your save may have gone into
the file it links to, and the command fails, saying so. It can't stop such a
link from being made, though. In a directory others can create entries in, such
as `/tmp` (sticky or not) or a shared project tree, someone can make one while
the editor runs, and redirect your save into another file of yours. Edit config
files only in directories you control
([#2709](https://github.com/scttfrdmn/cargoship/issues/2709)).

## Best practices

::: tip
- **Generate, don't hand-write** the first config — `--generate` gets the schema right.
- **Keep machine-wide defaults in `~/.cargoship.yaml`**, per-project overrides in
  `./.cargoship.yaml`.
- **Keep credentials out of the file**: use the AWS credential chain (`AWS_PROFILE`,
  `aws configure`, an instance role). CargoShip doesn't read `aws.access_key_id`.
- **Run `--validate` when a setting seems ignored** — it lists the keys that have
  no effect.
- **Run `--validate-detailed` after edits** and before big jobs to catch bad
  credentials early.
:::

## See also

- [Environment variables](/reference/environment-variables) — the `CARGOSHIP_*` list.
- [Configuration schema](/reference/configuration) — every field explained.
- [Interactive setup wizard](/guides/config/setup) — guided first-time setup.
- [Budgets & volume quotas](/guides/cost/budgets) — budgets live in the budget store, not this file.
- Reference: [Configuration & context commands](/reference/commands/config).
