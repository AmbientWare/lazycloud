"""Render the dashboard and the sign-in form as HTML, with the chart as inline SVG."""

from datetime import date, datetime
from html import escape

from revenue_dashboard.models import CurrencySummary, Dashboard, DayPoint
from revenue_dashboard.totals import WEEK_DAYS

# Stripe counts these currencies in whole units or in thousandths, not hundredths.
ZERO_DECIMAL = frozenset(
    {"bif", "clp", "djf", "gnf", "jpy", "kmf", "krw", "mga", "pyg", "rwf", "ugx", "vnd"}
    | {"vuv", "xaf", "xof", "xpf"}
)
THREE_DECIMAL = frozenset({"bhd", "jod", "kwd", "omr", "tnd"})

REFRESH_SECONDS = 300
CHART_WIDTH = 560
PLOT_TOP = 24
PLOT_BOTTOM = 150
BAR_WIDTH = 24
BAR_RADIUS = 4

STYLE = """
:root { color-scheme: light dark; --surface: #ffffff; --page: #f6f6f6; --text: #191919;
  --muted: #666666; --line: #e4e4e4; --this-week: #257de0; --last-week: #84b9f3;
  --warn-bg: #fff4d6; --warn-line: #f2a600; }
@media (prefers-color-scheme: dark) { :root { --surface: #191919; --page: #101010;
  --text: #efefef; --muted: #9c9c9c; --line: #383838; --this-week: #338ced;
  --last-week: #1757ac; --warn-bg: #3a2f10; --warn-line: #d28e05; } }
body { margin: 0; padding: 24px 16px; background: var(--page); color: var(--text);
  font: 16px/1.5 system-ui, sans-serif; }
main { max-width: 640px; margin: 0 auto; }
h1 { font-size: 20px; margin: 0; }
h2 { font-size: 14px; font-weight: 500; color: var(--muted); margin: 0; }
p { margin: 4px 0; }
.muted { color: var(--muted); font-size: 14px; }
.card { background: var(--surface); border: 1px solid var(--line); border-radius: 12px;
  padding: 20px; margin-top: 16px; }
.warning { background: var(--warn-bg); border-color: var(--warn-line); }
.value { font-size: 36px; font-weight: 600; font-variant-numeric: tabular-nums; }
.legend span { margin-right: 16px; }
.legend i { display: inline-block; width: 10px; height: 10px; border-radius: 2px;
  margin-right: 6px; }
svg { width: 100%; height: auto; margin-top: 12px; }
svg text { fill: var(--muted); font-size: 11px; }
svg .peak { fill: var(--text); }
svg .axis { stroke: var(--line); }
.this-week { fill: var(--this-week); background: var(--this-week); }
.last-week { fill: var(--last-week); background: var(--last-week); }
table { width: 100%; border-collapse: collapse; font-size: 14px;
  font-variant-numeric: tabular-nums; }
th, td { text-align: right; padding: 4px 0; border-bottom: 1px solid var(--line); }
th:first-child, td:first-child { text-align: left; }
input, button { font: inherit; padding: 8px 12px; border-radius: 8px;
  border: 1px solid var(--line); }
"""


def format_money(cents: int, currency: str) -> str:
    """`123450`, `usd` becomes `1,234.50 USD`, using whole-number arithmetic only."""
    places = 0 if currency in ZERO_DECIMAL else 3 if currency in THREE_DECIMAL else 2
    units, fraction = divmod(abs(cents), 10**places)
    text = f"{units:,}" + (f".{fraction:0{places}}" if places else "")
    return f"{'-' if cents < 0 else ''}{text} {currency.upper()}"


def format_time(moment: datetime) -> str:
    return f"{moment.day} {moment:%b %Y, %H:%M} UTC"


def format_day(day: date) -> str:
    return f"{day:%a} {day.day} {day:%b}"


def render_page(dashboard: Dashboard) -> str:
    cards = "".join(_currency_card(summary) for summary in dashboard.currencies)
    if dashboard.refreshed_at is not None and not dashboard.currencies:
        cards = '<section class="card"><p>No sales or refunds in the last 14 days.</p></section>'
    return _document(
        f"<h1>Revenue</h1>{_freshness(dashboard)}{cards}"
        '<p class="muted">Days are UTC days. Net is sales minus refunds, and a refund counts '
        "on the day it was made.</p>",
        refresh=True,
    )


def render_login(*, failed: bool) -> str:
    error = "<p>That key is not right.</p>" if failed else ""
    return _document(
        '<section class="card"><h1>Revenue</h1>'
        f'{error}<form method="post" action="/login">'
        '<p><label for="key">Dashboard key</label></p>'
        '<p><input id="key" name="key" type="password" autocomplete="current-password" '
        'required autofocus> <button type="submit">Sign in</button></p></form></section>',
        refresh=False,
    )


def _document(body: str, *, refresh: bool) -> str:
    reload = f'<meta http-equiv="refresh" content="{REFRESH_SECONDS}">' if refresh else ""
    return (
        '<!doctype html><html lang="en"><head><meta charset="utf-8">'
        '<meta name="viewport" content="width=device-width, initial-scale=1">'
        f'<meta name="robots" content="noindex">{reload}<title>Revenue</title>'
        f"<style>{STYLE}</style></head><body><main>{body}</main></body></html>"
    )


def _freshness(dashboard: Dashboard) -> str:
    failure = dashboard.failure
    failed = (
        f"<p>The latest sync failed at {format_time(failure.failed_at)}: "
        f"{escape(failure.reason)}.</p>"
        if failure is not None
        else ""
    )
    if dashboard.refreshed_at is None:
        waiting = "" if failure else "<p>The first sync runs within 15 minutes of the deploy.</p>"
        return f'<section class="card warning"><p>No data yet.</p>{waiting}{failed}</section>'
    refreshed = format_time(dashboard.refreshed_at)
    if dashboard.stale or failure is not None:
        return (
            '<section class="card warning"><p><strong>These numbers are not current.</strong> '
            f"They show sales up to {refreshed}.</p>{failed}</section>"
        )
    return f'<p class="muted">Refreshed {refreshed}</p>'


def _currency_card(summary: CurrencySummary) -> str:
    currency = summary.currency
    this_week, last_week = summary.this_week, summary.last_week
    first, last = summary.days[-WEEK_DAYS].day, summary.days[-1].day
    rows = "".join(
        f"<tr><td>{format_day(point.day)}</td>"
        f"<td>{format_money(point.totals.sales_cents, currency)}</td>"
        f"<td>{format_money(point.totals.refunds_cents, currency)}</td>"
        f"<td>{format_money(point.totals.net_cents, currency)}</td></tr>"
        for point in summary.days
    )
    return (
        f'<section class="card"><h2>Net revenue, {format_day(first)} to {format_day(last)}</h2>'
        f'<p class="value">{format_money(this_week.net_cents, currency)}</p>'
        f"<p>{_change(summary)}</p>"
        f'<p class="muted">{format_money(this_week.sales_cents, currency)} in sales, '
        f"{format_money(this_week.refunds_cents, currency)} refunded. The 7 days before: "
        f"{format_money(last_week.net_cents, currency)}.</p>"
        f"{_chart(summary)}"
        '<p class="muted legend"><span><i class="last-week"></i>The 7 days before</span>'
        '<span><i class="this-week"></i>Last 7 days</span></p>'
        "<details><summary>Daily figures</summary><table><tr><th>Day</th><th>Sales</th>"
        f"<th>Refunds</th><th>Net</th></tr>{rows}</table></details></section>"
    )


def _change(summary: CurrencySummary) -> str:
    if summary.change_percent is None:
        return "No sales in the 7 days before to compare with."
    if summary.change_percent == 0:
        return "The same as the 7 days before."
    direction = "Up" if summary.change_percent > 0 else "Down"
    return f"{direction} {abs(summary.change_percent)}% on the 7 days before."


def _chart(summary: CurrencySummary) -> str:
    """One bar per day, drawn from a zero line so a day of net refunds points down."""
    nets = [point.totals.net_cents for point in summary.days]
    top, bottom = max(0, *nets), min(0, *nets)
    scale = (PLOT_BOTTOM - PLOT_TOP) / ((top - bottom) or 1)
    zero = PLOT_TOP + top * scale
    slot = CHART_WIDTH / len(nets)
    peak = nets.index(max(nets))
    bars = "".join(
        _bar(
            point,
            summary.currency,
            index >= len(nets) - WEEK_DAYS,
            slot * index,
            slot,
            zero,
            zero - net * scale,
        )
        + (
            _peak_label(format_money(net, summary.currency), slot * index + slot / 2)
            if index == peak and net > 0
            else ""
        )
        for index, (point, net) in enumerate(zip(summary.days, nets, strict=True))
    )
    return (
        f'<svg viewBox="0 0 {CHART_WIDTH} {PLOT_BOTTOM + 36}" role="img" '
        f'aria-label="Net revenue per day for the last {len(nets)} days">{bars}'
        f'<line class="axis" x1="0" x2="{CHART_WIDTH}" y1="{zero:.1f}" y2="{zero:.1f}"/></svg>'
    )


def _bar(
    point: DayPoint,
    currency: str,
    this_week: bool,
    left: float,
    slot: float,
    zero: float,
    tip: float,
) -> str:
    totals = point.totals
    week = "this-week" if this_week else "last-week"
    x, right = left + (slot - BAR_WIDTH) / 2, left + (slot + BAR_WIDTH) / 2
    radius = min(BAR_RADIUS, abs(zero - tip))
    shoulder = tip + radius if tip < zero else tip - radius
    middle = left + slot / 2
    return (
        f"<g><title>{format_day(point.day)}: {format_money(totals.net_cents, currency)} net, "
        f"{format_money(totals.sales_cents, currency)} in sales, "
        f"{format_money(totals.refunds_cents, currency)} refunded</title>"
        f'<rect x="{left:.1f}" y="0" width="{slot:.1f}" height="{PLOT_BOTTOM + 36}" '
        'fill="transparent"/>'
        f'<path class="{week}" d="M{x:.1f},{zero:.1f} V{shoulder:.1f} '
        f"Q{x:.1f},{tip:.1f} {x + radius:.1f},{tip:.1f} H{right - radius:.1f} "
        f'Q{right:.1f},{tip:.1f} {right:.1f},{shoulder:.1f} V{zero:.1f} Z"/>'
        f'<text x="{middle:.1f}" y="{PLOT_BOTTOM + 16}" text-anchor="middle">'
        f"{point.day:%a}</text>"
        f'<text x="{middle:.1f}" y="{PLOT_BOTTOM + 30}" text-anchor="middle">'
        f"{point.day.day}</text></g>"
    )


def _peak_label(text: str, middle: float) -> str:
    """The best day's value above its bar, kept inside the chart at either edge."""
    anchor = "middle"
    if middle < CHART_WIDTH / 4:
        anchor, middle = "start", middle - BAR_WIDTH / 2
    elif middle > CHART_WIDTH * 3 / 4:
        anchor, middle = "end", middle + BAR_WIDTH / 2
    return (
        f'<text class="peak" x="{middle:.1f}" y="{PLOT_TOP - 8}" text-anchor="{anchor}">'
        f"{text}</text>"
    )
