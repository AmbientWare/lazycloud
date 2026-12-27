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
- Model variants as discriminated unions checked with `never`. No `as` cast
  except after validation.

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
- `src/routes/-marketing/samples` holds everything the website shows in an SDK
  language, one file each: code, results, file names. A command that is the
  same in every language stays in the component. Each Go sample compiles
  against `go/`. Copy around the samples names no language.
- Use sentence case and concrete labels. No decorative badges, redundant
  cards or filler subtitles. Keep implementation detail out of user flows.
- Keep keyboard navigation, Radix accessibility, predictable mobile layouts
  and panel scrolling. A slow or failed load shows its own loading state or
  error; it never blanks the shell.
- Confirm a destructive action with `ConfirmButton` in a row, or
  `ConfirmDialog` when the effect needs explaining. Name the exact resource,
  permission or cost.

## Design system

Every value comes from `src/styles.css`: one dark graphite theme with the cyan
accent, square corners and named text sizes. Use no arbitrary font sizes,
weights, tracking, colors, radii or shadows, and no light-mode variants.
Arbitrary values are only for layout geometry and Radix variables. Canvas and
3D scenes read theme variables with `getComputedStyle` or take colors from
`src/components/canvasui/scenePalette.ts`. Copy spacing and widths from a
neighbouring screen.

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
