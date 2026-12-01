"""The .dvc sidecars cargoship writes must load in DVC 3 as DVC 3 entries.

`cargoship dvc export` and `upload --generate-dvc-files` record each file's
MD5 over its raw bytes. DVC 3 reads an out without ``hash: md5`` as a DVC 2
entry ("md5-dos2unix", hashed after converting a text file's CRLF line endings
to LF), so a CRLF text file looked modified (#1189).

The sidecar checked here is the Go generator's golden file,
pkg/manifest/testdata/dvc_files/simple.dvc, which
TestGenerateDVCFiles_SingleFile pins byte for byte. It is loaded with the DVC
this plugin depends on.
"""

from __future__ import annotations

import hashlib
import shutil
from pathlib import Path

import pytest

dvc_repo = pytest.importorskip("dvc.repo")

GOLDEN = Path(__file__).resolve().parents[2] / "pkg" / "manifest" / "testdata" / "dvc_files" / "simple.dvc"


@pytest.mark.skipif(not GOLDEN.exists(), reason="needs the cargoship source tree")
def test_generated_sidecar_is_a_dvc3_md5_entry(tmp_path: Path) -> None:
    dvc_repo.Repo.init(str(tmp_path), no_scm=True)
    # simple.dvc records data.csv: 3 bytes, MD5 acbd18db4cc2f85cedef654fccc4a4d8.
    (tmp_path / "data.csv").write_bytes(b"foo")
    shutil.copy(GOLDEN, tmp_path / "data.csv.dvc")

    repo = dvc_repo.Repo(str(tmp_path))
    stages = list(repo.index.stages)
    assert len(stages) == 1
    (out,) = stages[0].outs
    assert out.hash_name == "md5", "DVC 3 read the sidecar as a DVC 2 (md5-dos2unix) entry"
    assert out.hash_info.value == "acbd18db4cc2f85cedef654fccc4a4d8"
    assert not out.changed_checksum()


@pytest.mark.skipif(not GOLDEN.exists(), reason="needs the cargoship source tree")
def test_crlf_text_file_is_not_modified(tmp_path: Path) -> None:
    # The same sidecar shape for a CRLF text file, recorded with the MD5 of its
    # raw bytes, as cargoship records it.
    data = b"line one\r\nline two\r\n"
    digest = hashlib.md5(data).hexdigest()  # noqa: S324 - DVC's content hash
    sidecar = GOLDEN.read_text().replace("data.csv", "crlf.txt")
    sidecar = sidecar.replace("acbd18db4cc2f85cedef654fccc4a4d8", digest).replace("size: 3", f"size: {len(data)}")

    dvc_repo.Repo.init(str(tmp_path), no_scm=True)
    (tmp_path / "crlf.txt").write_bytes(data)
    (tmp_path / "crlf.txt.dvc").write_text(sidecar)

    repo = dvc_repo.Repo(str(tmp_path))
    (out,) = list(repo.index.stages)[0].outs
    assert out.hash_name == "md5"
    assert not out.changed_checksum(), "DVC 3 hashed the CRLF file as md5-dos2unix"
