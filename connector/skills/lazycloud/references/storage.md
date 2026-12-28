# Where data lives

| Data | Home |
| --- | --- |
| Files that last or that containers share, large results | `Volume` |
| Files in an S3-compatible bucket you already own | `CloudBucket` |
| A file to hand a person or another system by URL | `Artifact` |
| Work items found along the way | `Queue` |
| Progress, cursors, "have I seen this" flags | `Map` |
| A local filesystem a pod keeps | `Disk` |
| Records you query | A managed `Postgres` or `Valkey`, or your own database with its URL in a secret |
| Scratch files for one call | The container's disk, gone when it stops |

Queues and maps hold coordination state. They are not a system of record.
Their values travel as JSON, so programs in different languages can share them.

## Volumes

```python
reports = Volume("sales-reports", "/reports")


@app.function(volumes=[reports])
```

```go
var reports = lazycloud.Volume{Name: "sales-reports", MountPath: "/reports"}

lazycloud.FunctionOptions{Volumes: []lazycloud.VolumeMount{reports}}
```

Inside the workload `/reports` is a directory you read and write as usual.
Object storage sits behind it, which sets the rules:

- A file reaches other containers, and becomes durable, when its writer
  closes it.
- Two writers to one path don't merge and the last close wins. Give each call
  its own path, such as `/reports/<task-id>.json`. The ID is
  `lazycloud.current_task_id()`.
- There are no locks. Take turns through a queue or a map.
- Appending to a large file rewrites it. Write many small files.
- Write to `name.part`, then rename, so no reader sees half a file.
- A volume name means the same files anywhere in the workspace. A new name
  is a new, empty volume.
- Mounting reserves extra memory per container. Size `memory` with that in
  mind.

Keep weights out of the image. Download them into a volume once, in
`on_start`, and every later container reads them from there. A setup script
that seeds a volume goes behind `if __name__ == "__main__":` in Python, or in the
function you pass to `lazycloud.Main` in Go, so deploying never uploads.

Pass large inputs and outputs as a volume path or an artifact ID, not as an
argument or a return value. A small file or image can be a parameter,
`schema.File()` and `schema.Image()` in Python and `File` and `ImageFile` in Go.

## Artifacts

Saving an `Artifact` keeps a task's file after the container stops, and
`public_url()` on what `save()` returns shares it. Artifacts expire with the
plan's retention window, so anything kept longer goes in a volume.

## Queues and maps

- `pop()` hands an item to exactly one caller and has no acknowledgement. A
  worker that crashes after `pop()` loses the item. Work that needs a result or
  a retry is a function call (`.spawn()`), not a queue item.
- Checking a map for a key and setting it are two calls, so two workers can
  both pass the check. Use it for dedupe that tolerates a repeat, never for
  payments.
- Map keys expire unless their time to live is 0.

## A database

List a managed database in the workload's `databases` option and read its URL
from `db.url` (`db.URL()` in Go). Keep the URL of your own in a
secret. Connect in one module and open the connection in `on_start`, once per
container. Every container holds its own
connections, so `max_containers` times the pool size must fit under the
database's connection limit. Queries stay in the data access layer, as the
`structure` skill describes.

Docs: `https://docs.lazycloud.dev/concepts/volumes.md`,
`/concepts/queues-maps.md`, `/concepts/artifacts.md`, `/concepts/disks.md`,
`/concepts/databases.md`.
