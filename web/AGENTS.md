# Dashboard

- Use the public Workspace → App → Workload → Task → Container model. Resolve
  relationships and classifications on the server; distinguish names from IDs.
- Keep one authenticated workspace shell and one owner per view. Account queries
  stay account-scoped; switching workspace does not switch session credentials.
- TanStack Query owns server state. Use typed, scoped keys and one authenticated,
  resumable stream; do not use unauthenticated EventSource or duplicate polling.
- Types come from contracts/openapi.yaml (`bun run apigen`); call the API through
  the typed `api` client and `ok()`. The server validates both directions against
  the same document, so do not restate its schemas in Zod. Use Zod only for values
  the contract leaves open and for typed settings. Fetch pricing and compute
  classifications from their server owners.
- Collections use cursor pagination and incremental scrolling, not unbounded
  fetches or client pagination. Scope subscriptions to the current selection.
- Use same-origin requests authenticated by the HttpOnly session cookie; the page
  never holds a credential. GitHub sign-in is a navigation to `/auth/github/start`,
  and the server's callback sets the cookie and redirects.
- Mask secrets, reveal only on explicit action and do not persist revealed values.
  Show newly issued credentials once. Never evaluate stored user payloads.
- Keep feature components local until genuinely reused; reuse focused shared
  controls and shadcn components instead of adding another design system. A
  helper, formatter or component has one copy; shared test helpers live in
  `src/test`.
- Use sentence case and concrete labels. Avoid decorative badges, redundant
  cards and filler subtitles.

## Design system

Every value comes from `src/styles.css`; no arbitrary font sizes, weights,
tracking, colors, radii or shadows, and no CSS that redefines a theme
variable. Arbitrary values stay only for layout geometry (grid templates,
viewport-relative sizes) and Radix variables. Canvas and 3D scenes read theme
variables with `getComputedStyle` or take their own colors from
`src/components/canvasui/scenePalette.ts`.

- Type, dashboard: `text-2xs` (11px) for micro labels, chips, column heads,
  axes and keys; `text-xs` for secondary and dense cells; `text-sm` for body,
  rows, nav, buttons and panel titles; `text-base` for readouts;
  `readout text-figure` (24px) for a headline figure such as an app's request
  count, a spend total or a credit balance; `text-lg` semibold for dialog
  titles; `text-xl` semibold for the page title. Weights: normal, `font-medium` for emphasis,
  `font-semibold` for titles and readouts.
- Type, website: the same fonts and dashboard sizes for copy, plus
  `text-display` (hero), `text-title` (section and page headings) and
  `text-heading` (sub-sections), which carry their own leading, tracking and
  weight. Lead copy is `text-base sm:text-lg leading-relaxed` within
  `max-w-prose`; card headings are `text-xl font-medium tracking-tight`.
  Product previews are miniatures and may use `text-3xs`.
- Surfaces: `bg-background` page, `.panel` (card fill and one border) for
  every framed region, `bg-popover` with `shadow-lg` for overlays only, `bg-muted`
  for inputs and inline fills. Corners are square (`--radius: 0`);
  `rounded-full` only for dots, avatars and switches. The textured
  `surface-*` utilities belong to the website.
- Spacing: 4px steps. Dashboard pages pad `p-3 md:p-4` with `gap-3` between
  panels; panel headers `px-3 py-2`, panel bodies `p-3` or `p-4`; rows `px-3`.
  Widths: `max-w-workspace` for dashboard pages, `max-w-site` for the website.
- Status: `positive` running, succeeded, ready; `warning` queued, pending,
  starting, retrying; `destructive` failed, error, expired; muted for stopped,
  cancelled and anything else. Show state with `StatusChip`, `LifecycleChip`
  or a `Badge` tone. `brand` marks the primary action, selection, focus and
  the current item, never a state.
- States: framed regions are `Panel`; empty is `PanelEmpty` (what to do next,
  often a `CliHint`); a failed load is `PanelError`, or `ApiErrorNotice` where
  it needs a title, a request ID or a retry; a message in a form or dialog is
  a `Notice`; an action's own error is `ActionError` beside it; loading is `Skeleton` or `RowsSkeleton` shaped like the
  content; a running action is a `Button` with `pending`. Chart axes use 11px
  ticks.
- Motion: 150ms color transitions on hover, 180ms `view-enter` and
  `content-transition`, 200ms for expanding and confirming, `pulse-live` only
  on a live dot. All of it stops under `prefers-reduced-motion`.
- There is one theme, dark graphite with the cyan accent, defined once on
  `:root`. The dashboard and the website both use it; screens do not add
  light-mode variants or their own copies of theme colors.
- Preserve keyboard navigation, Radix accessibility, reduced motion, predictable
  mobile layouts and panel scrolling. Show real progress, scoped loading states
  and useful errors rather than blanking the shell.
- Confirm destructive actions with `ConfirmButton` in a row or `ConfirmDialog`
  when the effect needs explaining, naming the exact resource, permission or
  cost effect. Keep internal implementation detail out of user flows.
- Use Bun and its lockfile. Validate affected lint/types and rendered behavior
  when the UI boundary changes.
