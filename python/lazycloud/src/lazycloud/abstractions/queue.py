from __future__ import annotations

from dataclasses import dataclass
from typing import Any

from lazycloud.control import StorageControlBinding
from lazycloud.values import decode_value, encode_value


@dataclass(slots=True)
class Queue(StorageControlBinding):
    """A first-in, first-out queue of JSON values, created on the first put."""

    name: str
    workspace: str | None = None

    def __len__(self) -> int:
        return self.control_client.get_queue(self.name).size

    def put(self, value: Any) -> bool:
        self.control_client.put_queue_messages(self.name, [encode_value(value)])
        return True

    def pop(self, default: Any = None) -> Any:
        """Remove and return the oldest value; `default` when the queue is empty."""
        message = self.control_client.pop_queue_message(self.name).message
        return default if message is None else decode_value(message)

    def peek(self, default: Any = None) -> Any:
        """The oldest value without removing it; `default` when the queue is empty."""
        message = self.control_client.peek_queue_message(self.name).message
        return default if message is None else decode_value(message)

    def empty(self) -> bool:
        return len(self) == 0

    def delete(self) -> None:
        self.control_client.delete_queue(self.name)


__all__ = ["Queue"]
