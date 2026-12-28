from __future__ import annotations

from collections.abc import Iterator
from pathlib import Path

import pytest
from lazycloud.abstractions.volume import MULTIPART_THRESHOLD_BYTES
from lazycloud.contracts.api import ErrorCode
from lazycloud.exceptions import ApiError, StorageTransferError

from lazycloud import Volume
from tests.api_server import (
    TEAM,
    ApiRequest,
    FakeApi,
    Reply,
    StreamAborted,
    error_reply,
    json_reply,
)
from tests.cli import invoke_cli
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

    Volume("files").files.upload(source, "dir/big.bin")

    sent = fake_api.calls("POST", f"{TEAM}/volumes/files/uploads/complete")[0].json()
    assert dropped == ["2"]
    assert sent["parts"] == [{"number": number, "etag": f'"etag-{number}"'} for number in planned]
    assert fake_api.calls("POST", f"{TEAM}/volumes/files/uploads/abort") == []


def _serve_file_urls(api: FakeApi) -> None:
    api.route("POST", f"{TEAM}/volumes/files/files/url")(
        lambda _: json_reply({"url": f"{api.url}/object", "expires_at": NOW})
    )


@pytest.mark.usefixtures("no_sleep")
def test_an_interrupted_download_keeps_the_existing_file(fake_api: FakeApi, tmp_path: Path) -> None:
    destination = tmp_path / "notes"
    destination.write_bytes(b"original")
    _serve_file_urls(fake_api)

    def broken() -> Iterator[bytes]:
        yield b"incomplete"
        raise StreamAborted

    fake_api.route("GET", "/object")(lambda _: (200, {}, broken()))
    with pytest.raises(StorageTransferError):
        Volume("files").files.download("notes", destination)
    assert destination.read_bytes() == b"original"
    assert list(tmp_path.iterdir()) == [destination]


@pytest.mark.parametrize("read", [True, False], ids=["read", "download"])
def test_reading_a_missing_volume_file_raises_the_platforms_error(
    fake_api: FakeApi, tmp_path: Path, read: bool
) -> None:
    files = Volume("files").files
    _serve_file_urls(fake_api)
    fake_api.route("GET", "/object")(lambda _: error_reply("not_found", "no file gone", 404))

    with pytest.raises(ApiError, match="no file gone") as failed:
        _ = files.read("gone") if read else files.download("gone", tmp_path / "gone")

    assert failed.value.code is ErrorCode.not_found


def test_a_file_copied_to_a_folder_of_a_volume_keeps_its_name(
    fake_api: FakeApi, tmp_path: Path
) -> None:
    (tmp_path / "a.txt").write_text("alpha", encoding="utf-8")
    _serve_file_urls(fake_api)
    fake_api.route("PUT", "/object")(lambda _: (200, {}, b""))

    for destination in ("files/docs/", "files/docs"):
        copied = invoke_cli("volume", "cp", str(tmp_path / "a.txt"), destination)
        assert copied.exit_code == 0, copied.output

    asked = fake_api.calls("POST", f"{TEAM}/volumes/files/files/url")
    assert [request.json()["path"] for request in asked] == ["docs/a.txt", "docs"]
