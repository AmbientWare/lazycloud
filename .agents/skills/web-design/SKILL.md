---
name: web-design
description: Design or restyle anything a person sees in the LazyCloud dashboard or website so it matches the rest of LazyCloud and still looks designed, not templated. Use before building or changing a screen, component, dialog, menu, marketing section or the theme, and when reviewing how one looks.
---

# Web design

The output is a screen a person could not tell apart from the rest of
LazyCloud. The look is already chosen: `web/AGENTS.md` is binding, every value
comes from `web/src/styles.css`, and a neighbouring screen that does something
similar is the example to match. The design work is in layout, hierarchy, words
and what to leave out.

## House rules

- **Shared components, not primitives.** To change how every panel or chip
  looks, change the shared component. A value used in three places becomes a
  token.
- **One system, two scales.** The dashboard is compact and quiet; the website
  is larger and may use the cloud scenes in `src/components/canvasui`. Neither
  borrows the other's scale.
- **Change the rule with the work.** When a rule blocks real work, change the
  theme and `web/AGENTS.md` together. Never leave one screen as the exception.

## Design

- **Real content.** LazyCloud is for developers and their coding agents. Show
  real workloads, code, CLI commands, logs, durations and costs from the
  server. No lorem ipsum or invented metrics.
- **Open with the thing itself:** the task table, the log, the code, a live
  terminal.
- **Every element informs.** A border, label, number or badge tells the reader
  something. Number things only when they are a sequence.
- **Hierarchy from few sizes and weights.** If a screen needs a new size, the
  layout is wrong. Let one element carry the screen, and remove one thing
  before finishing.
- **Not the generic kit.** No identical cards in a grid, shadow under
  everything, decorative gradients, eyebrow above every heading, big-number
  hero, middle dots joining details, or arrow tacked onto link text.
- **Color means something.** Graphite and white first; color is for data,
  status and the cyan accent.
- **Motion answers an action.** One entrance per page at most, and never on a
  live update.
- **Show the result, don't narrate it.** Keep reading text under 80 characters
  a line.

## Words

- Use the public model's names: Workspace, App, Workload, Task, Container.
  Never an internal one such as scheduler or supervisor.
- A button says what happens, and the action keeps that name: "Stop" ends in
  "Stopped".
- An error says what went wrong and how to fix it, with no apology.

## Before calling it done

- Look at screenshots of the real page in every state it has (empty, loading,
  full, error, hover, open) and at phone and laptop widths, beside a
  neighbouring screen, and fix what is off. No page scrolls sideways. For
  frontend-only work, run the dashboard against production:
  `VITE_API_TARGET=https://lazycloud.dev bun run dev` in `web/`.
- `bun run typecheck`, `bun run lint` and `bun run format:check` pass in
  `web/`.
