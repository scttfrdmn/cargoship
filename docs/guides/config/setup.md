# Interactive setup wizard

`cargoship setup` is an interactive wizard that walks you through configuring
CargoShip for the first time. It's the easiest way to get from a fresh install to
a working upload without reading through every flag. It asks for your AWS
region and profile (leave them empty to keep using `AWS_REGION` and `AWS_PROFILE`),
checks your credentials and access to a bucket, asks for a default storage class
and KMS key for `upload` and `sync`, and tests the result. It writes only the
settings you choose, all of them [keys CargoShip reads](/guides/config/files#what-the-file-sets),
so a new config has no baked-in region or storage class and nothing that has no
effect. It writes them to the config file CargoShip reads: the first `.cargoship.yaml` or `.cargoship.yml` in your
home directory, `$XDG_CONFIG_HOME/cargoship/`, `~/.config/cargoship/` or the
working directory, when you own the file there
(see [config files](/guides/config/files)), else a new `~/.cargoship.yaml`. If that file is a
symlink, as a dotfile manager makes, setup updates the file it points to and keeps
the link. A `./.cargoship.yaml` that is a symbolic link, setup refuses to write:
name the file it links to with `--output`. Nor does it write a new
`~/.cargoship.yaml` in place of a `./.cargoship.yaml` the search skips (someone
else's, one others or a group not yours can write to, or a link someone else
owns): it exits `1`, naming the file and why. Fix it as that says, or name the
file to write with `--output`.

```bash
cargoship setup
```

Save the configuration somewhere other than the default, or run without prompts
using defaults:

```bash
cargoship setup --output /path/to/config.yaml
cargoship setup --non-interactive
```

## Running setup again

If the config file already exists, setup treats its current values as the
defaults, so pressing Enter at a prompt keeps what you have. Before changing
anything it asks you to type `yes` (or pass `--force`), and `--non-interactive`
refuses to touch an existing file without `--force`. Setup updates only the
settings it asks about (`aws.region`, `aws.profile`,
`storage.default_storage_class` and `storage.kms_key_id`). The bucket it checks is
not saved. Everything else in the file, such as your contract pricing
(`cost_control.pricing`), keys it doesn't know and your comments, is kept, and the previous file is saved next to
it with a `.bak` suffix.

```bash
cargoship setup --non-interactive --force   # re-apply, keeping current values
```

After setup, that config file supplies defaults for later commands, so a plain
`cargoship upload ./my-data s3://my-bucket/archives/` just works. You can edit the
file by hand at any time — see the [Configuration schema](/reference/configuration).

## See also

- [Config files & precedence](/guides/config/files) — how settings are resolved.
- [AWS setup & credentials](/start/aws-setup).
- [Quick Start](/start/quickstart).
- Reference: [Configuration & context commands](/reference/commands/config).
