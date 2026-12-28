from __future__ import annotations


def start() -> None:
    try:
        from lazycloud.cli.main import start as run
    except KeyboardInterrupt:
        raise SystemExit(130) from None
    run()
