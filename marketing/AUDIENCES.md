# LazyCloud campaign audiences

Choose the audience by the job someone needs to do. The same person can
write Python today and hand a tool to coworkers tomorrow. Give each ad one
promise. See the [video playbook](PLAYBOOK.md) for the cut and sound.

## People building tools for coworkers

Open on a request an analyst or operations lead recognizes. "Can you run
that report again?" Show the handoff. Someone else can use the tool while
the author is away.

- Show the [coding agent](../docs/getting-started/agents.mdx) working with
  the [connector and project skills](../docs/cli/stack.mdx). The skills
  guide development, testing and review. Workspace permissions control
  access. Describe a human approval as part of the team's process.
- Make one control visible when it matters. A [workspace viewer](../docs/platform/dashboard.mdx#manage-access-and-compute)
  can use selected apps without deployment rights or access to secrets.
  The [invoice reader](../docs/examples/invoice-reader.mdx) limits how
  many documents run at once. Check the example's [scaling settings](../docs/concepts/scaling.mdx)
  before quoting limits.
- On LinkedIn, show how a coworker uses an [approvals page](../docs/examples/purchase-approvals.mdx)
  or a [revenue dashboard](../docs/examples/revenue-dashboard.mdx).
  On X, lead with the repeated request and show the result. Invite the
  viewer to deploy one script the team already relies on.

## Developers running Python workloads

Open with a real function or command. Show the result and the setup step it
saves. A [cloud run](../docs/cli/deploy-and-run.mdx#lazycloud-run) lets a
developer test their working tree before deploying it.

- Try the [quickstart](../docs/getting-started/quickstart.mdx),
  [batch functions](../docs/concepts/functions.mdx) or
  [GPU transcription](../docs/examples/video-highlights.mdx).
  Modal, Beam and Prefect help identify the audience. Avoid unsupported
  claims about competitors, performance or migration.
- On X, pair a short code clip with a link to the runnable example. On
  LinkedIn, explain the setup and the result. Invite the viewer to run the
  example. Keep each ad about one workload.

## One weekly report, two briefs

Use the [weekly report project](../python/lazycloud/src/lazycloud/_examples/weekly_reports/project/README.md)
and its [setup guide](../docs/examples/weekly-reports.mdx#run-it).
Use fictional orders and demo recipients.

| | Team handoff | Developer convenience |
| --- | --- | --- |
| Hook | "Can you run that report again?" | "Test the report before you schedule it." |
| Proof | A teammate receives Monday's report while the author is away. | Show a preview from the working tree, then the schedule in Python. |
| Next step | Ask your agent to deploy the report your team needs. | Run the preview in the cloud. |

After setup, the preview runs in the cloud and sends nothing.

```bash
uv run lazycloud run weekly_reports.app:preview
```

Deployment registers the Monday 09:00 UTC schedule. Scheduled runs send
email and Slack messages. Verify the preview and recipients before any
authorized deployment.

```bash
uv run lazycloud deploy weekly_reports.app:app
```

Keep a manual send distinct from a scheduled run. The example documents
a Slack retry gap, so avoid promising exactly-once delivery.
