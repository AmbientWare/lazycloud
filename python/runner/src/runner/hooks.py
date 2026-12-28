from __future__ import annotations

import os
import sys

from lazycloud._shared.lifecycle import AttemptContext, LifecycleHookName, StartupContext

from runner.handler_loading import load_handler
from runner.invocation import resolve
from runner.protocol_models import LifecycleHooks


def _call(reference: str, context: object) -> None:
    resolve(load_handler(reference)(context))


def startup_context(handler: str) -> StartupContext:
    return StartupContext(
        workspace=os.environ.get("LAZYCLOUD_WORKSPACE", ""),
        container_id=os.environ.get("CONTAINER_ID", ""),
        container_hostname=os.environ.get("HOSTNAME", ""),
        handler=handler,
    )


def run_startup_hooks(hooks: LifecycleHooks, handler: str) -> None:
    context = startup_context(handler)
    for reference in hooks.on_start or ():
        _call(reference, context)


def run_task_hooks(hooks: LifecycleHooks, hook: LifecycleHookName, context: AttemptContext) -> None:
    _run_logged(getattr(hooks, hook.value), context)


def run_stop_hooks(hooks: LifecycleHooks, handler: str) -> None:
    _run_logged(hooks.on_stop, startup_context(handler))


def _run_logged(references: list[str] | None, context: object) -> None:
    for reference in references or ():
        try:
            _call(reference, context)
        except KeyboardInterrupt:
            raise
        except BaseException as exc:
            print(
                f"lifecycle hook failed: {reference}: {type(exc).__name__}: {exc}",
                file=sys.stderr,
                flush=True,
            )


__all__ = ["run_startup_hooks", "run_stop_hooks", "run_task_hooks", "startup_context"]
