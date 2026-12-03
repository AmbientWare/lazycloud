# Revenue dashboard

Every 15 minutes a schedule reads recent payments and refunds from Stripe and
stores a total for each day. One web page shows net revenue for the last
seven days, the change against the seven days before, and a bar for each day.
The same numbers are available as JSON. The page sits behind a key you choose.

Run these commands from this downloaded project directory:

```bash
uv sync
uv run lazycloud stack init
uv run lazycloud login
uv run python -m revenue_dashboard.configure
uv run lazycloud deploy revenue_dashboard.app:app
```

`configure` asks for a Stripe API key and for a dashboard key of 16 or more
characters, and stores both as workspace secrets. A Stripe test-mode key
works, and so does a restricted key that can only read balance transactions.
Deploy prints the `dashboard` URL. Fill the page now instead of waiting for
the first scheduled sync:

```bash
uv run lazycloud run revenue_dashboard.app:sync_revenue
```

Open the URL and enter the dashboard key. The URL is public, and every route
behind it needs the key, so share the key only with people who may see your
revenue. Scripts read the same numbers with the key as a bearer token:

```bash
curl --fail-with-body "<dashboard-url>/api/revenue" \
  -H "Authorization: Bearer $REVENUE_DASHBOARD_KEY"
```

Amounts are whole numbers of the currency's smallest unit, such as cents, and
each currency has its own totals. A refund lowers the day it was made. When a
sync fails the page keeps the last good numbers under a warning that gives
their time.

Stop the schedule with `uv run lazycloud deployment stop sync_revenue`. Delete
the app, the `revenue-dashboard` map and the two secrets when you no longer
need them.

[Full guide](https://docs.lazycloud.dev/examples/revenue-dashboard)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`pyproject.toml` pins the SDK version that supplied this example. `uv sync`
creates the local environment and `uv.lock`. Commit the lockfile with your
code; use `uv sync --locked` in CI. Both remote images install from the same
lockfile, and the sync image adds the `sync` group.
