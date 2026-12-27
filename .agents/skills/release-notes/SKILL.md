---
name: release-notes
description: Make a shareable dark-mode PDF overview of what a PR or feature changed, with screenshots and crops of the real app and short bullets per area. Use when the user asks for release notes, a feature overview, a changes doc or PDF for coworkers or customers, or to update that doc after a PR.
---

# Release notes

The output is one portrait PDF that reads like a PR description with pictures:
a title, a one-line lead, then a section per area of the screen with a few
bullets and the screenshots that show them. Scope is
`/release-notes [PR number or feature]`, or the current branch against
`origin/main`. Update an earlier doc rather than starting over.

- **For coworkers.** Write what a user sees and does, in the UI's exact words.
  Leave out internals unless asked, and PR numbers in customer copies.
- **Each fact once,** one per bullet. Captions name what the picture shows.
- **Real screens only.** Capture the running app at 1600x1000 and 2x, with crops
  for menus and controls. If a state isn't live, create it on local data or
  leave it out and say so. Never touch production data.
- **Every shot shows its point,** with panels loaded and nothing half drawn.
- **Checked.** Look at the pages and read the text back before delivering.
- **Delivered** to the project root as `<feature>-overview.pdf`, untracked and
  never committed. Report the path and anything left out.

## Tools in this skill

- `scripts/`: run `bun install` there once. Needs Node, Python with Pillow, poppler
  (`pdftoppm`, `pdftotext`) and Chromium in `~/.cache/ms-playwright`
  (`bunx playwright-core install chromium`).
- Sign-in is a session token from a local server on a task-owned database:
  `server admin create-session --email <user> > <session file>`. The session
  cookie is `Secure`, so a browser on plain `http://localhost` drops it; the
  launcher adds it to each API request instead.
- `scripts/capture.mjs <page url> <steps.mjs> <session file>` with `OUT=<dir>`
  and `READY=<selector or text to wait for>` runs a steps module (see
  `references/steps-example.mjs`) and writes the shots.
- `scripts/contact.py <sheet.png> <images or pdf> --cols N` makes a contact sheet
  to review shots or pages; `scripts/crop.py` recrops in CSS px.
- `scripts/build.py notes.md out.pdf --font web/node_modules/@fontsource-variable/instrument-sans/files/instrument-sans-latin-wght-normal.woff2`
  builds the PDF and a standalone HTML. The notes format is in its docstring:
  `# Title`, lead line, `## Section`, `- bullet`, `![caption](/abs/path.png)`,
  `::: row` / `:::` for crops side by side, backticks render as keys.

## Capture hazards

- Find controls by aria-label first.
- Dropdown menus portal out of dialogs; locate their contents on `page`.
- Settings tabs open from the URL, for example `?settings=admin`.
- Wait on state (a label, a selector), not long sleeps.
