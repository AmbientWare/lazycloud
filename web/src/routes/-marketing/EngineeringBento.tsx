import { Circle, CircleCheck } from "lucide-react";
import { Link } from "@tanstack/react-router";

import { cn } from "@/lib/utils";

import { BentoCell, BentoGrid, floating } from "./Bento";
import { StackVisual } from "./LazyStack";
import { SectionHeading, section, shell } from "./MarketingPrimitives";
import { RequestVisual } from "./RequestVisual";

const stages = [
  { place: "Build on your laptop", command: "your editor and debugger", result: "Done" },
  {
    place: "Run it locally or in the cloud",
    command: "a local call or lazycloud run",
    result: "Done",
  },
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
              From idea to <em>production.</em>
            </>
          }
          body="Tell your agent what you need, and have it live without setting up servers."
        />
        <BentoGrid>
          {(tick) => (
            <>
              <BentoCell
                size="large"
                title="Ask for what you need"
                body="Describe it in your own words. Your agent builds it and puts it online."
              >
                <RequestVisual />
              </BentoCell>
              <BentoCell
                size="large"
                title="Go live when it works"
                body="Run it on your laptop or in the cloud, then put it in production."
              >
                <CheckVisual tick={tick} />
              </BentoCell>
              <BentoCell
                size="wide"
                title="Code you can trust"
                body="LazyStack gives Claude Code, Codex, and Cursor the same rules for testing and reviewing their work."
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
