---
name: web-design
description: Design or restyle anything a person sees in the LazyCloud dashboard or website so it matches the rest of LazyCloud and still looks designed, not templated. Use before building or changing a screen, component, dialog, menu, marketing section or the theme, and when reviewing how one looks.
---

# Web design

The output is a screen that a person could not tell apart from the rest of
LazyCloud: same type, lines, fills, spacing and words, built from the shared
theme and components. The look is already chosen, so the design work is in
layout, hierarchy, what to leave out and the words. How you get there is up to
you. The finished work must meet the rules below.

## Sources, in the order they win

1. `web/AGENTS.md`. Binding.
2. `web/src/styles.css`: the Tailwind theme every value comes from (colors,
   radius, Instrument Sans and JetBrains Mono, one dark theme).
3. The screens already built: `web/src/components/shared` for the dashboard's
   pieces, `web/src/routes/-marketing` for the website's sections.
4. The general design rules in this file. Where one disagrees with a source
   above, the source wins.

Read 1 and 2 before designing. Look at a neighbouring screen that already does
something similar and match it.

## House rules

- **Tokens first.** A value is a theme token, then a Tailwind class, then
  custom CSS only where neither reaches. No arbitrary values for something a
  token names. A value used in three places becomes a token in `styles.css`.
- **Shared components, not primitives.** Build from
  `web/src/components/shared` (`Panel`, `PanelEmpty`, `PanelError`,
  `StatusChip`, `ConfirmButton`, `RowsSkeleton` and the rest) and the shadcn
  components in `web/src/components/ui`. To change how every panel or chip
  looks, change the shared component. A feature component stays local until a
  second screen needs it.
- **One system.** The dashboard and the website share the fonts, colors and
  cyan accent. The dashboard is compact graphite and quiet; the website is
  larger and may use the cloud scenes in `components/canvasui`. Neither
  borrows the other's scale.
- **Change the rule with the work.** When a rule blocks real work, change the
  theme and `web/AGENTS.md` together. Never leave one screen as the exception.

## Design rules

- **Start from the subject.** LazyCloud is for Python and Go developers and their
  coding agents running apps, workloads, tasks, devboxes and sandboxes. Use
  their real content: app and workload names, `@app.function` code, CLI
  commands, task logs, durations, costs from the server. No lorem ipsum, no
  invented metrics.
- **Open with the thing itself.** A page leads with its most characteristic
  content: the task table, the log, the code, a live terminal. A big number
  with a small label and a gradient is the default hero; use it only when it is
  truly the best option.
- **Structure is information.** A border, divider, label, number or badge is
  there because it tells the reader something. No decorative badges,
  redundant cards or filler subtitles. No label above content that already
  names itself.
- **Hierarchy from a few sizes and weights.** If a screen needs a new size to
  read well, the layout is wrong.
- **One bold thing.** Let one element carry the screen and keep the rest
  quiet. Before finishing, remove one thing.
- **Not the generic kit.** Where the rules leave a choice open, do not spend
  it on identical cards in a grid, a shadow under everything, gradient washes
  as decoration, an eyebrow above every heading, meta joined with middle dots,
  or an arrow tacked onto link text.
- **Status reads at a glance.** Semantic status colors only for state
  (running, failed, waiting), the same color for the same state everywhere.
- **Motion answers an action.** Opening, expanding and confirming may move, to
  show what changed. Unprompted motion is rare: one entrance per page at most,
  never on a live update, 250ms or less in the dashboard, off under
  `prefers-reduced-motion`.
- **Graphite and white first.** Color is for data, status and the cyan
  accent.
- **Show, don't narrate.** A visual of the result beats text that describes
  the machine working. Number things only when they are a sequence. No
  pulsing dots.
- **Line length under 80 characters** for reading text.
- **Selectors that do not fight.** Keep specificity flat so a section's
  spacing and a component's spacing never cancel each other.

## Words

- Name things the way the public model does: Workspace, App, Workload, Task,
  Container. Never an internal name (scheduler, agent, supervisor) in a user
  flow.
- A button says what happens: "Deploy app", not "Submit". An action keeps one
  name through the flow, so "Stop" ends in "Stopped".
- Sentence case, plain verbs, few words. One job per piece of text.
- An error says what went wrong and how to fix it, and does not apologize. An
  empty panel says what to do next, often with the CLI command.
- A destructive confirm names the exact resource and its cost or permission
  effect.
- Write all of it with `unslop`.

## Floor

- Works from a phone width up on the website and from a small laptop up in the
  dashboard, with no horizontal page scroll; panels scroll on their own.
- Visible keyboard focus, real buttons and links, Radix accessibility kept,
  pointer cursor on anything clickable.
- Readable contrast in the theme.
- Loading shows skeletons shaped like the content, scoped to the panel, never
  blanking the shell.

## Before calling it done

- You planned the layout before building, and changed any part you would have
  produced for any product.
- You looked at screenshots of the real page, in the states it has (empty,
  loading, full, error, hover, open), next to a neighbouring screen, and fixed
  what was off. Run the dashboard against production for frontend-only work:
  `VITE_API_TARGET=https://lazycloud.dev bun run dev` in `web/`.
- `bun run typecheck`, `bun run lint` and `bun run format:check` pass in
  `web/`.
- The report says what you looked at, what you changed in the theme, and
  anything left out.
