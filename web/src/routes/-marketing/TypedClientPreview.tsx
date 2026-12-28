import { Fragment, useMemo } from "react";

import { highlight } from "@/components/ui/code-syntax";
import type { Language } from "@/lib/languages/language";

import { MarketingCard, StatusDot } from "./MarketingPrimitives";
import type { TypedClientSample } from "./samples/sample";
import { usePreviewClock } from "./usePreviewActivity";

const TICK_MS = 90;
const CHARS_PER_TICK = 3;

const BEAT = 3;
const HANDOFF = 5;
const POPUP_READ_TICKS = 20;
const LOOP_HOLD = 22;
const GENERATE_START = 10;

function typingTicks(text: string): number {
  return Math.ceil(text.length / CHARS_PER_TICK);
}

type EditorLine = {
  at: number;
  text: string;
  hold?: { chars: number; until: number };
};

type Timeline = {
  versionAt: number;
  filesAt: number[];
  symbolsAt: number[];
  generateDoneAt: number;
  importStart: number;
  popupOpenAt: number;
  popupCloseAt: number;
  returnTypeAt: number;
  fieldReadAt: number;
  editorLines: EditorLine[];
  doneAt: number;
};

type TypedClient = { sample: TypedClientSample; language: Language };

function exportCommand({ exportOptions }: Language): string {
  return ["lazycloud app export review_app", ...exportOptions].join(" ");
}

function useTimeline({ sample, language }: TypedClient): Timeline {
  return useMemo(() => typedClientTimeline({ sample, language }), [sample, language]);
}

function typedClientTimeline({
  sample: { files, symbols, caller },
  language,
}: TypedClient): Timeline {
  const versionAt = GENERATE_START + typingTicks(exportCommand(language)) + 4;
  const filesAt = files.map((_, index) => versionAt + 4 + index * 3);
  const filesDoneAt = versionAt + 1 + files.length * 3;
  const symbolsAt = symbols.map((_, index) => filesDoneAt + 4 + index * 5);
  const generateDoneAt = filesDoneAt + 1 + symbols.length * 5;
  const importStart = generateDoneAt + HANDOFF;

  const { before, call, between, readsField, after } = caller.lines;
  const editorLines: EditorLine[] = [];
  let at = importStart;
  const type = (text: string) => {
    editorLines.push({ at, text });
    at += typingTicks(text);
    const typedAt = at;
    at += BEAT;
    return typedAt;
  };

  before.forEach(type);
  const popupOpenAt = at + typingTicks(call.typed);
  const popupCloseAt = popupOpenAt + POPUP_READ_TICKS;
  editorLines.push({
    at,
    text: call.typed + call.accepted,
    hold: { chars: call.typed.length, until: popupCloseAt },
  });
  const returnTypeAt = popupCloseAt + typingTicks(call.accepted) + BEAT;
  at = returnTypeAt + BEAT;
  between.forEach(type);
  const fieldReadAt = type(readsField);
  after.forEach(type);

  return {
    versionAt,
    filesAt,
    symbolsAt,
    generateDoneAt,
    importStart,
    popupOpenAt,
    popupCloseAt,
    returnTypeAt,
    fieldReadAt,
    editorLines,
    doneAt: at - BEAT,
  };
}

type TypedClientPhase = "define" | "generate" | "import";

export function useTypedClientClock(
  active: boolean,
  typedClient: TypedClient,
): { clock: number; phase: TypedClientPhase } {
  const { importStart, doneAt } = useTimeline(typedClient);
  const settled = doneAt + 2;
  const clock = usePreviewClock({
    active,
    tickMs: TICK_MS,
    loopAfter: settled + LOOP_HOLD,
    settled,
  });
  if (clock >= importStart) return { clock, phase: "import" };
  return { clock, phase: clock >= GENERATE_START ? "generate" : "define" };
}

/** Wraps between arguments only; a browser also breaks after the hyphens of an option. */
function Command({ children }: { children: string }) {
  return children.split(" ").map((word, index) => (
    <Fragment key={index}>
      {index > 0 && " "}
      <span className="whitespace-nowrap">{word}</span>
    </Fragment>
  ));
}

function Caret() {
  return <span className="animate-pulse text-brand">▍</span>;
}

function panelState(active: boolean): string {
  return `marketing-typed-visual flex min-w-0 flex-1 flex-col font-mono text-card-foreground transition-colors duration-500 motion-reduce:transition-none ${
    active ? "border-brand/45" : "border-input"
  }`;
}

function SkeletonBar({ width }: { width: string }) {
  return (
    <span
      aria-hidden="true"
      className={`block h-[7px] rounded-md bg-muted-foreground/20 ${width}`}
    />
  );
}

function typedFrom(clock: number, at: number): number {
  return Math.max(0, Math.floor((clock - at) * CHARS_PER_TICK));
}

type PanelProps = TypedClient & { clock: number; active: boolean };

export function GeneratedPackagePanel({ clock, active, sample, language }: PanelProps) {
  const timeline = useTimeline({ sample, language });
  const generate = exportCommand(language);
  const shown = typedFrom(clock, GENERATE_START);
  const command = generate.slice(0, shown);
  const typing = shown > 0 && shown < generate.length;
  const versionReady = clock >= timeline.versionAt;
  const done = clock >= timeline.generateDoneAt;

  return (
    <MarketingCard surface="frame" className={panelState(active)}>
      <div className="typed-panel-bar flex min-h-9 min-w-0 flex-wrap items-center gap-x-2 gap-y-1 border-b border-border px-3.5 py-1.5 text-2xs">
        <span className="text-brand">$</span>
        <span className="relative min-w-32 flex-1 break-words text-foreground [overflow-wrap:anywhere]">
          <span aria-hidden="true" className="invisible">
            <Command>{generate}</Command>▍
          </span>
          <span className="absolute inset-0">
            <Command>{command}</Command>
            {typing ? <Caret /> : null}
          </span>
        </span>
        <span className="ml-auto grid shrink-0 text-3xs tracking-widest text-muted-foreground uppercase">
          <span className={`col-start-1 row-start-1 ${done ? "" : "invisible"}`}>written</span>
          <span className={`col-start-1 row-start-1 ${done ? "invisible" : ""}`}>resolving</span>
        </span>
      </div>

      <div className="flex min-w-0 flex-1 flex-col gap-4 p-4 sm:p-5">
        <div className="typed-package-heading flex min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1.5">
          <span className="typed-package-path min-w-0 truncate text-xs text-foreground">
            {sample.path}
          </span>
          <span
            className={
              versionReady
                ? "inline-flex shrink-0 items-center gap-1.5 rounded-md border border-positive/30 bg-positive/10 px-2 py-0.5 text-3xs text-positive"
                : "inline-flex shrink-0 items-center gap-1.5 rounded-md border border-border px-2 py-0.5 text-3xs text-muted-foreground"
            }
          >
            <span className={`inline-flex ${versionReady ? "" : "invisible"}`}>
              <StatusDot />
            </span>
            <span className="grid">
              <span className={`col-start-1 row-start-1 ${versionReady ? "" : "invisible"}`}>
                {sample.version}
              </span>
              <span className={`col-start-1 row-start-1 ${versionReady ? "invisible" : ""}`}>
                hashing manifest
              </span>
            </span>
          </span>
        </div>

        <MarketingCard surface="inset" className="grid gap-1 p-3">
          {sample.files.map((file, index) => {
            const ready = clock >= timeline.filesAt[index];
            return (
              <div className="flex min-h-6.5 min-w-0 items-center gap-2 px-1 py-1" key={file}>
                <i
                  aria-hidden="true"
                  className={`size-1 shrink-0 rounded-full ${
                    ready ? "bg-brand" : "bg-muted-foreground/40"
                  }`}
                />
                <span className={`min-w-0 flex-1 ${ready ? "hidden" : ""}`}>
                  <SkeletonBar width="w-3/4" />
                </span>
                <span
                  className={`min-w-0 truncate text-3xs text-foreground ${ready ? "" : "hidden"}`}
                >
                  {file}
                </span>
              </div>
            );
          })}
        </MarketingCard>

        <div className="flex min-w-0 flex-col">
          <div className="mb-1.5 flex items-center justify-between text-3xs tracking-widest text-muted-foreground">
            <span>Methods and models</span>
            <span className="uppercase">
              {done ? `${sample.symbols.length} symbols` : "generating"}
            </span>
          </div>
          <MarketingCard surface="raised" className="flex min-w-0 flex-col px-3 py-1">
            {sample.symbols.map((item, index) => {
              const ready = clock >= timeline.symbolsAt[index];
              return (
                <div
                  className="typed-symbol-row relative flex min-h-7 min-w-0 flex-wrap items-baseline gap-x-2 gap-y-1 py-3"
                  key={item.name}
                >
                  <span
                    className={`absolute inset-x-0 top-1/2 -translate-y-1/2 ${ready ? "hidden" : ""}`}
                  >
                    <SkeletonBar width="w-2/3" />
                  </span>
                  <span
                    className={`typed-symbol-name shrink-0 text-2xs text-foreground ${ready ? "" : "invisible"}`}
                  >
                    {item.name}
                  </span>
                  <span
                    className={`typed-symbol-signature min-w-0 flex-1 truncate text-2xs text-muted-foreground ${ready ? "" : "invisible"}`}
                  >
                    {highlight(item.signature, language.syntax)}
                  </span>
                  <span
                    className={`shrink-0 text-3xs tracking-widest text-muted-foreground uppercase max-[520px]:hidden ${
                      ready ? "" : "invisible"
                    }`}
                  >
                    {item.kind}
                  </span>
                </div>
              );
            })}
          </MarketingCard>
        </div>
      </div>
    </MarketingCard>
  );
}

function typedChars(clock: number, line: EditorLine): number {
  const typed = typedFrom(clock, line.at);
  if (!line.hold) return typed;
  const { chars, until } = line.hold;
  return clock < until ? Math.min(typed, chars) : chars + typedFrom(clock, until);
}

export function TypedImportPanel({ clock, active, sample, language }: PanelProps) {
  const timeline = useTimeline({ sample, language });
  const { file, manifest, toolchain, completion, returned } = sample.caller;
  const popupOpen = clock >= timeline.popupOpenAt && clock < timeline.popupCloseAt;
  const returnReady = clock >= timeline.returnTypeAt;
  const fieldRead = clock >= timeline.fieldReadAt;
  const settled = clock >= timeline.doneAt;

  return (
    <MarketingCard surface="frame" className={panelState(active)}>
      <div className="typed-editor-tabs flex min-h-9 items-center gap-1 border-b border-border px-2.5 text-3xs">
        <span className="rounded-md border border-border bg-background/60 px-2 py-0.5 text-foreground">
          {file}
        </span>
        <span className="px-2 py-0.5 text-muted-foreground">{manifest}</span>
        <span className="ml-auto shrink-0 truncate text-3xs tracking-widest text-muted-foreground uppercase">
          your codebase
        </span>
      </div>

      <div className="flex min-w-0 flex-1 flex-col gap-4 p-4 sm:p-5">
        <MarketingCard
          surface="inset"
          className="flex min-w-0 flex-col p-3 max-sm:overflow-x-auto"
          tabIndex={0}
          role="region"
          aria-label="Code example"
        >
          {timeline.editorLines.map((line, index) => {
            const shown = typedChars(clock, line);
            const caret = shown > 0 && shown < line.text.length;
            return (
              <div
                className="typed-code-line flex min-w-0 gap-2.5 text-2xs leading-relaxed"
                key={index}
              >
                <span className="w-4 shrink-0 text-right text-muted-foreground/50">
                  {index + 1}
                </span>
                <span className="relative min-w-0 break-words whitespace-pre-wrap text-muted-foreground [overflow-wrap:anywhere] max-sm:whitespace-pre">
                  <span aria-hidden="true" className="invisible">
                    {highlight(line.text, language.syntax)}▍
                  </span>
                  <span className="absolute inset-0">
                    {highlight(line.text.slice(0, shown), language.syntax)}
                    {caret ? <Caret /> : null}
                  </span>
                </span>
              </div>
            );
          })}
        </MarketingCard>

        <div className="flex min-h-20 min-w-0 flex-col justify-start">
          {popupOpen ? (
            <MarketingCard
              surface="raised"
              className="typed-editor-inspector ml-6 min-w-0"
              key="popup"
            >
              <div className="flex items-center justify-between border-b border-border px-2 py-1 text-3xs tracking-widest text-muted-foreground uppercase">
                <span className="truncate">{completion.owner}</span>
                <span className="shrink-0">members</span>
              </div>
              {completion.members.map((member, index) => (
                <div
                  className={`flex min-w-0 items-baseline gap-2 px-2 py-1 ${
                    index === 0 ? "bg-brand/15" : ""
                  }`}
                  key={member.name}
                >
                  <span className="w-8 shrink-0 text-3xs tracking-widest text-brand uppercase">
                    {member.badge}
                  </span>
                  <span
                    className={`shrink-0 text-2xs ${
                      index === 0 ? "text-foreground" : "text-muted-foreground"
                    }`}
                  >
                    {member.name}
                  </span>
                  <span className="min-w-0 truncate text-3xs text-muted-foreground">
                    {highlight(member.signature, language.syntax)}
                  </span>
                </div>
              ))}
            </MarketingCard>
          ) : returnReady ? (
            <MarketingCard
              surface="raised"
              className="typed-editor-inspector ml-6 min-w-0"
              key="result"
            >
              <div className="flex min-w-0 items-baseline justify-between gap-2 border-b border-border px-2 py-1">
                <span className="min-w-0 truncate text-2xs">
                  {highlight(returned.declaration, language.syntax)}
                </span>
                <span className="shrink-0 text-3xs tracking-widest text-muted-foreground uppercase">
                  returned
                </span>
              </div>
              {returned.fields.map((field) => {
                const read = fieldRead && field.name === returned.read;
                return (
                  <div
                    className={`flex min-w-0 items-baseline gap-2 px-2 py-0.5 ${
                      read ? "bg-brand/15" : ""
                    }`}
                    key={field.name}
                  >
                    <span
                      className={`min-w-0 truncate text-3xs ${
                        read ? "text-foreground" : "text-muted-foreground"
                      }`}
                    >
                      {highlight(field.signature, language.syntax)}
                    </span>
                    {read ? (
                      <span className="ml-auto shrink-0 text-3xs tracking-widest text-brand uppercase">
                        read
                      </span>
                    ) : null}
                  </div>
                );
              })}
            </MarketingCard>
          ) : null}
        </div>

        <div className="flex min-h-6 items-center gap-2 border-t border-border pt-1.5 mt-auto text-3xs tracking-widest text-muted-foreground uppercase">
          <span
            className={`inline-flex items-center gap-1.5 ${
              settled ? "text-positive" : "text-muted-foreground"
            }`}
          >
            {settled ? <StatusDot /> : null} 0 problems
          </span>
          <span className="ml-auto shrink-0 truncate">{toolchain} · fully typed</span>
        </div>
      </div>
    </MarketingCard>
  );
}
