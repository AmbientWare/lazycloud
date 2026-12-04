# Revenue dashboard

Every 15 minutes a schedule reads recent payments and refunds from Stripe and
stores a total for each day. One web page shows net revenue for the last
seven days, the change against the seven days before, and a chart of each
day. The same numbers are available as JSON.

Run these commands from this downloaded project directory:

```bash
uv sync
uv run lazycloud stack init
uv run lazycloud login
uv run python -m revenue_dashboard.configure
uv run lazycloud deploy revenue_dashboard.app:app
```

`configure` asks for a Stripe API key and stores it as a workspace secret. A
Stripe test-mode key works, and so does a restricted key that can only read
balance transactions.
Deploy prints the `dashboard` URL. Fill the page now instead of waiting for
the first scheduled sync:

```bash
uv run lazycloud run revenue_dashboard.app:sync_revenue
```

The URL takes a LazyCloud access token for the workspace. With
`LAZYCLOUD_TOKEN` set, this saves the page, and `/api/revenue` returns the
same numbers as JSON:

```bash
curl --fail-with-body "<dashboard-url>/" \
  -H "Authorization: Bearer $LAZYCLOUD_TOKEN" -o revenue.html
```

Amounts are whole numbers of the currency's smallest unit, such as cents, and
each currency has its own totals. A refund lowers the day it was made. When a
sync fails the page keeps the last good numbers under a warning that gives
their time.

Stop the schedule with `uv run lazycloud deployment stop sync_revenue`. Delete
the app, the `revenue-dashboard` map and the `STRIPE_API_KEY` secret when you no longer
need them.

[Full guide](https://docs.lazycloud.dev/examples/revenue-dashboard)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`pyproject.toml` pins the SDK version that supplied this example. `uv sync`
creates the local environment and `uv.lock`. Commit the lockfile with your
code; use `uv sync --locked` in CI. Both remote images install from the same
lockfile, and the sync image adds the `sync` group.
