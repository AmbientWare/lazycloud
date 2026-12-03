"""The page, the JSON behind it and the sign-in that guards both."""

import os
import time
from collections.abc import Mapping
from datetime import UTC, datetime
from typing import Any
from urllib.parse import parse_qs

from fastapi import FastAPI, HTTPException, Request, status
from fastapi.responses import HTMLResponse, RedirectResponse, Response

from revenue_dashboard.auth import (
    SESSION_SECONDS,
    bearer_matches,
    key_matches,
    new_session,
    session_valid,
)
from revenue_dashboard.models import Dashboard, load_ledger
from revenue_dashboard.page import render_login, render_page
from revenue_dashboard.totals import summarize

SESSION_COOKIE = "revenue_session"
NO_STORE = {"Cache-Control": "no-store"}


def create_api(store: Mapping[str, Any], key_name: str) -> FastAPI:
    api = FastAPI(title="Revenue dashboard", docs_url=None, redoc_url=None, openapi_url=None)

    def signed_in(request: Request) -> bool:
        key = os.environ[key_name]
        return session_valid(
            key, request.cookies.get(SESSION_COOKIE), now=time.time()
        ) or bearer_matches(request.headers.get("authorization"), key)

    def current() -> Dashboard:
        return summarize(load_ledger(store), now=datetime.now(UTC))

    @api.get("/")
    def page(request: Request) -> Response:
        if not signed_in(request):
            return RedirectResponse("/login", status.HTTP_303_SEE_OTHER)
        return HTMLResponse(render_page(current()), headers=NO_STORE)

    @api.get("/api/revenue")
    def revenue(request: Request, response: Response) -> Dashboard:
        if not signed_in(request):
            raise HTTPException(
                status.HTTP_401_UNAUTHORIZED,
                "sign in, or send the dashboard key as a bearer token",
                headers={"WWW-Authenticate": "Bearer"},
            )
        response.headers.update(NO_STORE)
        return current()

    @api.get("/login")
    def login_form() -> HTMLResponse:
        return HTMLResponse(render_login(failed=False))

    @api.post("/login")
    async def login(request: Request) -> Response:
        fields = parse_qs((await request.body()).decode("utf-8", errors="replace"))
        key = os.environ[key_name]
        if not key_matches(fields.get("key", [""])[0], key):
            return HTMLResponse(render_login(failed=True), status.HTTP_401_UNAUTHORIZED)
        response = RedirectResponse("/", status.HTTP_303_SEE_OTHER)
        response.set_cookie(
            SESSION_COOKIE,
            new_session(key, now=time.time()),
            max_age=SESSION_SECONDS,
            httponly=True,
            secure=True,
            samesite="lax",
        )
        return response

    return api
