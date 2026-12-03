import type { ReactNode } from "react";

import { EXAMPLES_URL } from "@/lib/env";
import { cn } from "@/lib/utils";

import { StatusDot } from "./MarketingPrimitives";
import { MarketingReveal } from "./MarketingReveal";
import { usePreviewActivity, usePreviewClock } from "./usePreviewActivity";
import "./bento.css";

export const floating = "absolute border border-input bg-card";

const LAST_TICK = 9;

export function BentoGrid({
  children,
  columns = "sm:grid-cols-2 lg:grid-cols-6",
}: {
  children: (tick: number) => ReactNode;
  columns?: string;
}) {
  const { active, previewRef, animationState } = usePreviewActivity<HTMLDivElement>({
    threshold: 0.15,
  });
  const tick = usePreviewClock({
    active,
    tickMs: 1000,
    loopAfter: LAST_TICK,
    settled: LAST_TICK,
  });
  return (
    <div data-animation-state={animationState} ref={previewRef}>
      <MarketingReveal className={cn("grid gap-px border border-input bg-input", columns)}>
        {children(tick)}
      </MarketingReveal>
    </div>
  );
}

const cellSpan = {
  large: "sm:col-span-2 lg:col-span-3",
  small: "lg:col-span-2 last:sm:col-span-2",
  wide: "sm:col-span-2 lg:col-span-6 lg:grid lg:grid-cols-[2fr_3fr]",
};

export function BentoCell({
  size,
  title,
  body,
  example,
  children,
}: {
  size: keyof typeof cellSpan;
  title: string;
  body: string;
  example?: { app: string; workload: string };
  children: ReactNode;
}) {
  const small = size === "small";
  return (
    <article className={cn("flex min-w-0 flex-col bg-background", cellSpan[size])}>
      <div className={cn("p-6 sm:p-8", !small && "lg:p-10")}>
        <h3
          className={cn(
            "text-balance",
            small ? "text-2xl font-medium tracking-tight" : "text-heading",
          )}
        >
          {title}
        </h3>
        <p className="mt-3 max-w-prose text-sm leading-relaxed text-muted-foreground sm:text-base">
          {body}
        </p>
      </div>
      <div
        className={cn(
          "bento-stage mt-auto",
          small ? "h-52" : "h-64",
          size === "wide" && "lg:mt-0 lg:h-auto lg:min-h-80",
        )}
        aria-hidden="true"
      >
        {children}
      </div>
      {example ? (
        <a
          className="flex items-center gap-2 border-t border-input px-6 py-2.5 font-mono text-2xs text-muted-foreground transition-colors hover:bg-muted sm:px-8"
          href={`${EXAMPLES_URL}/${example.app}`}
        >
          <StatusDot />
          <span className="truncate text-foreground">{example.app}</span>
          <span className="ml-auto shrink-0">{example.workload} on LazyCloud</span>
        </a>
      ) : null}
    </article>
  );
}
