"""Turn the figures into the table and the messages. No number here comes from the model."""

from html import escape

from weekly_reports.models import Figures, Report

Row = tuple[str, ...]


def money(cents: int) -> str:
    return f"${cents // 100:,}.{cents % 100:02d}"


def change(current: int, previous: int) -> str:
    if previous == 0:
        return "n/a"
    return f"{(current - previous) / previous:+.1%}"


def metric_rows(figures: Figures) -> list[Row]:
    now, before = figures.totals, figures.previous
    return [
        ("", "This week", "Week before", "Change"),
        ("Orders", f"{now.orders:,}", f"{before.orders:,}", change(now.orders, before.orders)),
        (
            "Revenue",
            money(now.revenue_cents),
            money(before.revenue_cents),
            change(now.revenue_cents, before.revenue_cents),
        ),
        (
            "Customers",
            f"{now.customers:,}",
            f"{before.customers:,}",
            change(now.customers, before.customers),
        ),
        ("Refunds", f"{now.refunds:,}", f"{before.refunds:,}", change(now.refunds, before.refunds)),
    ]


def product_rows(figures: Figures) -> list[Row]:
    return [
        ("Top products", "Orders", "Revenue"),
        *((p.product, f"{p.orders:,}", money(p.revenue_cents)) for p in figures.top_products),
    ]


def tables(figures: Figures) -> list[list[Row]]:
    metrics = [metric_rows(figures)]
    return [*metrics, product_rows(figures)] if figures.top_products else metrics


def figures_text(figures: Figures) -> str:
    """The tables as aligned plain text: what the model reads and what Slack shows."""
    return "\n\n".join(_align(table) for table in tables(figures))


def title(figures: Figures) -> str:
    return f"Weekly report: {figures.week.label}"


def report_text(report: Report) -> str:
    parts = [title(report.figures), report.commentary, figures_text(report.figures)]
    return "\n\n".join(part for part in parts if part)


def report_html(report: Report) -> str:
    parts = [f"<h2>{escape(title(report.figures))}</h2>"]
    if report.commentary:
        parts.append(f"<p>{escape(report.commentary)}</p>")
    parts += [_html_table(table) for table in tables(report.figures)]
    return "\n".join(parts)


def _align(rows: list[Row]) -> str:
    widths = [max(len(row[column]) for row in rows) for column in range(len(rows[0]))]
    return "\n".join(
        "   ".join(
            cell.ljust(width) if column == 0 else cell.rjust(width)
            for column, (cell, width) in enumerate(zip(row, widths, strict=True))
        ).rstrip()
        for row in rows
    )


def _html_table(rows: list[Row]) -> str:
    header, *body = rows
    lines = ['<table cellpadding="6" style="border-collapse: collapse; text-align: right">']
    lines.append("<tr>" + "".join(f"<th>{escape(cell)}</th>" for cell in header) + "</tr>")
    for label, *cells in body:
        values = "".join(f"<td>{escape(cell)}</td>" for cell in cells)
        lines.append(f'<tr><td style="text-align: left">{escape(label)}</td>{values}</tr>')
    lines.append("</table>")
    return "\n".join(lines)
