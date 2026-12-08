# SDK abstractions

`abstractions` owns the objects users declare and call: apps, functions,
endpoints, images, volumes, disks, databases, secrets, pods and sandboxes.

- Encode call arguments and results through `lazycloud._invocation`; no
  abstraction has its own encoding.
- Report progress through `lazycloud.terminal` and `lazycloud.progress`,
  never by writing to stdout.
