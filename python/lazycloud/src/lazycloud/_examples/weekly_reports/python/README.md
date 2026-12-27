# Weekly reports

Every Monday at 09:00 UTC a schedule runs the SQL files in
`weekly_reports/queries` against your Postgres database, builds a table of
last week's figures, and asks an OpenAI model for a short commentary on them.
The report goes out by email through Resend and to a Slack channel. Every
number comes from the queries, and a retried run sends only to the channel that failed.

Run these commands from this downloaded project directory:

```bash
uv sync
lazycloud stack init
lazycloud login
uv run python configure.py
lazycloud run app:preview-report
lazycloud deploy
```

`configure` asks for a Postgres connection URL, an OpenAI API key, a Resend
API key, a Slack incoming webhook URL and the email addresses, and stores
them as workspace secrets. The report only reads, so give it a database user
that can only read. The queries expect the `orders` table in `schema.sql`;
edit the two SQL files to read your own tables and keep their column names.

`preview-report` prints the report for the last full week and sends nothing. Add a
Monday to preview another week:

```bash
lazycloud run app:preview-report 2026-11-23
```

Send the report now, without waiting for Monday, with
`lazycloud run app:send-report`.

Stop the schedule with `lazycloud deployment stop send-report`. Delete
the app, the `weekly-reports-runs` map and the six secrets when you no longer
need them.

[Full guide](https://docs.lazycloud.dev/examples/weekly-reports)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`pyproject.toml` pins the SDK version that supplied this example. `uv sync`
creates the local environment and `uv.lock`. Commit the lockfile with your
code; use `uv sync --locked` in CI. The remote image installs from the same
lockfile and adds the `report` group.
