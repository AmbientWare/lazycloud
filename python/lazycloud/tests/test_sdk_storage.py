from __future__ import annotations

from collections.abc import Iterator
from pathlib import Path

import pytest
from lazycloud.abstractions.volume import MULTIPART_THRESHOLD_BYTES
from lazycloud.exceptions import StorageTransferError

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

    Volume("files").files.upload(source, "dir/big.bin")

    sent = fake_api.calls("POST", f"{TEAM}/volumes/files/uploads/complete")[0].json()
    assert dropped == ["2"]
    assert sent["parts"] == [{"number": number, "etag": f'"etag-{number}"'} for number in planned]
    assert fake_api.calls("POST", f"{TEAM}/volumes/files/uploads/abort") == []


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
        Volume("files").files.download("notes", destination)
    assert destination.read_bytes() == b"original"
    assert list(tmp_path.iterdir()) == [destination]


@pytest.mark.parametrize("path", ["", ".", "./", "notes/..", "/", ".."])
def test_deleting_files_never_reaches_the_whole_volume(fake_api: FakeApi, path: str) -> None:
    with pytest.raises(ValueError, match="volume"):
        Volume("files").files.delete(path)
    assert fake_api.requests == []
