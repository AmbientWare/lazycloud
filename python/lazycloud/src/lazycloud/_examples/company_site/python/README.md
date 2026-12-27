# Company site

A small company website with a home, pricing and about page, open to anyone
with the link. The waitlist form on the home page saves each email address
and a background function sends that person a confirmation email through
Resend, retrying when a send fails.

Run these commands from this downloaded project directory:

```bash
uv sync
lazycloud stack init
lazycloud login
uv run python configure.py
lazycloud deploy
```

`configure` asks for a Resend API key and the address the emails come from,
and stores both as workspace secrets. Press Enter at the second question to
use Resend's test sender, which delivers only to the address that owns your
Resend account. Deploy prints the `site` URL. Open it in a browser and join
the waitlist.

List the signups, oldest first, with:

```bash
lazycloud run app:list-signups
```

Each signup shows when the confirmation went out, or `null` while it waits.
The pages live in `company_site/site`; edit the HTML and CSS and deploy
again.

Delete the app, the `company-site-signups` map and the two secrets when you
no longer need them. Deleting the map deletes the waitlist.

[Full guide](https://docs.lazycloud.dev/examples/company-site)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`pyproject.toml` pins the SDK version that supplied this example. `uv sync`
creates the local environment and `uv.lock`. Commit the lockfile with your
code; use `uv sync --locked` in CI. Both remote images install from the same
lockfile, and the email image adds the `email` group.
