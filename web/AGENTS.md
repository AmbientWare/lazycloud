# Dashboard and website

## Data and security

- Use the public Workspace, App, Workload, Task, Container model. The server
  resolves relationships, classifications and prices; the page never derives
  them. Never show a name as an ID.
- Account queries stay account-scoped; switching workspace does not switch
  session credentials.
- TanStack Query owns server state, with typed, scoped keys. Collections use
  cursor pagination and incremental scrolling.
- Types come from `contracts/openapi.yaml`, through the typed `api` client and
  `ok()`. Zod is only for values the contract leaves open and for typed
  settings. No `as` cast except after validation.
- The HttpOnly session cookie authenticates same-origin requests; the page never
  holds a credential.
- Mask secrets, reveal them only on an explicit action and never persist a
  revealed value. Show a newly issued credential once. Never evaluate stored
  user payloads.

## Components

- A component stays beside its route until a second screen uses it, then moves
  to `src/components/shared`. Look there, in `src/components/ui` and in
  `src/lib/format.ts` before writing one.
- What the dashboard shows about an SDK language is one entry in
  `src/lib/languages`, and what the website shows is one file in
  `src/routes/-marketing/samples`. Components never test for a language by name,
  and copy around the samples names none.
- Use sentence case and concrete labels. No decorative badges, redundant
  cards or filler subtitles. Keep implementation detail out of user flows.
- A slow or failed load shows its own loading state or error; it never blanks
  the shell. Keep keyboard navigation, mobile layouts and panel scrolling.
- Confirm a destructive action with `ConfirmButton` in a row, or
  `ConfirmDialog` when the effect needs explaining. Name the exact resource,
  permission or cost.

## Design system

Every value comes from `src/styles.css`: one dark graphite theme with the cyan
accent, square corners and named text sizes. Use no arbitrary font sizes,
weights, tracking, colors, radii or shadows, and no light-mode variants.
Arbitrary values are only for layout geometry and Radix variables. Canvas and
3D scenes read theme variables or `src/components/canvasui/scenePalette.ts`.

- Dashboard type: `text-2xs` for micro labels, chips, column heads and chart
  axes; `text-xs` for secondary and dense cells; `text-sm` for body, rows,
  buttons and panel titles; `text-base` for readouts; `readout text-figure` for
  a headline figure; `text-lg` for dialog titles; `text-xl` for the page title.
- Website type: `text-display` for the hero, `text-title` for sections,
  `text-heading` below them. An `<em>` in the first two is the cyan uppercase
  accent. Product previews are miniatures and may use `text-3xs`.
- Surfaces: `.panel` for every framed region, `bg-popover` with `shadow-lg` for
  overlays only, `bg-muted` for inputs. The textured `surface-*` utilities
  belong to the website and `PlanCards`.
- Status: `positive` for running, succeeded and ready; `warning` for queued,
  pending, starting and retrying; `destructive` for failed, error and expired;
  muted for the rest. Show it with `StatusChip`, `LifecycleChip` or a `Badge`
  tone. `brand` marks the primary action, selection and focus, never a state.
- States: a framed region is a `Panel`, empty is `PanelEmpty`, a failed load is
  `PanelError`, or `ApiErrorNotice` where it needs a request ID or a retry. A
  form message is a `Notice`, an action's own error an `ActionError` beside it.
  Loading is a `Skeleton` or `RowsSkeleton` shaped like the content, and a
  running action is a `Button` with `pending`.
- Motion is short, 250ms or less in the dashboard, and all of it stops under
  `prefers-reduced-motion`. `pulse-live` is only for a live dot.
