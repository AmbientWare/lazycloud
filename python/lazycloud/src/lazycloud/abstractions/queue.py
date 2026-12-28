from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any

from lazycloud.control import StorageObject
from lazycloud.values import decode_value, encode_value


@dataclass(slots=True)
class Queue(StorageObject):
    """A first-in, first-out queue of JSON values, created on the first put.

    ```python
    from lazycloud import Queue

    jobs = Queue("jobs")
    jobs.put("resize a.png")
    print(jobs.pop())
    ```
    """

    name: str
    workspace: str | None = field(default=None, kw_only=True)

    def __len__(self) -> int:
        return self._client.get_queue(self.name).size

    def put(self, value: Any) -> None:
        self._client.put_queue_messages(self.name, [encode_value(value)])

    def pop(self, default: Any = None) -> Any:
        """Remove and return the oldest value; `default` when the queue is empty."""
        message = self._client.pop_queue_message(self.name).message
        return default if message is None else decode_value(message)

    def peek(self, default: Any = None) -> Any:
        """The oldest value without removing it; `default` when the queue is empty."""
        message = self._client.peek_queue_message(self.name).message
        return default if message is None else decode_value(message)

    def empty(self) -> bool:
        return len(self) == 0

    def delete(self) -> None:
        self._client.delete_queue(self.name)


__all__ = ["Queue"]
