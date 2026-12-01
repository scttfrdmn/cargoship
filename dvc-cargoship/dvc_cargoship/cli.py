"""CargoShipCLI: subprocess wrapper around the ``cargoship`` binary.

All public methods translate to ``cargoship <subcommand>`` invocations and
raise :class:`CargoShipCLIError` on non-zero exit codes.

A remote ``s3://bucket/prefix`` holds one CargoShip upload per push, each at
``s3://bucket/prefix/uploads/<id>`` (``s3://bucket/uploads/<id>`` at a bucket
root). ``info`` and ``restore`` take that per-upload URL: they refuse the bare
remote URL (#1240), so every call here that reads an upload names it.
"""

from __future__ import annotations

import json
import os
import shutil
import subprocess
import threading
from typing import Any, Dict, Iterable, List, Optional, Tuple


class CargoShipCLIError(Exception):
    """Raised when a ``cargoship`` subprocess command fails or its output can't be read."""


def upload_url(destination: str, upload_id: str) -> str:
    """Return the URL of upload *upload_id* under *destination* (``s3://bucket/prefix``)."""
    return f"{destination.rstrip('/')}/uploads/{upload_id}"


def parse_json(stdout: str) -> Any:
    """Parse a ``--json`` command's stdout, skipping log lines printed before it.

    Before v0.47.0 the CLI logged to stdout, so its first run in a fresh home
    printed a log line ahead of the JSON (#894). The document is taken from the
    first line that starts one.
    """
    try:
        return json.loads(stdout)
    except json.JSONDecodeError:
        pass
    decoder = json.JSONDecoder()
    lines = stdout.splitlines(keepends=True)
    for i, line in enumerate(lines):
        if line.lstrip().startswith(("{", "[")):
            try:
                value, _ = decoder.raw_decode("".join(lines[i:]).lstrip())
                return value
            except json.JSONDecodeError:
                continue
    raise CargoShipCLIError(f"no JSON in cargoship output:\n{stdout}")


def relative_key(manifest: Dict[str, Any], recorded_path: str) -> str:
    """Return *recorded_path* relative to the directory the upload was made from.

    Manifests record each file's absolute source path; the remote's keys are
    relative to the staging directory that was uploaded.
    """
    path = recorded_path.replace("\\", "/")
    root = str(manifest.get("source_path", "")).replace("\\", "/").rstrip("/")
    if root and path.startswith(root + "/"):
        return path[len(root) + 1:]
    return path.lstrip("/")


class CargoShipCLI:
    """Locate and invoke the ``cargoship`` binary.

    Usage::

        cli = CargoShipCLI.find()               # discovers binary on PATH
        upload_id = cli.upload("/data", "s3://my-bucket/pfx")
        entries = cli.list_files("s3://my-bucket/pfx")

    All methods raise :class:`CargoShipCLIError` on non-zero exit codes.
    Pass ``check=False`` to :meth:`run` to suppress that behaviour and
    inspect the return code yourself.
    """

    def __init__(self, binary: str = "cargoship") -> None:
        self.binary = binary
        # Uploads are immutable, so a manifest read once is good for good.
        self._manifests: Dict[str, Dict[str, Any]] = {}
        self._manifests_lock = threading.Lock()

    # ------------------------------------------------------------------
    # Discovery
    # ------------------------------------------------------------------

    @classmethod
    def find(cls, binary: str = "cargoship") -> "CargoShipCLI":
        """Return a :class:`CargoShipCLI` pointing at the binary on PATH.

        Raises :class:`FileNotFoundError` when the binary cannot be found.
        """
        resolved = shutil.which(binary)
        if resolved is None:
            raise FileNotFoundError(
                f"cargoship binary not found on PATH. "
                f"Install it from https://github.com/scttfrdmn/cargoship/releases"
            )
        return cls(binary=resolved)

    # ------------------------------------------------------------------
    # Raw execution
    # ------------------------------------------------------------------

    def run(
        self,
        *args: str,
        check: bool = True,
        env: Optional[Dict[str, str]] = None,
    ) -> subprocess.CompletedProcess:
        """Execute ``cargoship <args>`` and return the :class:`subprocess.CompletedProcess`.

        Parameters
        ----------
        *args:
            Arguments forwarded to the ``cargoship`` binary.
        check:
            When *True* (default) raise :class:`CargoShipCLIError` if the
            process exits with a non-zero code.
        env:
            Extra environment variables merged on top of the current process
            environment.
        """
        cmd = [self.binary, *args]
        merged_env: Dict[str, str] = {**os.environ, **(env or {})}
        result = subprocess.run(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=merged_env,
        )
        if check and result.returncode != 0:
            raise CargoShipCLIError(
                f"cargoship {' '.join(args)} failed "
                f"(exit {result.returncode}):\n"
                f"stdout: {result.stdout}\n"
                f"stderr: {result.stderr}"
            )
        return result

    # ------------------------------------------------------------------
    # High-level commands
    # ------------------------------------------------------------------

    def upload(
        self,
        source_dir: str,
        destination: str,
        *,
        incremental: bool = False,
        prev_manifest: Optional[str] = None,
        generate_dvc_files: bool = False,
        quiet: bool = True,
        project_id: Optional[str] = None,
        tags: Optional[Dict[str, str]] = None,
        expect_keys: Optional[Iterable[str]] = None,
    ) -> str:
        """Upload *source_dir* to *destination* (``s3://bucket/prefix``).

        Returns the new upload's ID, read from the result object
        ``upload --json`` prints (#1279). That needs CargoShip v0.47.0 or
        later; an older binary rejects ``--json`` and this raises
        :class:`CargoShipCLIError` saying so.

        Parameters
        ----------
        source_dir:
            Local directory to upload.
        destination:
            S3 destination URL (``s3://bucket/prefix``).
        incremental:
            Pass ``--incremental`` to skip unchanged files.
        prev_manifest:
            Path to previous manifest for incremental comparison
            (``--prev-manifest <path>``).
        generate_dvc_files:
            Pass ``--generate-dvc-files`` to emit ``.dvc`` sidecars.
        quiet:
            Pass ``--quiet`` to suppress progress output.
        project_id:
            Project ID for cost tracking (``--project <id>``).
            DVC remotes typically use ``"dvc_cache"``.
        tags:
            Custom key/value tags recorded in cost entries
            (``--tag key=value``, one flag per pair).
            DVC remotes automatically add ``dvc_cache=true`` and
            ``dvc_operation=push``. Passed only with *project_id*: cost
            entries are kept per project, so without one the tags are
            recorded nowhere, and ``cargoship upload`` warns about them.
        expect_keys:
            Paths, relative to *source_dir*, that the upload must record.
            After the upload, its manifest is read back and any missing key
            raises :class:`CargoShipCLIError`. ``upload`` skips what it can't
            archive (a symlink, for one) and still exits 0, so without this
            check a push can record nothing and look successful (#1240).
        """
        args: List[str] = ["upload", source_dir, destination, "--json"]
        if incremental:
            args.append("--incremental")
        if prev_manifest is not None:
            args += ["--prev-manifest", prev_manifest]
        if generate_dvc_files:
            args.append("--generate-dvc-files")
        if quiet:
            args.append("--quiet")
        if project_id is not None:
            args += ["--project", project_id]
            # Issue #1172: tags only mean something on a project's cost records.
            for key, value in (tags or {}).items():
                args += ["--tag", f"{key}={value}"]
        try:
            result = self.run(*args)
        except CargoShipCLIError as exc:
            if "unknown flag: --json" in str(exc):
                raise CargoShipCLIError(
                    f"{self.binary} has no 'upload --json': dvc-cargoship needs CargoShip v0.47.0 or later"
                ) from exc
            raise
        data = parse_json(result.stdout)
        upload_id = data.get("upload_id") if isinstance(data, dict) else None
        if not upload_id:
            # An incremental upload with nothing to upload reports
            # "unchanged" and makes no upload.
            raise CargoShipCLIError(
                f"cargoship upload to {destination} reported no upload ID:\n"
                f"stdout: {result.stdout}\nstderr: {result.stderr}"
            )
        if expect_keys is not None:
            self._check_recorded(destination, upload_id, expect_keys)
        return upload_id

    def _check_recorded(self, destination: str, upload_id: str, keys: Iterable[str]) -> None:
        """Raise unless upload *upload_id* records every one of *keys*."""
        wanted = {k.replace("\\", "/").lstrip("/") for k in keys}
        recorded = {e["path"] for e in self.upload_files(destination, upload_id)}
        missing = sorted(wanted - recorded)
        if missing:
            shown = ", ".join(missing[:5]) + (f" and {len(missing) - 5} more" if len(missing) > 5 else "")
            raise CargoShipCLIError(
                f"upload {upload_url(destination, upload_id)} recorded "
                f"{len(wanted) - len(missing)} of the {len(wanted)} file(s) staged; missing: {shown}"
            )

    def budget_status(
        self,
        project_id: Optional[str] = None,
    ) -> Dict[str, Any]:
        """Return budget status for *project_id* as a dict.

        Calls ``cargoship budget status <project_id> --json``.

        Returns an empty dict when no budget is configured, the project does
        not exist, or the ``cargoship`` binary is unavailable / not
        authenticated.
        """
        if project_id is None:
            return {}
        try:
            result = self.run("budget", "status", project_id, "--json")
            data = parse_json(result.stdout)
        except CargoShipCLIError:
            return {}
        return data if isinstance(data, dict) else {}

    def cost_estimate(
        self,
        size_bytes: int,
        storage_class: str = "STANDARD",
        region: str = "us-west-2",
    ) -> Dict[str, Any]:
        """Return a cost estimate for uploading *size_bytes* bytes.

        Calls ``cargoship cost estimate --size <bytes>B --storage-class <sc>
        --region <r> --json``.

        Returns an empty dict on failure (e.g. no AWS credentials or network
        unavailable) so that callers can treat a missing estimate as zero cost.
        """
        args: List[str] = [
            "cost", "estimate",
            "--size", f"{size_bytes}B",
            "--storage-class", storage_class,
            "--region", region,
            "--json",
        ]
        try:
            result = self.run(*args)
            data = parse_json(result.stdout)
        except CargoShipCLIError:
            return {}
        return data if isinstance(data, dict) else {}

    def list_uploads(self, destination: str) -> List[str]:
        """Return the IDs of the uploads under *destination*, newest first.

        Calls ``cargoship dataset list <destination> --json``. Each upload the
        remote makes is its own dataset, so the datasets' head uploads are
        its uploads. Raises :class:`CargoShipCLIError` when the remote can't
        be listed: an unreadable remote is not an empty one.
        """
        result = self.run("dataset", "list", destination, "--json")
        data = parse_json(result.stdout)
        if data is None:
            return []
        if not isinstance(data, list):
            raise CargoShipCLIError(f"cargoship dataset list printed {type(data).__name__}, not a list")
        return [str(d["head_upload_id"]) for d in data if isinstance(d, dict) and d.get("head_upload_id")]

    def info(
        self,
        destination: str,
        upload_id: Optional[str] = None,
    ) -> Dict[str, Any]:
        """Return the manifest of an upload as a dict.

        *destination* is the upload's URL (``s3://bucket/prefix/uploads/<id>``),
        or the remote's ``s3://bucket/prefix`` with *upload_id*. Calls
        ``cargoship info <url> --json``; raises :class:`CargoShipCLIError` on
        failure.
        """
        url = upload_url(destination, upload_id) if upload_id else destination
        with self._manifests_lock:
            cached = self._manifests.get(url)
        if cached is not None:
            return cached
        result = self.run("info", url, "--json")
        manifest = parse_json(result.stdout)
        if not isinstance(manifest, dict):
            raise CargoShipCLIError(f"cargoship info {url} printed {type(manifest).__name__}, not a manifest")
        with self._manifests_lock:
            self._manifests[url] = manifest
        return manifest

    def upload_files(self, destination: str, upload_id: str) -> List[Dict[str, Any]]:
        """Return the file entries of one upload under *destination*.

        Each entry is the manifest's (``path``, ``size``, ``content_hash``...)
        with ``path`` made relative to the uploaded directory, plus
        ``upload_id`` and ``recorded_path`` (the path as the manifest holds it).
        """
        manifest = self.info(destination, upload_id=upload_id)
        entries: List[Dict[str, Any]] = []
        for f in manifest.get("files") or []:
            if not isinstance(f, dict) or not f.get("path"):
                continue
            entry = dict(f)
            entry["recorded_path"] = f["path"]
            entry["path"] = relative_key(manifest, str(f["path"]))
            entry["upload_id"] = upload_id
            entries.append(entry)
        return entries

    def list_files(
        self,
        destination: str,
        upload_id: Optional[str] = None,
    ) -> List[Dict[str, Any]]:
        """Return the file entries stored under *destination* (``s3://bucket/prefix``).

        With *upload_id*, the files of that upload; otherwise those of every
        upload under *destination*, since each push is an upload of its own.
        A path stored by more than one upload is taken from the newest. See
        :meth:`upload_files` for the entries' keys.

        Raises :class:`CargoShipCLIError` when the remote can't be read, rather
        than returning an empty list a caller would take for an empty cache.
        """
        ids = [upload_id] if upload_id else self.list_uploads(destination)
        by_path: Dict[str, Dict[str, Any]] = {}
        for uid in ids:
            for entry in self.upload_files(destination, uid):
                by_path.setdefault(entry["path"], entry)
        return list(by_path.values())

    def locate(self, destination: str, keys: Iterable[str]) -> Dict[str, Tuple[str, str]]:
        """Map each of *keys* stored under *destination* to (upload ID, recorded path).

        Keys the remote doesn't hold are left out.
        """
        wanted = {k.replace("\\", "/").lstrip("/") for k in keys}
        return {
            e["path"]: (e["upload_id"], e["recorded_path"])
            for e in self.list_files(destination)
            if e["path"] in wanted
        }

    def restore(
        self,
        destination: str,
        target_dir: str,
        *,
        file_path: Optional[str] = None,
        content_hash: Optional[str] = None,
        upload_id: Optional[str] = None,
        flatten: bool = False,
    ) -> None:
        """Restore files from an upload into *target_dir*.

        Parameters
        ----------
        destination:
            The upload's URL (``s3://bucket/prefix/uploads/<id>``), or the
            remote's ``s3://bucket/prefix`` with *upload_id*.
        target_dir:
            Local directory to restore files into.
        file_path:
            Restore a specific file (``--file <path>``): its recorded path, a
            unique path suffix or a unique file name.
        content_hash:
            Restore the file matching this MD5 hash (``--hash <md5>``).
        upload_id:
            The upload to restore from, under *destination*.
        flatten:
            Pass ``--flatten``: write files into *target_dir* by file name
            instead of recreating their directories.
        """
        url = upload_url(destination, upload_id) if upload_id else destination
        args: List[str] = ["restore", url, target_dir]
        if file_path is not None:
            args += ["--file", file_path]
        if content_hash is not None:
            args += ["--hash", content_hash]
        if flatten:
            args.append("--flatten")
        self.run(*args)

