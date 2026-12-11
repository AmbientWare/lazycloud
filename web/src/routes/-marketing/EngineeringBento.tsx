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
        <p className="border-b border-input px-4 py-2 text-2xs text-muted-foreground">
          training.py
        </p>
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
          <span className="block px-4 text-foreground">def train_model():</span>
          <span className="block px-4">{"    "}return train(dataset)</span>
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
              Infrastructure in <em>Python.</em>
            </>
          }
          body="Your team can review changes to compute, schedules, and retries in the same pull request as the code."
        />
        <BentoGrid>
          {(tick) => (
            <>
              <BentoCell
                size="large"
                title="Configure each function"
                body="Give a training job a GPU, set a retry limit, or schedule the next run in its decorator."
              >
                <CodeVisual tick={tick} />
              </BentoCell>
              <BentoCell
                size="large"
                title="Deploy the code you test"
                body="Debug locally, run once in the cloud, then deploy the same file from your terminal or CI."
              >
                <CheckVisual tick={tick} />
              </BentoCell>
              <BentoCell
                size="wide"
                title="LazyStack"
                body="Give Claude Code, Codex, and Cursor the same project rules for tests, code review, and deployment."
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
