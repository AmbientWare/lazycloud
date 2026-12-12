from __future__ import annotations

import json
from collections.abc import Iterator
from pathlib import Path

import pytest
from lazycloud.abstractions.volume import MULTIPART_THRESHOLD_BYTES
from lazycloud.cli.main import start
from lazycloud.clients.storage import StorageTransferError

from lazycloud import Volume
from tests.api_server import TEAM, ApiRequest, FakeApi, Reply, StreamAborted, json_reply
from tests.records import NOW


@pytest.mark.usefixtures("no_sleep")
def test_a_part_whose_connection_drops_is_sent_again_and_the_upload_completes(
    fake_api: FakeApi, tmp_path: Path
) -> None:
    source = tmp_path / "big.bin"
    with source.open("wb") as file:
        file.truncate(MULTIPART_THRESHOLD_BYTES + 1)
    dropped: list[str] = []
    planned: list[int] = []

    @fake_api.route("POST", f"{TEAM}/volumes/files/uploads")
    def create(request: ApiRequest) -> Reply:
        body = request.json()
        size, part = int(body["size_bytes"]), int(body["part_size_bytes"])
        planned.extend(range(1, len(range(0, size, part)) + 1))
        parts: list[dict[str, object]] = [
            {
                "number": number,
                "offset": offset,
                "size_bytes": min(part, size - offset),
                "url": f"{fake_api.url}/part/{number}",
            }
            for number, offset in enumerate(range(0, size, part), start=1)
        ]
        return json_reply(
            {
                "upload_id": "upload-1",
                "path": body["path"],
                "part_size_bytes": part,
                "parts": parts,
                "expires_at": NOW,
            }
        )

    @fake_api.route("PUT", r"/part/\d+")
    def put(request: ApiRequest) -> Reply:
        number = request.path.rsplit("/", 1)[1]
        if number == "2" and not dropped:
            dropped.append(number)
            raise StreamAborted
        return 200, {"ETag": f'"etag-{number}"'}, b""

    @fake_api.route("POST", f"{TEAM}/volumes/files/uploads/complete")
    def complete(request: ApiRequest) -> Reply:
        return json_reply({"path": request.json()["path"], "size_bytes": 0, "is_dir": False})

    assert Volume("files").put(source, "dir/big.bin") == "files/dir/big.bin"

    sent = fake_api.calls("POST", f"{TEAM}/volumes/files/uploads/complete")[0].json()
    assert dropped == ["2"]
    assert sent["parts"] == [{"number": number, "etag": f'"etag-{number}"'} for number in planned]
    assert fake_api.calls("POST", f"{TEAM}/volumes/files/uploads/abort") == []


@pytest.mark.usefixtures("no_sleep")
def test_an_upload_the_object_store_keeps_dropping_fails_as_a_storage_transfer(
    fake_api: FakeApi, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    source = tmp_path / "small.txt"
    source.write_text("hello", encoding="utf-8")
    fake_api.route("POST", f"{TEAM}/volumes/files/files/url")(
        lambda request: json_reply({"url": f"{fake_api.url}/object", "expires_at": NOW})
    )

    @fake_api.route("PUT", "/object")
    def put(request: ApiRequest) -> Reply:
        raise StreamAborted

    with pytest.raises(SystemExit) as raised:
        start(["--json", "cp", str(source), "lazycloud://files/small.txt"])

    assert raised.value.code == 1
    assert json.loads(capsys.readouterr().err)["error"]["type"] == "storage_transfer_failed"


def test_a_file_that_shrinks_while_uploading_fails_naming_the_local_file(
    fake_api: FakeApi, tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    source = tmp_path / "big.bin"
    with source.open("wb") as file:
        file.truncate(MULTIPART_THRESHOLD_BYTES + 1)

    @fake_api.route("POST", f"{TEAM}/volumes/files/uploads")
    def create(request: ApiRequest) -> Reply:
        body = request.json()
        size = int(body["size_bytes"])
        with source.open("wb") as file:
            file.truncate(1)
        part: dict[str, object] = {
            "number": 1,
            "offset": 0,
            "size_bytes": size,
            "url": f"{fake_api.url}/part/1",
        }
        return json_reply(
            {
                "upload_id": "upload-1",
                "path": body["path"],
                "part_size_bytes": size,
                "parts": [part],
                "expires_at": NOW,
            }
        )

    @fake_api.route("PUT", "/part/1")
    def put(request: ApiRequest) -> Reply:
        raise StreamAborted

    fake_api.route("POST", f"{TEAM}/volumes/files/uploads/abort")(lambda request: (204, {}, b""))

    with pytest.raises(SystemExit) as raised:
        start(["--json", "cp", str(source), "lazycloud://files/big.bin"])

    assert raised.value.code == 1
    error = json.loads(capsys.readouterr().err)["error"]
    assert error["type"] == "local_file_changed"
    assert str(source) in error["message"]


@pytest.mark.usefixtures("no_sleep")
def test_an_interrupted_download_keeps_the_existing_file(fake_api: FakeApi, tmp_path: Path) -> None:
    destination = tmp_path / "notes"
    destination.write_bytes(b"original")
    fake_api.route("POST", f"{TEAM}/volumes/files/files/url")(
        lambda request: json_reply({"url": f"{fake_api.url}/object", "expires_at": NOW})
    )

    def broken() -> Iterator[bytes]:
        yield b"incomplete"
        raise StreamAborted

    fake_api.route("GET", "/object")(lambda _: (200, {}, broken()))
    with pytest.raises(StorageTransferError):
        Volume("files").get("notes", destination)
    assert destination.read_bytes() == b"original"
    assert list(tmp_path.iterdir()) == [destination]
