# Revenue dashboard

Every 15 minutes a schedule reads recent payments and refunds from Stripe and
stores a total for each day. One web page shows net revenue for the last
seven days, the change against the seven days before, and a chart of each
day. The same numbers are available as JSON.

With Go 1.27 or newer installed, run these commands from this downloaded
project directory:

```bash
go mod tidy
lazycloud stack init
lazycloud login
go run . configure
lazycloud deploy .
```

`configure` asks for a Stripe API key and stores it as a workspace secret. A
Stripe test-mode key works, and so does a restricted key that can only read
balance transactions.
Deploy prints the `dashboard` URL. Fill the page now instead of waiting for
the first scheduled sync:

```bash
lazycloud run .:sync_revenue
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

Stop the schedule with `lazycloud deployment stop sync_revenue`. Delete the
app and the `STRIPE_API_KEY` secret when you no longer need them.
`go run . delete-ledger` deletes the `revenue-dashboard` map.

[Full guide](https://docs.lazycloud.dev/examples/revenue-dashboard)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`go.mod` pins the SDK version that supplied this example, and `go mod tidy`
writes the checksum of every dependency to `go.sum`. Commit both files with
your code.
