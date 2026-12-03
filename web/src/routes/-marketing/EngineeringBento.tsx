import { Circle, CircleCheck, CornerDownLeft } from "lucide-react";
import { Link } from "@tanstack/react-router";

import { cn } from "@/lib/utils";

import { BentoCell, BentoGrid, floating } from "./Bento";
import { StackVisual } from "./LazyStack";
import { SectionHeading, section, shell } from "./MarketingPrimitives";

const asks = [
  { ask: "Run it every Monday at 9", code: 'cron="0 9 * * 1",' },
  { ask: "Retry it if it fails", code: "retries=3," },
  { ask: "Give it a GPU", code: "gpu=GpuType.L4," },
] as const;

function CodeVisual({ tick }: { tick: number }) {
  const current = Math.min(Math.floor(tick / 3), asks.length - 1);
  return (
    <>
      <div
        className={cn(
          floating,
          "top-18 -right-10 -bottom-6 left-6 font-mono text-xs leading-relaxed sm:left-10",
        )}
      >
        <p className="border-b border-input px-4 py-2 text-2xs text-muted-foreground">report.py</p>
        <pre className="m-0 py-2 text-muted-foreground">
          <span className="block px-4">
            <span className="text-brand">@app.function</span>(
          </span>
          {asks.map((entry, index) => (
            <span
              className={cn(
                "block border-l-2 px-4 pl-10 text-foreground transition-colors duration-500",
                index === current ? "border-brand bg-brand/10" : "border-transparent",
              )}
              key={entry.code}
            >
              {entry.code}
            </span>
          ))}
          <span className="block px-4">)</span>
          <span className="block px-4 text-foreground">def weekly_report():</span>
          <span className="block px-4">{"    "}return totals(last_week())</span>
        </pre>
      </div>
      <p
        className={cn(
          floating,
          "top-2 right-6 left-6 flex items-center justify-between gap-3 px-4 py-3 text-sm sm:left-10",
        )}
      >
        {asks[current].ask}
        <CornerDownLeft className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
      </p>
    </>
  );
}

const stages = [
  { place: "Build on your laptop", command: "your editor and debugger", result: "Done" },
  { place: "Run it in the cloud", command: "lazycloud run", result: "Done" },
  { place: "Deploy to production", command: "lazycloud deploy", result: "Live" },
] as const;

function CheckVisual({ tick }: { tick: number }) {
  const reached = Math.floor(tick / 2);
  return (
    <div className={cn(floating, "top-2 -right-10 -bottom-6 left-6 sm:left-10")}>
      {stages.map((stage, index) => {
        const done = index < reached;
        const running = index === reached;
        return (
          <div
            className="grid grid-cols-[auto_1fr_auto] items-center gap-x-3 border-b border-input px-4 py-3.5"
            key={stage.place}
          >
            {done ? (
              <CircleCheck className="size-4 text-positive" />
            ) : (
              <Circle
                className={cn("size-4", running ? "text-brand" : "text-muted-foreground/40")}
              />
            )}
            <span className="text-sm font-medium">{stage.place}</span>
            <span
              className={cn(
                "pr-10 text-xs",
                done ? "text-positive" : running ? "text-brand" : "text-muted-foreground/40",
              )}
            >
              {done ? stage.result : running ? "Running" : "Waiting"}
            </span>
            <span className="col-start-2 font-mono text-2xs text-muted-foreground">
              {stage.command}
            </span>
          </div>
        );
      })}
    </div>
  );
}

export function EngineeringBento() {
  return (
    <section id="agentic-engineering" className={section}>
      <div className={shell}>
        <SectionHeading
          place="center"
          title={
            <>
              Code that feels <em>like no-code.</em>
            </>
          }
          body="Whether this is your first app or your hundredth service, you and your agent write Python, run it and deploy it."
        />
        <BentoGrid>
          {(tick) => (
            <>
              <BentoCell
                size="large"
                title="Just Python, from you or your agent"
                body="Each change is one line of code. No DevOps, YAML or Dockerfiles."
              >
                <CodeVisual tick={tick} />
              </BentoCell>
              <BentoCell
                size="large"
                title="Same code, laptop to production"
                body="Nothing is rewritten between building it, running it in the cloud and deploying it."
              >
                <CheckVisual tick={tick} />
              </BentoCell>
              <BentoCell
                size="wide"
                title="LazyStack"
                body="Curated skills and rules that keep agent code clean, added to Claude Code, Codex and Cursor with one command."
              >
                <StackVisual tick={tick} />
              </BentoCell>
            </>
          )}
        </BentoGrid>
        <Link
          className="mt-8 inline-flex min-h-11 items-center text-sm font-semibold text-foreground underline decoration-brand underline-offset-4"
          to="/platform"
        >
          See how the platform works
        </Link>
      </div>
    </section>
  );
}
