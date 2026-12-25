# Dashboard and website

`web/` owns the dashboard and the public website.

## Data and security

- Use the public Workspace, App, Workload, Task, Container model. The server
  resolves relationships and classifications. Never show a name as an ID.
- Keep one authenticated workspace shell and one owner per view. Account
  queries stay account-scoped; switching workspace does not switch session
  credentials.
- TanStack Query owns server state, with typed, scoped keys. Live updates
  come through one authenticated, resumable stream. No unauthenticated
  EventSource and no polling beside it.
- Types come from `contracts/openapi.yaml`. Call the API through the typed
  `api` client and `ok()`. Do not restate its schemas in Zod; Zod is for
  values the contract leaves open and for typed settings.
- Fetch pricing and compute classifications from the server.
- Collections use cursor pagination and incremental scrolling. Scope
  subscriptions to the current selection.
- Requests are same-origin and authenticated by the HttpOnly session cookie;
  the page never holds a credential. Sign-in navigates to
  `/auth/start`, and the server's callback sets the cookie and
  redirects.
- Mask secrets, reveal them only on an explicit action and never persist a
  revealed value. Show a newly issued credential once. Never evaluate
  stored user payloads.

## Components

- A component stays beside its route until a second screen uses it. Shared
  ones live in `src/components/shared`, shadcn ones in `src/components/ui`.
- A helper, formatter or component has one copy. Durations, sizes and times
  format through `src/lib/format.ts`. A file listing is `FileList` and the
  logo is `Wordmark`. Test helpers live in `src/test`.
- `src/lib/languages` holds everything the dashboard shows about an SDK
  language, one entry each: names, highlighting, call and database code,
  commands. Components loop over the entries or look one up by a release's
  `runtime`, and never test for a language by name.
- Use sentence case and concrete labels. No decorative badges, redundant
  cards or filler subtitles. Keep implementation detail out of user flows.
- Keep keyboard navigation, Radix accessibility, predictable mobile layouts
  and panel scrolling. A slow or failed load shows its own loading state or
  error; it never blanks the shell.
- Confirm a destructive action with `ConfirmButton` in a row, or
  `ConfirmDialog` when the effect needs explaining. Name the exact resource,
  permission or cost.

## Design system

Every value comes from `src/styles.css`. Use no arbitrary font sizes,
weights, tracking, colors, radii or shadows, and no CSS that redefines a
theme variable. Arbitrary values stay only for layout geometry (grid
templates, viewport-relative sizes) and Radix variables. Canvas and 3D
scenes read theme variables with `getComputedStyle` or take colors from
`src/components/canvasui/scenePalette.ts`.

- There is one theme, dark graphite with the cyan accent, defined once on
  `:root`. Screens add no light-mode variants and no copies of theme colors.
- Dashboard type: `text-2xs` (11px) for micro labels, chips, column heads,
  axes and keys; `text-xs` for secondary and dense cells; `text-sm` for
  body, rows, nav, buttons and panel titles; `text-base` for readouts;
  `readout text-figure` (24px) for a headline figure such as a spend total
  or a credit balance; `text-lg` semibold for dialog titles; `text-xl`
  semibold for the page title. Weights are normal, `font-medium` for
  emphasis and `font-semibold` for titles and readouts.
- Website type: the same fonts and dashboard sizes for copy, plus
  `text-display` (hero), `text-title` (section and page headings) and
  `text-heading` (sub-sections), which carry their own leading, tracking
  and weight. An `<em>` in a `text-display` or `text-title` heading is its
  cyan uppercase accent. Lead copy is `text-base sm:text-lg leading-relaxed`
  within `max-w-prose`. Card headings are
  `text-xl font-medium tracking-tight`. Product previews are miniatures and
  may use `text-3xs`.
- Surfaces: `bg-background` for the page, `.panel` (card fill and one
  border) for every framed region, `bg-popover` with `shadow-lg` for
  overlays only, `bg-muted` for inputs and inline fills. Corners are square
  (`--radius: 0`); `rounded-full` is only for dots, avatars and switches.
  The textured `surface-*` utilities belong to the website and to
  `PlanCards`, which shows plans the same way on the pricing page and in
  the dashboard.
- Spacing: 4px steps. Dashboard pages pad `p-3 md:p-4` with `gap-3` between
  panels; panel headers `px-3 py-2`, panel bodies `p-3` or `p-4`, rows
  `px-3`. Widths are `max-w-workspace` for dashboard pages and `max-w-site`
  for the website.
- Status: `positive` for running, succeeded, ready; `warning` for queued,
  pending, starting, retrying; `destructive` for failed, error, expired;
  muted for stopped, cancelled and anything else. Show state with
  `StatusChip`, `LifecycleChip` or a `Badge` tone. `brand` marks the primary
  action, selection, focus and the current item, never a state.
- States: a framed region is a `Panel`. Empty is `PanelEmpty`, saying what
  to do next, often with a `CliHint`. A failed load is `PanelError`, or
  `ApiErrorNotice` where it needs a title, a request ID or a retry. A
  message in a form or dialog is a `Notice`. An action's own error is an
  `ActionError` beside it. Loading is a `Skeleton` or `RowsSkeleton` shaped
  like the content. A running action is a `Button` with `pending`.
- Chart axes use 11px ticks.
- Motion: 150ms color transitions on hover, 180ms `view-enter` and
  `content-transition`, 200ms for expanding and confirming, `pulse-live`
  only on a live dot, 600ms for the map moving its nodes and refitting.
  All of it stops under `prefers-reduced-motion`.
