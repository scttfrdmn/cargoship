---
prev:
  text: Quick Start
  link: /start/quickstart
next:
  text: AWS setup & credentials
  link: /start/aws-setup
---

# Install

CargoShip ships as a single self-contained binary. Pick whichever method fits
your platform; all of them leave you with a `cargoship` command on your PATH.

## Homebrew (macOS / Linux)

The easiest option on macOS and Linux:

```bash
brew tap scttfrdmn/tap && brew trust scttfrdmn/tap
brew install scttfrdmn/tap/cargoship
```

Homebrew 7 refuses to load anything from a third-party tap until you trust it
(`Refusing to load … from untrusted tap`), and only you can grant that trust, not the
tap's owner. `brew trust` records it once, in Homebrew's per-user trust store.

## Go install

If you already have Go 1.27+:

```bash
go install github.com/scttfrdmn/cargoship/cmd/cargoship@latest
```

Make sure `$(go env GOPATH)/bin` is on your `PATH`.

## Scoop (Windows)

```bash
scoop bucket add scttfrdmn https://github.com/scttfrdmn/scoop-bucket
scoop install cargoship
```

## Pre-built binaries

Download the archive for your platform from the
[releases page](https://github.com/scttfrdmn/cargoship/releases/latest), unpack
it, and move the binary onto your PATH. Each archive contains a single
`cargoship` binary (plus `README.md`, `LICENSE`, and docs).

The commands below pin the current release, `v0.51.1`. For a different version,
swap the tag and the version in the filename (the release assets embed the
version, e.g. `cargoship_0.51.1_linux_x86_64.tar.gz`).

::: code-group

```bash [Linux x86_64]
curl -sSL https://github.com/scttfrdmn/cargoship/releases/download/v0.51.1/cargoship_0.51.1_linux_x86_64.tar.gz | tar -xz
sudo mv cargoship /usr/local/bin/cargoship
```

```bash [Linux ARM64]
curl -sSL https://github.com/scttfrdmn/cargoship/releases/download/v0.51.1/cargoship_0.51.1_linux_arm64.tar.gz | tar -xz
sudo mv cargoship /usr/local/bin/cargoship
```

```bash [macOS (Apple Silicon)]
curl -sSL https://github.com/scttfrdmn/cargoship/releases/download/v0.51.1/cargoship_0.51.1_darwin_arm64.tar.gz | tar -xz
sudo mv cargoship /usr/local/bin/cargoship
```

```bash [macOS (Intel)]
curl -sSL https://github.com/scttfrdmn/cargoship/releases/download/v0.51.1/cargoship_0.51.1_darwin_x86_64.tar.gz | tar -xz
sudo mv cargoship /usr/local/bin/cargoship
```

```bash [Windows x86_64]
curl -sSL -o cargoship.tar.gz https://github.com/scttfrdmn/cargoship/releases/download/v0.51.1/cargoship_0.51.1_windows_x86_64.tar.gz
tar -xzf cargoship.tar.gz
# move cargoship.exe onto your PATH
```

:::

### macOS: signing and Gatekeeper

The macOS binaries are signed with an Apple Developer ID and notarized by Apple, so
they run from a download with no extra steps.

**Releases before v0.40.0 were not.** They carried only an ad-hoc linker signature, and macOS
attaches a `com.apple.quarantine` attribute to anything a browser downloads.
Gatekeeper's response to a quarantined, un-notarized binary is not a warning dialog —
it **SIGKILLs the process**, which surfaces as a bare `zsh: killed` or `Killed: 9` with
no explanation. If `cargoship` appears to do nothing at all on an older release, that is
what happened:

```bash
xattr -p com.apple.quarantine /usr/local/bin/cargoship   # prints a value if quarantined
```

The fix is to upgrade to a notarized release (v0.40.0 or later). Don't strip the
quarantine attribute to make an old binary run: that is also exactly how a tampered
binary would get past Gatekeeper, and CargoShip handles your AWS credentials.

`go install` avoids this on any version, because you compile the binary yourself. Homebrew
installs CargoShip as a cask from v0.40.0 on, and a cask *does* quarantine what it
downloads; that is fine because those binaries are notarized.

You can confirm any binary for yourself, which is more reliable than reasoning from a
version number:

```bash
codesign -dvvv $(which cargoship) 2>&1 | grep Authority
# Authority=Developer ID Application: ...

spctl -a -vvv -t install $(which cargoship)
# source=Notarized Developer ID
```

Note that `codesign --verify --strict` is *not* the check to use: it returns success for
an ad-hoc signed binary too, so it cannot tell signed from unsigned.

### Verify the download

Every release ships a signed `checksums.txt` (SHA-256) whose signature is bound
to the GitHub Actions build via a keyless cosign Sigstore bundle
(`checksums.txt.sigstore.json`).

```bash
# Fetch the checksums file and verify your archive against it
curl -sSLO https://github.com/scttfrdmn/cargoship/releases/download/v0.51.1/checksums.txt
sha256sum -c checksums.txt --ignore-missing

# Optionally verify the checksums file itself with cosign (keyless)
curl -sSLO https://github.com/scttfrdmn/cargoship/releases/download/v0.51.1/checksums.txt.sigstore.json
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/scttfrdmn/cargoship/\.github/workflows/release\.yml@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  checksums.txt
```

The identity is anchored (`^…$`) to CargoShip's release workflow, run on a
release tag, in this repository only. Unanchored, cosign matches the pattern
anywhere in the identity, so another workflow, or a repository whose name starts
with `scttfrdmn/cargoship`, would pass too. To pin the exact release, pass
`--certificate-identity` with the tag instead, as the
[security policy](https://github.com/scttfrdmn/cargoship/blob/main/SECURITY.md)
does.

## Docker

Every release publishes a multi-arch image (`linux/amd64`, `linux/arm64`) to the
GitHub Container Registry as `ghcr.io/scttfrdmn/cargoship`, tagged `latest` and with
each release's version (without the `v`). Its entrypoint is `cargoship`, and it runs
as a non-root user, uid 65532, whose home is `/home/cargoship`.

Mount your data read-only and pass AWS credentials in the environment:

```bash
docker run --rm \
  -v "$PWD":/data:ro \
  -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_SESSION_TOKEN -e AWS_REGION \
  ghcr.io/scttfrdmn/cargoship:latest upload /data s3://my-bucket/archives/
```

Pin a release tag instead of `latest` for repeatable runs. Three things to know:

- **The files must be readable by uid 65532**, or the upload fails on the first file
  it can't open. If they aren't, run the container as yourself with
  `--user "$(id -u):$(id -g)" -e HOME=/tmp`. `HOME` has to move too, because the
  image's home directory belongs to uid 65532 and CargoShip writes its state files
  there.
- **To use `~/.aws` instead of environment variables**, mount it at
  `/home/cargoship/.aws:ro`, not `/root/.aws`. A credentials file is usually mode
  `0600` and owned by you, so uid 65532 can't read it; give the container a copy it
  can read, or use the environment variables above.
- **Give a stopped upload a minute to save.** On `SIGTERM` an upload saves its
  resume state before it exits, which can take up to 60 seconds: a save of the
  partial manifest in flight at the signal finishes first, then the upload saves
  its own, each bounded at 30 seconds. `docker stop` kills the container after 10
  seconds, and Kubernetes after 30. An upload killed before it saves is resumed
  from its last checkpoint, as after `kill -9`, so it uploads some files again.
  Allow at least 60 seconds: `docker stop --time 60`, `stop_grace_period: 60s` in
  a compose file, or `terminationGracePeriodSeconds: 60`.

For unattended backup agents built on this image, use `cargoship ghostship init`,
which writes a ready-made compose file; see the [fleet tutorial](/enterprise/fleet-tutorial).

## Verify

```bash
cargoship --version
```

## Next

- [AWS setup & credentials](/start/aws-setup) — the minimal IAM policy.
- [Interactive setup wizard](/guides/config/setup) — `cargoship setup`.
- [Your first upload](/start/first-upload).
