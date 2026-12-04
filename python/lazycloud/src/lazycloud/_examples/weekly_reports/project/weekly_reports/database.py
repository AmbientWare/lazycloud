"""Run the report's SQL files against Postgres in a read-only transaction."""

from datetime import UTC, date, datetime, time
from pathlib import Path
from typing import Any

import psycopg
from psycopg.rows import dict_row

from weekly_reports.models import Figures, ProductSales, Totals, Week

QUERIES = Path(__file__).parent / "queries"

type Connection = psycopg.Connection[dict[str, Any]]


def load_figures(database_url: str, week: Week) -> Figures:
    with psycopg.connect(database_url, connect_timeout=10, row_factory=dict_row) as connection:
        connection.read_only = True
        connection.execute("SET LOCAL statement_timeout = '30s'")
        return Figures(
            week=week,
            totals=_totals(connection, week),
            previous=_totals(connection, week.previous()),
            top_products=[
                ProductSales.model_validate(row)
                for row in _rows(connection, "top_products.sql", week)
            ],
        )


def _totals(connection: Connection, week: Week) -> Totals:
    return Totals.model_validate(_rows(connection, "totals.sql", week)[0])


def _rows(connection: Connection, query: str, week: Week) -> list[dict[str, Any]]:
    sql = (QUERIES / query).read_bytes()
    bounds = {"start": _midnight_utc(week.start), "end": _midnight_utc(week.end)}
    return connection.execute(sql, bounds).fetchall()


def _midnight_utc(day: date) -> datetime:
    return datetime.combine(day, time.min, UTC)
