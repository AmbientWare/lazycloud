import { usePreviewActivity, usePreviewClock } from "./usePreviewActivity";
import { MarketingCard } from "./MarketingPrimitives";

const TICK_MS = 80;
const TYPE_CHARS_PER_TICK = 3;
const TOTAL_TICKS = 172;
const HOLD_TICKS = 45;

type LineKind = "cmd" | "out" | "ok" | "err" | "sys";

type SessionLine = {
  at: number;
  kind: LineKind;
  text: string;
  sandbox?: boolean;
};

const SESSION: SessionLine[] = [
  {
    at: 2,
    kind: "cmd",
    text: 'python agent.py --task "fix failing auth test"',
  },
  {
    at: 28,
    kind: "out",
    text: "agent started · pid 12 · cwd /workspace",
    sandbox: true,
  },
  { at: 36, kind: "cmd", text: "pytest -q tests/test_auth.py", sandbox: true },
  { at: 56, kind: "err", text: "1 failed, 24 passed in 3.2s", sandbox: true },
  { at: 64, kind: "cmd", text: 'grep -rn "token_ttl" src/', sandbox: true },
  { at: 80, kind: "out", text: "src/auth.py:41: token_ttl = 0", sandbox: true },
  {
    at: 88,
    kind: "sys",
    text: "fs.replace_in_files · src/auth.py · 1 file updated",
    sandbox: true,
  },
  { at: 98, kind: "cmd", text: "curl https://pypi.org", sandbox: true },
  {
    at: 114,
    kind: "err",
    text: "blocked · network policy: block-all egress",
    sandbox: true,
  },
  { at: 122, kind: "cmd", text: "pytest -q tests/test_auth.py", sandbox: true },
  { at: 142, kind: "ok", text: "25 passed in 2.9s", sandbox: true },
  {
    at: 152,
    kind: "sys",
    text: "fs.create_image_from_filesystem → img_9d41c2",
  },
  { at: 164, kind: "sys", text: "sandbox.terminate() · workspace released" },
];

type CellState = {
  at: number;
  value: string;
  sub: string;
};

const PROCESS_STATES: CellState[] = [
  { at: 0, value: "1 running", sub: "python agent.py · pid 12" },
  { at: 36, value: "2 running", sub: "pytest · pid 31" },
  { at: 56, value: "1 running", sub: "python agent.py · pid 12" },
  { at: 64, value: "2 running", sub: "grep · pid 34" },
  { at: 80, value: "1 running", sub: "python agent.py · pid 12" },
  { at: 98, value: "2 running", sub: "curl · pid 38" },
  { at: 114, value: "1 running", sub: "python agent.py · pid 12" },
  { at: 122, value: "2 running", sub: "pytest · pid 41" },
  { at: 142, value: "1 running", sub: "python agent.py · pid 12" },
  { at: 164, value: "0 running", sub: "agent exited · code 0" },
];

const FILE_STATES: CellState[] = [
  { at: 0, value: "clean", sub: "/workspace · 24 files" },
  { at: 88, value: "1 modified", sub: "src/auth.py" },
  { at: 152, value: "snapshot saved", sub: "img_9d41c2" },
];

const NETWORK_STATES: CellState[] = [
  { at: 0, value: "block-all", sub: "egress blocked · 0 attempts" },
  { at: 114, value: "block-all", sub: "egress blocked · 1 attempt" },
];

const INSPECTOR_TABS = ["Terminal", "Files", "Processes", "Network"];

function latestState(states: CellState[], clock: number): CellState {
  let current = states[0];
  for (const state of states) {
    if (state.at <= clock) current = state;
  }
  return current;
}

function LineText({ line, clock }: { line: SessionLine; clock: number }) {
  if (line.kind === "cmd") {
    const shown = line.text.slice(
      0,
      Math.max(0, Math.floor((clock - line.at) * TYPE_CHARS_PER_TICK)),
    );
    const typing = shown.length < line.text.length;
    return (
      <span className="break-words text-foreground">
        {line.sandbox ? (
          <span className="text-brand">sandbox$ </span>
        ) : (
          <span className="text-muted-foreground">$ </span>
        )}
        {shown}
        {typing ? <span className="animate-pulse text-brand">▍</span> : null}
      </span>
    );
  }
  if (line.kind === "sys") {
    return (
      <span className="break-words text-brand">
        <span aria-hidden="true">↳ </span>
        {line.text}
      </span>
    );
  }
  const tone =
    line.kind === "ok"
      ? "text-positive"
      : line.kind === "err"
        ? "text-destructive"
        : "text-muted-foreground";
  return <span className={`break-words ${tone}`}>{line.text}</span>;
}

function StateCell({
  label,
  state,
  dotClass,
}: {
  label: string;
  state: CellState;
  dotClass: string;
}) {
  return (
    <MarketingCard surface="raised">
      <div className="flex items-center gap-1.5 text-3xs uppercase tracking-widest text-muted-foreground">
        <i aria-hidden="true" className={`h-1.5 w-1.5 rounded-full ${dotClass}`} />
        {label}
      </div>
      <div className="mt-1 truncate text-2xs text-foreground">{state.value}</div>
      <div className="truncate text-3xs text-muted-foreground">{state.sub}</div>
    </MarketingCard>
  );
}

export function LiveSandboxPreview() {
  const { active, previewRef, animationState } = usePreviewActivity();
  const visibleClock = usePreviewClock({
    active,
    tickMs: TICK_MS,
    loopAfter: TOTAL_TICKS + HOLD_TICKS,
    settled: TOTAL_TICKS,
  });

  const visible = SESSION.filter((line) => line.at <= visibleClock);
  const processes = latestState(PROCESS_STATES, visibleClock);
  const files = latestState(FILE_STATES, visibleClock);
  const network = latestState(NETWORK_STATES, visibleClock);

  return (
    <div
      className="marketing-sandbox-preview flex min-h-0 flex-1 flex-col gap-2.5 font-mono"
      data-animation-state={animationState}
      ref={previewRef}
    >
      <div
        aria-hidden="true"
        className="flex items-center justify-between text-3xs tracking-widest"
      >
        <div className="flex gap-1">
          {INSPECTOR_TABS.map((tab) => (
            <span
              className={
                tab === "Terminal"
                  ? "rounded-md border border-brand/40 bg-muted px-2 py-0.5 text-brand"
                  : "px-2 py-0.5 text-muted-foreground"
              }
              key={tab}
            >
              {tab}
            </span>
          ))}
        </div>
        <span className="text-muted-foreground">coding-agent · /workspace</span>
      </div>
      <MarketingCard
        surface="inset"
        className="flex min-h-0 min-w-0 flex-1 flex-col justify-end px-3 py-2.5 [overflow-wrap:anywhere]"
        data-marketing-terminal-surface=""
      >
        {visible.map((line) => (
          <div
            className={line.sandbox ? "border-l border-brand/40 pl-2.5" : "pl-[calc(0.625rem+1px)]"}
            key={line.at}
          >
            <LineText clock={visibleClock} line={line} />
          </div>
        ))}
      </MarketingCard>
      <div className="grid grid-cols-3 gap-2">
        <StateCell
          dotClass={processes.value.startsWith("0") ? "bg-muted-foreground" : "bg-positive"}
          label="Processes"
          state={processes}
        />
        <StateCell dotClass="bg-brand" label="Files" state={files} />
        <StateCell dotClass="bg-warning" label="Network" state={network} />
      </div>
    </div>
  );
}
