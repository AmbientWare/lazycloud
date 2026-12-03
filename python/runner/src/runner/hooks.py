from __future__ import annotations

import os
import sys
from collections.abc import Callable
from typing import Any

from lazycloud._shared.lifecycle import (
    LifecycleHookName,
    LifecycleStartupContext,
    LifecycleTaskContext,
)

from runner.handler_loading import load_handler
from runner.invocation import resolve
from runner.protocol_models import LifecycleHooks


def _call(reference: str, context: object) -> None:
    hook: Callable[..., Any] = load_handler(reference)
    target = getattr(hook, "func", hook)
    resolve(target(context))


def startup_context(handler: str) -> LifecycleStartupContext:
    return LifecycleStartupContext(
        workspace_name=os.environ.get("LAZYCLOUD_WORKSPACE", ""),
        container_id=os.environ.get("CONTAINER_ID", ""),
        container_hostname=os.environ.get("HOSTNAME", ""),
        handler=handler,
    )


def run_startup_hooks(hooks: LifecycleHooks, handler: str) -> None:
    context = startup_context(handler)
    for reference in hooks.on_start or ():
        _call(reference, context)


def run_task_hooks(
    hooks: LifecycleHooks, hook: LifecycleHookName, context: LifecycleTaskContext
) -> None:
    context = context.model_copy(update={"hook": hook})
    for reference in getattr(hooks, hook.value) or ():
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


__all__ = ["run_startup_hooks", "run_task_hooks", "startup_context"]
