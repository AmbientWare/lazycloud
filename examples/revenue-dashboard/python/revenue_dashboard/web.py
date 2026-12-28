"""The page and the JSON behind it."""

from collections.abc import Mapping
from datetime import UTC, datetime
from typing import Any

from fastapi import FastAPI, Response
from fastapi.responses import HTMLResponse

from revenue_dashboard.models import Dashboard, load_ledger
from revenue_dashboard.page import render_page
from revenue_dashboard.totals import summarize

NO_STORE = {"Cache-Control": "no-store"}


def create_api(store: Mapping[str, Any]) -> FastAPI:
    api = FastAPI(title="Revenue dashboard", docs_url=None, redoc_url=None, openapi_url=None)

    def current() -> Dashboard:
        return summarize(load_ledger(store), now=datetime.now(UTC))

    @api.get("/")
    def page() -> HTMLResponse:
        return HTMLResponse(render_page(current()), headers=NO_STORE)

    @api.get("/api/revenue")
    def revenue(response: Response) -> Dashboard:
        response.headers.update(NO_STORE)
        return current()

    return api
