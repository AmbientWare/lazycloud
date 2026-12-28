from __future__ import annotations

import base64
from collections.abc import Iterator, MutableMapping
from dataclasses import dataclass, field
from typing import Any

from lazycloud.clients.api import pages
from lazycloud.contracts.api import ErrorCode, SetMapEntryRequest
from lazycloud.control import StorageObject, valid_request
from lazycloud.exceptions import ApiError
from lazycloud.values import decode_value, encode_value

MAX_MAP_TTL = 7 * 24 * 60 * 60
"""The longest a map entry can live, in seconds."""
_MISSING = object()


@dataclass(slots=True)
class Map(StorageObject, MutableMapping[str, Any]):
    """A dictionary of JSON values with per-key expiry, created on the first write.

    ```python
    from lazycloud import Map

    stock = Map("stock")
    stock["tea"] = 12
    stock.set("milk", 3, ttl=3600)
    print(stock.get("tea"))
    ```
    """

    name: str
    workspace: str | None = field(default=None, kw_only=True)

    def set(self, key: str, value: Any, ttl: int = MAX_MAP_TTL) -> None:
        """Write a key that expires after `ttl` seconds, at most 7 days; 0 never expires."""
        if not 0 <= ttl <= MAX_MAP_TTL:
            raise ValueError(f"a map entry's ttl must be from 0 to {MAX_MAP_TTL} seconds")
        request = valid_request(
            SetMapEntryRequest, value=base64.b64encode(encode_value(value)), ttl_seconds=ttl
        )
        self._client.set_map_entry(self.name, key, request)

    def get(self, key: str, default: Any = None) -> Any:
        try:
            entry = self._client.get_map_entry(self.name, key)
        except ApiError as exc:
            if exc.code is ErrorCode.not_found:
                return default
            raise
        return decode_value(entry.value)

    def delete_key(self, key: str) -> None:
        """Delete one key; `KeyError` when the map does not have it."""
        try:
            self._client.delete_map_entry(self.name, key)
        except ApiError as exc:
            if exc.code is ErrorCode.not_found:
                raise KeyError(key) from exc
            raise

    def delete(self) -> None:
        """Delete the map and everything in it."""
        self._client.delete_map(self.name)

    def __getitem__(self, key: str) -> Any:
        value = self.get(key, _MISSING)
        if value is _MISSING:
            raise KeyError(key)
        return value

    def __setitem__(self, key: str, value: Any) -> None:
        self.set(key, value)

    def __delitem__(self, key: str) -> None:
        self.delete_key(key)

    def __contains__(self, key: object) -> bool:
        return isinstance(key, str) and self.get(key, _MISSING) is not _MISSING

    def __iter__(self) -> Iterator[str]:
        for page in pages(lambda cursor: self._client.list_map_keys(self.name, cursor=cursor)):
            yield from page.keys

    def __len__(self) -> int:
        return self._client.get_map(self.name).count


__all__ = ["MAX_MAP_TTL", "Map"]
