# Purchase approvals

An internal page where your team asks to buy things. Each request has an item,
an amount and a reason. Anyone on the page approves or rejects it under their
name, and every decision posts a message to a Slack channel. The same app
serves the page and the JSON routes behind it.

With Go 1.27 or newer installed, run these commands from this downloaded
project directory:

```bash
go mod tidy
lazycloud stack init
lazycloud login
go run . configure
lazycloud deploy
```

`configure` asks for a Slack incoming webhook URL and stores it as a workspace
secret. Deploy prints the `approvals` URL.

Every request to the URL needs a LazyCloud
[access token](https://docs.lazycloud.dev/platform/auth#ci-and-scripts) for the
workspace in an `Authorization: Bearer` header, the same one the `curl` calls
below send.

Type your name in the field at the top right, then submit a request with the
form or decide a pending one with Approve or Reject. The routes work without
the page too:

```bash
curl --fail-with-body "<approvals-url>/api/requests" \
  -H "Authorization: Bearer $LAZYCLOUD_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"item": "Standing desk", "amount_cents": 44900, "reason": "Replaces a broken one", "requested_by": "Dana"}'
```

The app has no sign-in of its own. Anyone who reaches it can submit and decide
requests, and it records the name they typed without checking it. A request can
be decided once. A decided request leaves the page after seven days, and its
Slack message stays.

Clean up with `lazycloud app delete purchase_approvals`, which asks first,
then delete the `SLACK_WEBHOOK_URL` secret. `go run . delete-requests` deletes
the `purchase-approvals-requests` map.

[Full guide](https://docs.lazycloud.dev/examples/purchase-approvals)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`go.mod` pins the SDK version that supplied this example, and `go mod tidy`
writes the checksum of every dependency to `go.sum`. Commit both files with
your code.
