"""The app every language's conformance app calls and is called by."""

from __future__ import annotations

from lazycloud.session.deployment import DeploymentClient

import lazycloud

app = lazycloud.App("conformance_reference")

IMAGE = lazycloud.Image(python_version="3.12")


@app.function(image=IMAGE)
def add(a: int, b: int = 2) -> int:
    return a + b


@app.function(image=IMAGE)
def total(start: int, /, *amounts: int) -> int:
    return start + sum(amounts)


@app.function(image=IMAGE)
def answer(name: str) -> list[object]:
    values, jobs = lazycloud.Map(name), lazycloud.Queue(name)
    seen = [values["mine"], jobs.pop()]
    values["theirs"] = {"from": "reference", "none": None}
    jobs.put([1, 2.5, "✓"])
    return seen


@app.function(image=IMAGE)
def call_out(target: str, name: str, a: int, b: int) -> object:
    client = DeploymentClient()
    return client.submit(client.get(name, app=target), a, kwargs={"b": b}).result(wait=True)
