"""Tests for CargoShipCLI subprocess wrapper."""

from __future__ import annotations

import json
import subprocess
from unittest.mock import MagicMock, patch

import pytest

from dvc_cargoship.cli import CargoShipCLI, CargoShipCLIError, parse_json, relative_key, upload_url


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------


def _make_completed(returncode: int = 0, stdout: str = "", stderr: str = "") -> subprocess.CompletedProcess:
    result = MagicMock(spec=subprocess.CompletedProcess)
    result.returncode = returncode
    result.stdout = stdout
    result.stderr = stderr
    return result


# ---------------------------------------------------------------------------
# CargoShipCLI.find()
# ---------------------------------------------------------------------------


class TestFind:
    def test_find_returns_cli_when_binary_on_path(self):
        with patch("dvc_cargoship.cli.shutil.which", return_value="/usr/local/bin/cargoship"):
            cli = CargoShipCLI.find()
        assert cli.binary == "/usr/local/bin/cargoship"

    def test_find_raises_when_binary_missing(self):
        with patch("dvc_cargoship.cli.shutil.which", return_value=None):
            with pytest.raises(FileNotFoundError, match="cargoship binary not found"):
                CargoShipCLI.find()

    def test_find_custom_binary_name(self):
        with patch("dvc_cargoship.cli.shutil.which", return_value="/opt/bin/cs") as mock_which:
            cli = CargoShipCLI.find(binary="cs")
        mock_which.assert_called_once_with("cs")
        assert cli.binary == "/opt/bin/cs"


# ---------------------------------------------------------------------------
# CargoShipCLI.run()
# ---------------------------------------------------------------------------


class TestRun:
    def test_run_success(self):
        cli = CargoShipCLI(binary="cargoship")
        completed = _make_completed(returncode=0, stdout="ok")
        with patch("dvc_cargoship.cli.subprocess.run", return_value=completed) as mock_run:
            result = cli.run("upload", "src", "s3://b/p")
        mock_run.assert_called_once()
        cmd_arg = mock_run.call_args[0][0]
        assert cmd_arg == ["cargoship", "upload", "src", "s3://b/p"]
        assert result is completed

    def test_run_raises_on_nonzero_exit(self):
        cli = CargoShipCLI(binary="cargoship")
        completed = _make_completed(returncode=1, stderr="boom")
        with patch("dvc_cargoship.cli.subprocess.run", return_value=completed):
            with pytest.raises(CargoShipCLIError, match="exit 1"):
                cli.run("upload", "src", "s3://b/p")

    def test_run_check_false_no_raise(self):
        cli = CargoShipCLI(binary="cargoship")
        completed = _make_completed(returncode=1)
        with patch("dvc_cargoship.cli.subprocess.run", return_value=completed):
            result = cli.run("list", "s3://b/p", check=False)
        assert result.returncode == 1

    def test_run_merges_env(self):
        cli = CargoShipCLI(binary="cargoship")
        completed = _make_completed()
        with patch("dvc_cargoship.cli.subprocess.run", return_value=completed) as mock_run:
            with patch("dvc_cargoship.cli.os.environ", {"PATH": "/usr/bin"}):
                cli.run("list", "s3://b/p", env={"MY_VAR": "1"})
        call_kwargs = mock_run.call_args[1]
        assert call_kwargs["env"]["MY_VAR"] == "1"
        assert call_kwargs["env"]["PATH"] == "/usr/bin"

    def test_run_pipes_stdout_and_stderr(self):
        cli = CargoShipCLI(binary="cargoship")
        completed = _make_completed()
        with patch("dvc_cargoship.cli.subprocess.run", return_value=completed) as mock_run:
            cli.run("list", "s3://b/p")
        call_kwargs = mock_run.call_args[1]
        assert call_kwargs["stdout"] == subprocess.PIPE
        assert call_kwargs["stderr"] == subprocess.PIPE
        assert call_kwargs["text"] is True


# ---------------------------------------------------------------------------
# CargoShipCLI.upload()
# ---------------------------------------------------------------------------

def _upload_result(upload_id: str = "20261201-abcd1234", **extra) -> str:
    """What `cargoship upload --json` prints on stdout (#1279)."""
    return json.dumps({
        "upload_id": upload_id, "bucket": "b", "prefix": "p",
        "manifest_key": f"p/uploads/{upload_id}/manifest.json.gz",
        "files": 1, "bytes": 1, "chunks": 0, "direct": True, "storage_class": "STANDARD",
        "skipped": {"symlinks": 0, "special": 0}, **extra,
    }) + "\n"


# What `cargoship upload --json` prints when it has written a manifest.
_UPLOADED = _upload_result()


def _manifest(source: str, *paths: str, **extra) -> str:
    """`cargoship info --json` output for a manifest of *paths* under *source*."""
    files = [{"path": f"{source}/{p}", "size": 1, "content_hash": "h-" + p} for p in paths]
    return json.dumps({"source_path": source, "files": files, **extra})


class TestUpload:
    def _cli(self, stdout: str = _UPLOADED):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(return_value=_make_completed(stdout=stdout))
        return cli

    def test_basic_upload(self):
        cli = self._cli()
        cli.upload("/data", "s3://b/p")
        cli.run.assert_called_once_with("upload", "/data", "s3://b/p", "--json", "--quiet")

    def test_returns_upload_id(self):
        assert self._cli().upload("/data", "s3://b/p") == "20261201-abcd1234"

    def test_upload_id_from_the_json_not_the_progress_line(self):
        # #1279: the ID is the result object's, whatever a progress line says.
        out = "✅ Manifest uploaded: s3://b/p/uploads/u-old/manifest.json.gz (1 files, 0 chunks)\n"
        cli = self._cli(stdout=_upload_result("u-9"))
        cli.run.return_value.stderr = out
        assert cli.upload("/data", "s3://b") == "u-9"

    def test_log_lines_before_the_json_are_refused(self):
        # A CLI before v0.47.0 logged to stdout (#894); its output is refused
        # (#3171), not searched for the JSON.
        out = "10:46PM INFO cargoship: First run detected\n" + _UPLOADED
        with pytest.raises(CargoShipCLIError, match="is not JSON.*v0.47.0 or later"):
            self._cli(stdout=out).upload("/data", "s3://b/p")

    def test_no_upload_id_is_an_error(self):
        # An incremental upload with nothing to upload makes none.
        with pytest.raises(CargoShipCLIError, match="reported no upload ID"):
            self._cli(stdout=_upload_result("", unchanged=True)).upload("/data", "s3://b/p")

    def test_no_json_is_an_error(self):
        with pytest.raises(CargoShipCLIError, match="is not JSON"):
            self._cli(stdout="done\n").upload("/data", "s3://b/p")

    def test_cli_without_upload_json_names_the_version(self):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(side_effect=CargoShipCLIError(
            "cargoship upload /data s3://b/p --json failed (exit 2):\nstdout: \n"
            'stderr: ERROR error executing command, quitting error="usage error: unknown flag: --json"'))
        with pytest.raises(CargoShipCLIError, match="needs CargoShip v0.47.0 or later"):
            cli.upload("/data", "s3://b/p")

    def test_other_failures_pass_through(self):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(side_effect=CargoShipCLIError("cargoship upload failed (exit 1): bucket b is not accessible"))
        with pytest.raises(CargoShipCLIError, match="not accessible"):
            cli.upload("/data", "s3://b/p")

    def test_incremental_flag(self):
        cli = self._cli()
        cli.upload("/data", "s3://b/p", incremental=True)
        args = cli.run.call_args[0]
        assert "--incremental" in args

    def test_prev_manifest_flag(self):
        cli = self._cli()
        cli.upload("/data", "s3://b/p", prev_manifest="/tmp/mf.json")
        args = cli.run.call_args[0]
        assert "--prev-manifest" in args
        assert "/tmp/mf.json" in args

    def test_generate_dvc_files_flag(self):
        cli = self._cli()
        cli.upload("/data", "s3://b/p", generate_dvc_files=True)
        args = cli.run.call_args[0]
        assert "--generate-dvc-files" in args

    def test_quiet_false(self):
        cli = self._cli()
        cli.upload("/data", "s3://b/p", quiet=False)
        args = cli.run.call_args[0]
        assert "--quiet" not in args


class TestUploadExpectKeys:
    """#1240: upload skips what it can't archive and exits 0, so a push checks
    the manifest it wrote against what it staged."""

    def _cli(self, manifest: str):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(side_effect=[_make_completed(stdout=_UPLOADED), _make_completed(stdout=manifest)])
        return cli

    def test_all_recorded(self):
        cli = self._cli(_manifest("/stage", "files/md5/ab/c1", "files/md5/cd/e2"))
        assert cli.upload("/stage", "s3://b/p", expect_keys=["files/md5/ab/c1", "files/md5/cd/e2"]) == "20261201-abcd1234"
        assert cli.run.call_args_list[1][0] == ("info", "s3://b/p/uploads/20261201-abcd1234", "--json")

    def test_fewer_recorded_fails(self):
        cli = self._cli(_manifest("/stage"))
        with pytest.raises(CargoShipCLIError, match=r"recorded 0 of the 2 file\(s\) staged; missing: a, b"):
            cli.upload("/stage", "s3://b/p", expect_keys=["a", "b"])

    def test_unreadable_manifest_fails(self):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(side_effect=[_make_completed(stdout=_UPLOADED), CargoShipCLIError("404")])
        with pytest.raises(CargoShipCLIError):
            cli.upload("/stage", "s3://b/p", expect_keys=["a"])


# ---------------------------------------------------------------------------
# JSON output and keys
# ---------------------------------------------------------------------------


class TestParseJSON:
    def test_plain(self):
        assert parse_json('{"a": 1}') == {"a": 1}

    def test_surrounding_whitespace(self):
        assert parse_json('\n  [{"a": 1}]\n') == [{"a": 1}]

    def test_log_lines_before_the_json_are_refused(self):
        # #894: a CLI before v0.47.0 logged to stdout before the JSON. Its
        # output is refused (#3171), naming the release that fixed it.
        out = '10:46PM INFO cargoship: First run detected, creating default context\n[{"a": 1}]\n'
        with pytest.raises(CargoShipCLIError, match=r"(?s)is not JSON.*v0\.47\.0 or later.*First run detected"):
            parse_json(out)

    def test_no_json(self):
        with pytest.raises(CargoShipCLIError, match="is not JSON"):
            parse_json("nothing here")


class TestRelativeKey:
    def test_under_source(self):
        assert relative_key({"source_path": "/stage/"}, "/stage/files/md5/ab/c") == "files/md5/ab/c"

    def test_windows_paths(self):
        assert relative_key({"source_path": "C:\\stage"}, "C:\\stage\\files\\x") == "files/x"

    def test_outside_source(self):
        assert relative_key({"source_path": "/stage"}, "/other/x") == "other/x"

    def test_upload_url(self):
        assert upload_url("s3://b/p/", "u1") == "s3://b/p/uploads/u1"
        assert upload_url("s3://b", "u1") == "s3://b/uploads/u1"


# ---------------------------------------------------------------------------
# CargoShipCLI.list_uploads() / list_files() / locate()
# ---------------------------------------------------------------------------


def _remote_cli(uploads: dict, listing=None):
    """A CLI whose `dataset list` names *uploads* (id -> info JSON), newest first."""
    cli = CargoShipCLI(binary="cargoship")
    if listing is None:
        listing = json.dumps([{"dataset_id": u, "head_upload_id": u} for u in uploads])

    def run(*args, **_):
        if args[:2] == ("dataset", "list"):
            return _make_completed(stdout=listing)
        if args[0] == "info":
            return _make_completed(stdout=uploads[args[1].rsplit("/", 1)[1]])
        raise AssertionError(f"unexpected cargoship {args}")

    cli.run = MagicMock(side_effect=run)
    return cli


class TestListUploads:
    def test_ids_newest_first(self):
        cli = _remote_cli({"u2": "{}", "u1": "{}"})
        assert cli.list_uploads("s3://b/p") == ["u2", "u1"]
        cli.run.assert_called_once_with("dataset", "list", "s3://b/p", "--json")

    def test_empty_remote(self):
        assert _remote_cli({}, listing="[]\n").list_uploads("s3://b/p") == []

    def test_unreadable_remote_raises(self):
        # The old list_files swallowed this and the remote looked empty (#1240).
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(side_effect=CargoShipCLIError("NoSuchBucket"))
        with pytest.raises(CargoShipCLIError):
            cli.list_uploads("s3://b/p")

    def test_not_a_list_raises(self):
        with pytest.raises(CargoShipCLIError, match="not a list"):
            _remote_cli({}, listing='{"a": 1}').list_uploads("s3://b/p")


class TestListFiles:
    def test_union_of_uploads_with_relative_keys(self):
        cli = _remote_cli({
            "u2": _manifest("/tmp/stage-2", "files/md5/cd/e2"),
            "u1": _manifest("/tmp/stage-1", "files/md5/ab/c1"),
        })
        got = {e["path"]: e for e in cli.list_files("s3://b/p")}
        assert set(got) == {"files/md5/ab/c1", "files/md5/cd/e2"}
        assert got["files/md5/ab/c1"]["upload_id"] == "u1"
        assert got["files/md5/ab/c1"]["recorded_path"] == "/tmp/stage-1/files/md5/ab/c1"
        assert got["files/md5/ab/c1"]["content_hash"] == "h-files/md5/ab/c1"

    def test_newest_upload_wins_a_key(self):
        cli = _remote_cli({"u2": _manifest("/s2", "k"), "u1": _manifest("/s1", "k")})
        (entry,) = cli.list_files("s3://b/p")
        assert entry["upload_id"] == "u2"

    def test_one_upload(self):
        cli = _remote_cli({"u1": _manifest("/s1", "a", "b")})
        assert sorted(e["path"] for e in cli.list_files("s3://b/p", upload_id="u1")) == ["a", "b"]
        cli.run.assert_called_once_with("info", "s3://b/p/uploads/u1", "--json")

    def test_manifest_without_files(self):
        assert _remote_cli({"u1": json.dumps({"upload_id": "u1"})}).list_files("s3://b/p") == []

    def test_manifest_is_read_once(self):
        cli = _remote_cli({"u1": _manifest("/s1", "a")})
        cli.list_files("s3://b/p")
        cli.list_files("s3://b/p")
        infos = [c for c in cli.run.call_args_list if c[0][0] == "info"]
        assert len(infos) == 1

    def test_locate(self):
        cli = _remote_cli({"u1": _manifest("/s1", "a", "b")})
        assert cli.locate("s3://b/p", ["b", "/zz"]) == {"b": ("u1", "/s1/b")}


# ---------------------------------------------------------------------------
# CargoShipCLI.info()
# ---------------------------------------------------------------------------


class TestInfo:
    def _cli(self, stdout: str = "{}", returncode: int = 0):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(return_value=_make_completed(returncode=returncode, stdout=stdout))
        return cli

    def test_returns_parsed_dict(self):
        data = {"upload_id": "u-1", "file_count": 5}
        cli = self._cli(stdout=json.dumps(data))
        result = cli.info("s3://b/p/uploads/u-1")
        assert result == data
        cli.run.assert_called_once_with("info", "s3://b/p/uploads/u-1", "--json")

    def test_upload_id_names_the_upload_url(self):
        # #1240: `info` refuses s3://b/p, and --upload-id doesn't rescue it.
        cli = self._cli()
        cli.info("s3://b/p", upload_id="u-42")
        cli.run.assert_called_once_with("info", "s3://b/p/uploads/u-42", "--json")

    def test_raises_on_cli_error(self):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(side_effect=CargoShipCLIError("fail"))
        with pytest.raises(CargoShipCLIError):
            cli.info("s3://b/p/uploads/u")

    def test_raises_on_invalid_json(self):
        with pytest.raises(CargoShipCLIError):
            self._cli(stdout="bad-json").info("s3://b/p/uploads/u")

    def test_raises_when_not_a_manifest(self):
        with pytest.raises(CargoShipCLIError, match="not a manifest"):
            self._cli(stdout="[1]").info("s3://b/p/uploads/u")


# ---------------------------------------------------------------------------
# CargoShipCLI.restore()
# ---------------------------------------------------------------------------


class TestRestore:
    def _cli(self):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(return_value=_make_completed())
        return cli

    def test_basic_restore(self):
        cli = self._cli()
        cli.restore("s3://b/p/uploads/u", "/tmp/out")
        args = cli.run.call_args[0]
        assert args == ("restore", "s3://b/p/uploads/u", "/tmp/out")

    def test_file_path_flag(self):
        cli = self._cli()
        cli.restore("s3://b/p/uploads/u", "/tmp/out", file_path="data/a.txt")
        args = cli.run.call_args[0]
        assert "--file" in args
        assert "data/a.txt" in args

    def test_content_hash_flag(self):
        cli = self._cli()
        cli.restore("s3://b/p/uploads/u", "/tmp/out", content_hash="deadbeef")
        args = cli.run.call_args[0]
        assert "--hash" in args
        assert "deadbeef" in args

    def test_upload_id_names_the_upload_url(self):
        # #1240: restore has no --upload-id flag; the upload is in the URL.
        cli = self._cli()
        cli.restore("s3://b/p", "/tmp/out", upload_id="u-99")
        args = cli.run.call_args[0]
        assert args == ("restore", "s3://b/p/uploads/u-99", "/tmp/out")
        assert "--upload-id" not in args

    def test_flatten_flag(self):
        cli = self._cli()
        cli.restore("s3://b/p", "/tmp/out", upload_id="u", file_path="/s/a/b", flatten=True)
        args = cli.run.call_args[0]
        assert args[-1] == "--flatten"

    def test_raises_on_failure(self):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(side_effect=CargoShipCLIError("not found"))
        with pytest.raises(CargoShipCLIError):
            cli.restore("s3://b/p/uploads/u", "/tmp/out", file_path="missing.txt")


# ---------------------------------------------------------------------------
# CargoShipCLI.upload() — project_id and tags (Issue #183)
# ---------------------------------------------------------------------------


class TestUploadProjectAndTags:
    def _cli(self):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(return_value=_make_completed(stdout=_UPLOADED))
        return cli

    def test_project_id_flag(self):
        cli = self._cli()
        cli.upload("/src", "s3://b/p", project_id="dvc_cache")
        args = cli.run.call_args[0]
        assert "--project" in args
        assert "dvc_cache" in args

    def test_no_project_flag_when_omitted(self):
        cli = self._cli()
        cli.upload("/src", "s3://b/p")
        args = cli.run.call_args[0]
        assert "--project" not in args

    def test_single_tag(self):
        cli = self._cli()
        cli.upload("/src", "s3://b/p", project_id="dvc_cache", tags={"dvc_cache": "true"})
        args = cli.run.call_args[0]
        assert "--tag" in args
        assert "dvc_cache=true" in args

    def test_multiple_tags(self):
        cli = self._cli()
        cli.upload(
            "/src",
            "s3://b/p",
            project_id="dvc_cache",
            tags={"dvc_cache": "true", "dvc_operation": "push"},
        )
        args = cli.run.call_args[0]
        assert args.count("--tag") == 2
        assert "dvc_cache=true" in args
        assert "dvc_operation=push" in args

    def test_no_tag_flags_without_project(self):
        # Issue #1172: tags are recorded only on cost records, which need a
        # project, and `cargoship upload` warns about --tag without --project.
        # The remote passes its DVC tags on every push, so every push warned.
        cli = self._cli()
        cli.upload("/src", "s3://b/p", tags={"dvc_cache": "true", "dvc_operation": "push"})
        args = cli.run.call_args[0]
        assert "--tag" not in args
        assert "--project" not in args

    def test_no_tag_flags_when_omitted(self):
        cli = self._cli()
        cli.upload("/src", "s3://b/p")
        args = cli.run.call_args[0]
        assert "--tag" not in args


# ---------------------------------------------------------------------------
# CargoShipCLI.budget_status() (Issue #183)
# ---------------------------------------------------------------------------


class TestBudgetStatus:
    def _cli(self, stdout="{}"):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(return_value=MagicMock(returncode=0, stdout=stdout))
        return cli

    def test_returns_empty_when_project_id_is_none(self):
        cli = self._cli()
        assert cli.budget_status(None) == {}
        cli.run.assert_not_called()

    def test_calls_budget_status_with_json_flag(self):
        cli = self._cli('{"max_budget": 100}')
        cli.budget_status("dvc_cache")
        args = cli.run.call_args[0]
        assert args == ("budget", "status", "dvc_cache", "--json")

    def test_returns_parsed_dict(self):
        cli = self._cli('{"max_budget": 100.0, "current_spend": 42.5}')
        result = cli.budget_status("proj")
        assert result == {"max_budget": 100.0, "current_spend": 42.5}

    def test_returns_empty_on_cli_error(self):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(side_effect=CargoShipCLIError("no budget"))
        assert cli.budget_status("proj") == {}

    def test_returns_empty_on_invalid_json(self):
        cli = self._cli("not-json")
        assert cli.budget_status("proj") == {}

    def test_returns_empty_when_json_is_not_dict(self):
        cli = self._cli("[1, 2, 3]")
        assert cli.budget_status("proj") == {}


# ---------------------------------------------------------------------------
# CargoShipCLI.cost_estimate() (Issue #183)
# ---------------------------------------------------------------------------


class TestCostEstimate:
    def _cli(self, stdout="{}"):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(return_value=MagicMock(returncode=0, stdout=stdout))
        return cli

    def test_passes_size_as_bytes_with_B_suffix(self):
        cli = self._cli('{"total_cost": 0.01}')
        cli.cost_estimate(10_485_760)
        args = cli.run.call_args[0]
        assert "--size" in args
        size_idx = args.index("--size")
        assert args[size_idx + 1] == "10485760B"

    def test_passes_storage_class(self):
        cli = self._cli("{}")
        cli.cost_estimate(1024, storage_class="GLACIER")
        args = cli.run.call_args[0]
        assert "--storage-class" in args
        sc_idx = args.index("--storage-class")
        assert args[sc_idx + 1] == "GLACIER"

    def test_passes_region(self):
        cli = self._cli("{}")
        cli.cost_estimate(1024, region="eu-west-1")
        args = cli.run.call_args[0]
        assert "--region" in args
        r_idx = args.index("--region")
        assert args[r_idx + 1] == "eu-west-1"

    def test_passes_json_flag(self):
        cli = self._cli("{}")
        cli.cost_estimate(1024)
        args = cli.run.call_args[0]
        assert "--json" in args

    def test_returns_parsed_dict(self):
        cli = self._cli('{"total_cost": 0.0042, "currency": "USD"}')
        result = cli.cost_estimate(1024)
        assert result == {"total_cost": 0.0042, "currency": "USD"}

    def test_returns_empty_on_cli_error(self):
        cli = CargoShipCLI(binary="cargoship")
        cli.run = MagicMock(side_effect=CargoShipCLIError("no pricing"))
        assert cli.cost_estimate(1024) == {}

    def test_returns_empty_on_invalid_json(self):
        cli = self._cli("bad json")
        assert cli.cost_estimate(1024) == {}

    def test_default_storage_class_is_standard(self):
        cli = self._cli("{}")
        cli.cost_estimate(1024)
        args = cli.run.call_args[0]
        sc_idx = args.index("--storage-class")
        assert args[sc_idx + 1] == "STANDARD"
