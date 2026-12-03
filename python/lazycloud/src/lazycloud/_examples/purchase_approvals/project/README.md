# Purchase approvals

An internal page where your team asks to buy things. Each request has an item,
an amount and a reason. An approver approves or rejects it, and every decision
posts a message to a Slack channel. The same app serves the page and the JSON
routes behind it.

Run these commands from this downloaded project directory:

```bash
uv sync
uv run lazycloud stack init
uv run lazycloud login
uv run python -m purchase_approvals.configure
uv run lazycloud deploy purchase_approvals.app:app
```

`configure` asks you to choose a team key and an approver key of 16 or more
characters each, asks for a Slack incoming webhook URL, and stores all three
as workspace secrets. Deploy prints the `approvals` URL.

Open the URL. The browser asks for a username and a password: type your name
and the team key. The page lists the requests and has a form to submit one.
Someone who signs in with the approver key also gets Approve and Reject
buttons. The routes work without the page too:

```bash
curl --fail-with-body "<approvals-url>/api/requests" \
  -u "Dana:$PURCHASE_TEAM_KEY" \
  -H "Content-Type: application/json" \
  -d '{"item": "Standing desk", "amount_cents": 44900, "reason": "Replaces a broken one"}'
```

The `approvals` URL is public, and the two keys guard it. Anyone with the team
key can read and submit requests under any name, and anyone with the approver
key can decide them. A request can be decided once. A decided request leaves
the page after seven days, and its Slack message stays.

Clean up with `uv run lazycloud app delete purchase_approvals`, then delete the
`purchase-approvals-requests` map and the `PURCHASE_TEAM_KEY`,
`PURCHASE_APPROVER_KEY` and `SLACK_WEBHOOK_URL` secrets.

[Full guide](https://docs.lazycloud.dev/examples/purchase-approvals)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`pyproject.toml` pins the SDK version that supplied this example. `uv sync`
creates the local environment and `uv.lock`. Commit the lockfile with your
code; use `uv sync --locked` in CI. Both remote images install from the same
lockfile, and the Slack image adds the `notify` group.
