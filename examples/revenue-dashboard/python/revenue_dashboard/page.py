"""Render the dashboard as one HTML page, with the chart as inline SVG."""

from datetime import date, datetime
from html import escape
from pathlib import Path

from revenue_dashboard.models import CurrencySummary, Dashboard, DayPoint
from revenue_dashboard.totals import SYNC_MINUTES, WEEK_DAYS

# Stripe counts these currencies in whole units or in thousandths, not hundredths.
ZERO_DECIMAL = frozenset(
    {"bif", "clp", "djf", "gnf", "jpy", "kmf", "krw", "mga", "pyg", "rwf", "ugx", "vnd"}
    | {"vuv", "xaf", "xof", "xpf"}
)
THREE_DECIMAL = frozenset({"bhd", "jod", "kwd", "omr", "tnd"})
SYMBOLS = {"usd": "$", "eur": "€", "gbp": "£", "jpy": "¥"}

REFRESH_SECONDS = 300
FONTS = (
    "https://fonts.googleapis.com/css2?family=Instrument+Sans:wght@400..600"
    "&family=JetBrains+Mono:wght@400..600&display=swap"
)

CHART_HEIGHT = 244
PLOT_TOP = 44
PLOT_BOTTOM = 196
SLOT = 100
TICK_CHAR_WIDTH = 7

STYLE = (Path(__file__).parents[1] / "assets" / "style.css").read_text(encoding="utf-8")


def decimal_places(currency: str) -> int:
    return 0 if currency in ZERO_DECIMAL else 3 if currency in THREE_DECIMAL else 2


def format_money(cents: int, currency: str, *, fraction: bool = True) -> str:
    """`123450` is `$1,234.50` in `usd` and `1,234.50 SEK` in `sek`, by whole-number arithmetic."""
    places = decimal_places(currency)
    units, rest = divmod(abs(cents), 10**places)
    text = f"{units:,}" + (f".{rest:0{places}}" if places and fraction else "")
    sign = "-" if cents < 0 else ""
    symbol = SYMBOLS.get(currency)
    return f"{sign}{symbol}{text}" if symbol else f"{sign}{text} {currency.upper()}"


def format_time(moment: datetime) -> str:
    return f"{moment.day} {moment:%b %Y, %H:%M} UTC"


def format_day(day: date) -> str:
    return f"{day.day} {day:%b}"


def render_page(dashboard: Dashboard) -> str:
    several = len(dashboard.currencies) > 1
    if dashboard.refreshed_at is None:
        body = (
            '<section class="panel empty"><h2>No revenue yet</h2>'
            f"<p>The sync runs every {SYNC_MINUTES} minutes. To run it now:</p>"
            "<code>lazycloud run app:sync_revenue</code></section>"
        )
    elif not dashboard.currencies:
        body = (
            '<section class="panel empty"><h2>No sales or refunds</h2>'
            "<p>Stripe booked nothing in the last 14 days.</p></section>"
        )
    else:
        body = "".join(_currency(summary, titled=several) for summary in dashboard.currencies)
        body += (
            '<p class="quiet">Net is sales minus refunds. '
            "A refund counts on the day it was made.</p>"
        )
    return (
        '<!doctype html><html lang="en"><head><meta charset="utf-8">'
        '<meta name="viewport" content="width=device-width, initial-scale=1">'
        f'<meta name="robots" content="noindex"><meta http-equiv="refresh" '
        f'content="{REFRESH_SECONDS}"><title>Revenue</title>'
        f'<link rel="stylesheet" href="{escape(FONTS)}"><style>{STYLE}</style></head>'
        f"<body><main><header><h1>Revenue</h1>{_freshness(dashboard)}</header>{body}"
        "</main></body></html>"
    )


def _freshness(dashboard: Dashboard) -> str:
    failure, refreshed = dashboard.failure, dashboard.refreshed_at
    failed = (
        f" The latest sync failed at {format_time(failure.failed_at)}: {escape(failure.reason)}."
        if failure is not None
        else ""
    )
    if refreshed is None:
        return f'<p class="notice">No sync has finished.<span>{failed}</span></p>' if failed else ""
    if dashboard.stale or failure is not None:
        return (
            '<p class="notice">These numbers are not current. '
            f"<span>They stop at {format_time(refreshed)}.{failed}</span></p>"
        )
    return f'<p class="quiet">Refreshed {refreshed:%H:%M} UTC</p>'


def _currency(summary: CurrencySummary, *, titled: bool) -> str:
    split = len(summary.days) - WEEK_DAYS
    first, last = summary.days[0].day, summary.days[-1].day
    title = f'<h2 class="currency">{summary.currency.upper()}</h2>' if titled else ""
    return (
        f"{title}{_stats(summary)}"
        '<section class="panel"><header><h2>Net revenue per day</h2>'
        f'<p class="quiet">{format_day(first)} to {format_day(last)}, UTC days</p></header>'
        f'{_chart(summary)}</section><div class="tables">'
        f"{_table('Last 7 days', summary.days[split:], summary.currency)}"
        f"{_table('The 7 days before', summary.days[:split], summary.currency)}</div>"
    )


def _stats(summary: CurrencySummary) -> str:
    this_week, last_week = summary.this_week, summary.last_week

    def cell(label: str, value: str, note: str, tone: str = "") -> str:
        return f'<div><h3>{label}</h3><p class="{tone}">{value}</p><small>{note}</small></div>'

    def before(cents: int) -> str:
        return f"{format_money(cents, summary.currency)} the 7 days before"

    change = summary.change_percent
    if change is None:
        moved = cell("Change", "No comparison", "No sales in the 7 days before")
    elif change == 0:
        moved = cell("Change", "No change", "on the 7 days before")
    else:
        direction, tone = ("Up", "up") if change > 0 else ("Down", "down")
        moved = cell("Change", f"{direction} {abs(change):g}%", "on the 7 days before", tone)
    return (
        '<section class="stats">'
        + cell(
            "Net revenue, last 7 days",
            format_money(this_week.net_cents, summary.currency),
            before(last_week.net_cents),
            "figure",
        )
        + moved
        + cell(
            "Sales",
            format_money(this_week.sales_cents, summary.currency),
            before(last_week.sales_cents),
        )
        + cell(
            "Refunds",
            format_money(this_week.refunds_cents, summary.currency),
            before(last_week.refunds_cents),
        )
        + "</section>"
    )


def _tick_step(span: int) -> int:
    """The smallest of 1, 2 or 5 times a power of ten that covers `span` in five steps."""
    magnitude = 1
    while True:
        for factor in (1, 2, 5):
            if factor * magnitude * 5 >= span:
                return factor * magnitude
        magnitude *= 10


def _chart(summary: CurrencySummary) -> str:
    """Net revenue per day as a line over a zero baseline, so a day of net refunds dips below it."""
    currency, days = summary.currency, summary.days
    nets = [point.totals.net_cents for point in days]
    step = _tick_step(max(1, max(0, *nets) - min(0, *nets)))
    low = min(0, *nets) // step * step
    high = max(step, -(-max(nets) // step) * step)

    def y(cents: float) -> float:
        return PLOT_BOTTOM - (cents - low) * (PLOT_BOTTOM - PLOT_TOP) / (high - low)

    whole = step % 10 ** decimal_places(currency) == 0
    ticks = [
        (tick, format_money(tick, currency, fraction=not whole))
        for tick in range(low, high + 1, step)
    ]
    grid = "".join(
        f'<line class="{"grid" if tick else "zero"}" x1="0" x2="100%" '
        f'y1="{y(tick):.1f}" y2="{y(tick):.1f}"/>'
        f'<text class="value" x="-8" y="{y(tick) + 4:.1f}" text-anchor="end">{label}</text>'
        for tick, label in ticks
    )
    points = [(SLOT * index + SLOT / 2, y(net)) for index, net in enumerate(nets)]
    split = len(days) - WEEK_DAYS
    join = (SLOT * split, (points[split - 1][1] + points[split][1]) / 2)
    labels = "".join(
        f'<text x="{_percent(index, len(days))}" y="{PLOT_BOTTOM + 20}" text-anchor="middle">'
        f'{_weekday(point.day)}</text><text class="value" x="{_percent(index, len(days))}" '
        f'y="{PLOT_BOTTOM + 36}" text-anchor="middle">{point.day.day}</text>'
        for index, point in enumerate(days)
    )
    peak = nets.index(max(nets))
    anchor = "start" if peak < 2 else "end" if peak > len(days) - 3 else "middle"
    peak_label = (
        f'<text class="value peak" x="{_percent(peak, len(days))}" y="{points[peak][1] - 10:.1f}" '
        f'text-anchor="{anchor}">{format_money(nets[peak], currency)}</text>'
        if nets[peak] > 0
        else ""
    )
    gutter = 8 + TICK_CHAR_WIDTH * max(len(label) for _, label in ticks)
    return (
        f'<div class="plot" style="padding-left:{12 + gutter}px">'
        f'<svg width="100%" height="{CHART_HEIGHT}" role="img" '
        f'aria-label="Net revenue per day for the last {len(days)} days">{grid}'
        f'<line class="split" x1="50%" x2="50%" y1="0" y2="{PLOT_BOTTOM}"/>'
        '<text x="0" y="11">The 7 days before</text>'
        '<text x="50%" dx="8" y="11">Last 7 days</text>'
        f'<svg width="100%" height="{CHART_HEIGHT}" preserveAspectRatio="none" '
        f'viewBox="0 0 {SLOT * len(days)} {CHART_HEIGHT}"><defs>'
        '<linearGradient id="fill-after" x1="0" x2="0" y1="0" y2="1">'
        '<stop offset="0" stop-color="var(--brand)" stop-opacity="0.4"/>'
        '<stop offset="1" stop-color="var(--brand)" stop-opacity="0"/></linearGradient></defs>'
        f"{_series('before', [*points[:split], join], y(0))}"
        f"{_series('after', [join, *points[split:]], y(0))}"
        f"{_dots('before', points[:split])}{_dots('after', points[split:])}"
        f"{_hover(days, currency)}</svg>{labels}{peak_label}</svg></div>"
    )


def _weekday(day: date) -> str:
    name = f"{day:%a}"
    return f'{name[0]}<tspan class="wide">{name[1:]}</tspan>'


def _percent(index: int, count: int) -> str:
    return f"{(index + 0.5) * 100 / count:.2f}%"


def _series(week: str, points: list[tuple[float, float]], zero: float) -> str:
    line = "M" + "L".join(f"{x:.0f},{at:.1f}" for x, at in points)
    return (
        f'<path class="area {week}" d="{line}V{zero:.1f}H{points[0][0]:.0f}Z"/>'
        f'<path class="line {week}" d="{line}"/>'
    )


def _dots(week: str, points: list[tuple[float, float]]) -> str:
    return f'<path class="dot {week}" d="{"".join(f"M{x:.0f},{at:.1f}h0" for x, at in points)}"/>'


def _hover(days: list[DayPoint], currency: str) -> str:
    return "".join(
        f'<rect x="{SLOT * index}" width="{SLOT}" height="{CHART_HEIGHT}" fill="transparent">'
        f"<title>{point.day:%a} {format_day(point.day)}: "
        f"{format_money(point.totals.net_cents, currency)}</title></rect>"
        for index, point in enumerate(days)
    )


def _table(title: str, days: list[DayPoint], currency: str) -> str:
    def amount(cents: int) -> str:
        return f'<td class="{"" if cents else "none"}">{format_money(cents, currency)}</td>'

    rows = "".join(
        f'<tr><th scope="row">{point.day:%a} {format_day(point.day)}</th>'
        f"{amount(point.totals.sales_cents)}{amount(point.totals.refunds_cents)}"
        f"{amount(point.totals.net_cents)}</tr>"
        for point in reversed(days)
    )
    return (
        f'<section class="panel"><header><h2>{title}</h2></header><div class="scroll"><table>'
        "<thead><tr><th>Day</th><th>Sales</th><th>Refunds</th><th>Net</th></tr></thead>"
        f"<tbody>{rows}</tbody></table></div></section>"
    )
