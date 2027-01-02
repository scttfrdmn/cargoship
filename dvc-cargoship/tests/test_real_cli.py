"""The plugin against the real ``cargoship`` binary and the Substrate emulator.

Every other test here mocks the CLI. ``test_integration.py`` drives a fake
``cargoship`` script that implements the CLI the plugin *assumed*, not the real
one. That is how the plugin came to fail against the v0.46 binary in three ways
with the whole suite green (#1240): ``ls`` was always empty, a pull 404ed, and
a batched push uploaded a manifest with no files and exited 0.

These tests need two binaries, named by environment variables:

``CARGOSHIP_TEST_BIN``
    A built ``cargoship``: ``go build -o cargoship ./cmd/cargoship``.
``CARGOSHIP_TEST_EMULATOR``
    The emulator launcher:
    ``go build -tags e2e -o substrate-emulator ./tests/emulator``.

Without them the tests are skipped, unless ``CARGOSHIP_REQUIRE_REAL_CLI=1``
(set in CI), which turns a missing binary into a failure. Nothing here can
reach AWS: the CLI runs with an empty HOME, no AWS config or credentials files,
dummy credentials and the emulator as its only endpoint.
"""

from __future__ import annotations

import hashlib
import os
import subprocess
import uuid
from typing import Dict, Iterator

import pytest

from dvc_cargoship import CargoShipFileSystem
from dvc_cargoship.cli import CargoShipCLIError

_BUCKET = "dvc-plugin-real-cli"


def _binary(var: str) -> str:
    path = os.environ.get(var, "")
    if path and os.access(path, os.X_OK):
        return path
    msg = f"{var} is not set to an executable (see this module's docstring)"
    if os.environ.get("CARGOSHIP_REQUIRE_REAL_CLI") == "1":
        pytest.fail(msg)
    pytest.skip(msg)


@pytest.fixture(scope="module")
def emulator() -> Iterator[str]:
    """Run the emulator for this module and return its endpoint URL."""
    proc = subprocess.Popen(
        [_binary("CARGOSHIP_TEST_EMULATOR"), "-bucket", _BUCKET],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        text=True,
    )
    try:
        url = proc.stdout.readline().strip() if proc.stdout else ""
        if not url.startswith("http://127.0.0.1:"):
            pytest.fail(f"emulator did not start (exit {proc.poll()}, printed {url!r})")
        yield url
    finally:
        if proc.stdin:
            proc.stdin.close()  # the launcher serves until stdin closes
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


@pytest.fixture
def cargoship(emulator: str, tmp_path, monkeypatch) -> str:
    """Point the CLI at the emulator, with an empty home, and return its path."""
    home = tmp_path / "home"
    home.mkdir()
    for name in ("AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_SESSION_TOKEN"):
        monkeypatch.delenv(name, raising=False)
    for name, value in {
        "HOME": str(home),
        "USERPROFILE": str(home),
        "XDG_CONFIG_HOME": str(home / ".config"),
        "XDG_DATA_HOME": str(home / ".local" / "share"),
        "AWS_CONFIG_FILE": os.devnull,
        "AWS_SHARED_CREDENTIALS_FILE": os.devnull,
        "AWS_EC2_METADATA_DISABLED": "true",
        "AWS_ENDPOINT_URL": emulator,
        "AWS_ACCESS_KEY_ID": "test",
        "AWS_SECRET_ACCESS_KEY": "test",
        "AWS_REGION": "us-east-1",
    }.items():
        monkeypatch.setenv(name, value)
    return _binary("CARGOSHIP_TEST_BIN")


def _remote(cargoship: str, *, batch: bool) -> CargoShipFileSystem:
    """A remote under a fresh prefix of the emulator bucket."""
    return CargoShipFileSystem(
        bucket=_BUCKET,
        prefix=f"dvc/{uuid.uuid4().hex[:12]}",
        cargoship_bin=cargoship,
        small_file_threshold="10MB" if batch else 0,
        skip_instance_cache=True,
    )


def _cache_files(tmp_path, count: int) -> Dict[str, bytes]:
    """Write *count* files laid out like a DVC 3 cache; return key -> content."""
    out: Dict[str, bytes] = {}
    for i in range(count):
        body = f"cargoship-test dvc object {i}\n".encode()
        if i == 0:
            body += bytes(range(256)) * 8  # binary content survives too
        md5 = hashlib.md5(body).hexdigest()
        key = f"files/md5/{md5[:2]}/{md5[2:]}"
        path = tmp_path / "cache" / key
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(body)
        out[key] = body
    return out


def _url(fs: CargoShipFileSystem, key: str) -> str:
    return f"cargoship://{fs._bucket}/{fs._prefix}/{key}"


@pytest.mark.parametrize("batch", [False, True], ids=["per-file", "batched"])
def test_push_then_pull_round_trips(cargoship, tmp_path, batch):
    """put_file, then ls, exists, info, get_file and get_files see every file."""
    fs = _remote(cargoship, batch=batch)
    objects = _cache_files(tmp_path, 3)
    for key in objects:
        fs.put_file(str(tmp_path / "cache" / key), _url(fs, key))
    fs.flush_batch()

    listed = {e["name"]: e for e in fs.ls(_url(fs, ""), detail=True)}
    assert sorted(listed) == sorted(_url(fs, k) for k in objects)
    for key, body in objects.items():
        entry = listed[_url(fs, key)]
        assert entry["size"] == len(body)
        assert entry["md5"] == hashlib.md5(body).hexdigest()
        assert fs.exists(_url(fs, key))

    key, body = next(iter(objects.items()))
    one = tmp_path / "pulled" / "one"
    fs.get_file(_url(fs, key), str(one))
    assert one.read_bytes() == body

    keys = list(objects)
    dests = [str(tmp_path / "pulled" / f"many-{i}") for i in range(len(keys))]
    fs.get_files([_url(fs, k) for k in keys], dests)
    for key, dest in zip(keys, dests):
        with open(dest, "rb") as fh:
            assert fh.read() == objects[key]


def test_later_push_adds_to_the_remote(cargoship, tmp_path):
    """Each push is its own upload; the remote is all of them, not the latest."""
    fs = _remote(cargoship, batch=False)
    objects = _cache_files(tmp_path, 2)
    first, second = list(objects)
    fs.put_file(str(tmp_path / "cache" / first), _url(fs, first))
    fs.put_file(str(tmp_path / "cache" / second), _url(fs, second))
    assert fs.exists(_url(fs, first))
    assert fs.exists(_url(fs, second))
    assert sorted(fs.ls(_url(fs, ""), detail=False)) == sorted(_url(fs, k) for k in objects)


def test_close_flushes_a_pending_batch(cargoship, tmp_path):
    fs = _remote(cargoship, batch=True)
    (key, body), = _cache_files(tmp_path, 1).items()
    fs.put_file(str(tmp_path / "cache" / key), _url(fs, key))
    fs.close()

    other = CargoShipFileSystem(
        bucket=_BUCKET, prefix=fs._prefix, cargoship_bin=cargoship, skip_instance_cache=True
    )
    assert other.exists(_url(fs, key))
    assert other.info(_url(fs, key))["size"] == len(body)


def test_missing_file_is_not_found(cargoship, tmp_path):
    fs = _remote(cargoship, batch=False)
    assert fs.ls(_url(fs, ""), detail=False) == []
    assert not fs.exists(_url(fs, "files/md5/00/missing"))
    with pytest.raises(FileNotFoundError):
        fs.info(_url(fs, "files/md5/00/missing"))
    with pytest.raises(FileNotFoundError):
        fs.get_file(_url(fs, "files/md5/00/missing"), str(tmp_path / "out"))


def test_unreachable_remote_is_an_error_not_empty(cargoship):
    """A remote the CLI can't read must raise, not look like an empty cache."""
    fs = CargoShipFileSystem(
        bucket="no-such-bucket-1240",
        prefix="dvc",
        cargoship_bin=cargoship,
        skip_instance_cache=True,
    )
    with pytest.raises(CargoShipCLIError):
        fs.ls("cargoship://no-such-bucket-1240/dvc", detail=False)
