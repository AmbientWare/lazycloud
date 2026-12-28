"""Send one run's report to each channel at most once, across retries."""

from collections.abc import Callable, Mapping, MutableMapping
from typing import Any

from weekly_reports.models import Channel, Report, RunRecord

Build = Callable[[], Report]
Send = Callable[[Report], None]


class DeliveryError(RuntimeError):
    pass


def send_once(
    run_id: str,
    runs: MutableMapping[str, Any],
    *,
    build: Build,
    senders: Mapping[Channel, Send],
) -> RunRecord:
    """Build the run's report once and send it to every channel that lacks it.

    The report is saved before anything is sent, and each channel is recorded
    once it accepts the report. A retry of the same run sends the saved report
    to the channels that failed and skips the ones that already have it.
    """
    stored = runs.get(run_id)
    if stored is None:
        record = RunRecord(report=build())
        runs[run_id] = record.model_dump(mode="json")
    else:
        record = RunRecord.model_validate(stored)
    failures: list[str] = []
    for channel, send in senders.items():
        if channel in record.delivered:
            continue
        try:
            send(record.report)
        except DeliveryError as exc:
            failures.append(f"{channel.value}: {exc}")
            continue
        record.delivered.append(channel)
        runs[run_id] = record.model_dump(mode="json")
    if failures:
        raise DeliveryError("; ".join(failures))
    return record
