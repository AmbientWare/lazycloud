import { useEffect, useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";

import type { Schemas } from "@/lib/api/client";
import { formatWholeDollars } from "@/lib/money";
import { pricingCatalogQueryOptions } from "@/lib/queries/pricing";
import { cn } from "@/lib/utils";

import { MarketingCard, SectionHeading, section, shell } from "./MarketingPrimitives";
import { MarketingReveal } from "./MarketingReveal";
import { automaticPlacement, fleetShapeRate } from "./UsageRates";
import { usePreviewActivity } from "./usePreviewActivity";

const HOURS = 24;
const STEPS_PER_HOUR = 4;
const STEPS = HOURS * STEPS_PER_HOUR;
const SWEEP_MS = 6_000;

const bump = (hour: number, centre: number, width: number) =>
  Math.exp(-((hour - centre) ** 2) / width);

function series(load: (hour: number, n: number) => number): number[] {
  return Array.from({ length: STEPS + 1 }, (_, n) =>
    Math.max(0, Math.round(load(n / STEPS_PER_HOUR, n))),
  );
}

const resources = [
  {
    key: "gpu",
    name: "GPU",
    unit: "GPUs",
    hours: "GPU-hrs",
    fill: "fill-chart-1",
    swatch: "bg-chart-1",
    load: series((h, n) => 6 + 84 * bump(h, 15, 14) + Math.sin(n * 1.7) * 4 * bump(h, 15, 30)),
  },
  {
    key: "cpu",
    name: "CPU",
    unit: "cores",
    hours: "core-hrs",
    fill: "fill-chart-2",
    swatch: "bg-chart-2",
    load: series(
      (h, n) => 90 + 420 * bump(h, 10, 8) + 330 * bump(h, 20, 5) + Math.sin(n * 0.9) * 18,
    ),
  },
  {
    key: "memory",
    name: "Memory",
    unit: "GiB",
    hours: "GiB-hrs",
    fill: "fill-chart-3",
    swatch: "bg-chart-3",
    load: series(
      (h, n) =>
        500 +
        1_900 * Math.exp(-(((h - 3) / 2.4) ** 4)) +
        500 * bump(h, 14, 30) +
        Math.sin(n * 0.5) * 40,
    ),
  },
] as const;

type ResourceKey = (typeof resources)[number]["key"];
type Rates = Record<ResourceKey, number> & { gpuType: string };

function baseRates(catalog: Schemas["PricingCatalog"] | undefined): Rates | undefined {
  const gpu = catalog?.gpu_rates.find((rate) => rate.enabled);
  const placement = catalog && automaticPlacement(catalog);
  const compute = placement && fleetShapeRate(placement);
  if (!gpu || !compute) return undefined;
  return {
    gpuType: gpu.gpu_type,
    gpu: gpu.nanos_per_card_hour.platform_fleet,
    cpu: compute.nanos_per_cpu_hour,
    memory: compute.nanos_per_memory_gib_hour,
  };
}

const chart = { width: 720, height: 300, left: 34, bottom: 22, top: 8 };
const plotWidth = chart.width - chart.left;
const plotHeight = chart.height - chart.bottom - chart.top;
const x = (n: number) => chart.left + (n / STEPS) * plotWidth;
const hourTicks = [
  { hour: 0, label: "12 AM" },
  { hour: 6, label: "6 AM" },
  { hour: 12, label: "12 PM" },
  { hour: 18, label: "6 PM" },
  { hour: 24, label: "12 AM" },
];

function billing(rates: Rates) {
  const reserved = resources.reduce((sum, r) => sum + Math.max(...r.load) * rates[r.key], 0);
  const ceiling = Math.ceil(reserved / 25e9) * 25e9;
  const y = (nanos: number) => chart.top + plotHeight * (1 - nanos / ceiling);
  let floor = Array.from({ length: STEPS + 1 }, () => 0);
  const bands = resources.map((r) => {
    const top = floor.map((below, n) => below + (r.load[n] ?? 0) * rates[r.key]);
    const upper = top.map((nanos, n) => `${n === 0 ? "M" : "L"}${x(n)} ${y(nanos)}`).join(" ");
    const lower = floor
      .map((nanos, n) => `L${x(n)} ${y(nanos)}`)
      .reverse()
      .join(" ");
    floor = top;
    return { key: r.key, fill: r.fill, path: `${upper} ${lower} Z` };
  });
  const total = floor.map((nanos, n) => `${n === 0 ? "M" : "L"}${x(n)} ${y(nanos)}`).join(" ");
  const idle = `${total} L${x(STEPS)} ${y(reserved)} L${x(0)} ${y(reserved)} Z`;
  return { bands, idle, reservedY: y(reserved), ceiling, y };
}

function useSweep(inView: boolean, onScreen: boolean, settled: boolean): number {
  const [progress, setProgress] = useState(0);
  const [started, setStarted] = useState(false);
  if (inView && !started) setStarted(true);
  if (!onScreen && started) {
    setStarted(false);
    setProgress(0);
  }

  useEffect(() => {
    if (!started || settled) return;
    let frame = 0;
    const startedAt = performance.now();
    const step = (now: number) => {
      const next = Math.min(1, (now - startedAt) / SWEEP_MS);
      setProgress(next);
      if (next < 1) frame = requestAnimationFrame(step);
    };
    frame = requestAnimationFrame(step);
    return () => cancelAnimationFrame(frame);
  }, [started, settled]);

  return settled ? 1 : progress;
}

export function DemandCost() {
  const rates = baseRates(useQuery(pricingCatalogQueryOptions()).data);
  return rates ? <DemandCostSection rates={rates} /> : null;
}

function DemandCostSection({ rates }: { rates: Rates }) {
  const {
    active: onScreen,
    previewRef: cardRef,
    animationState,
  } = usePreviewActivity<HTMLElement>();
  const { active: inView, previewRef: plotRef } = usePreviewActivity({ threshold: 0.35 });
  const progress = useSweep(inView, onScreen, animationState === "settled");

  const bill = useMemo(() => billing(rates), [rates]);
  const step = Math.round(progress * STEPS);
  const lines = resources.map((r) => {
    const peak = Math.max(...r.load);
    const hoursUsed = (upTo: number) =>
      r.load.slice(1, upTo + 1).reduce((sum, amount) => sum + amount, 0) / STEPS_PER_HOUR;
    const unit = r.key === "gpu" ? `${rates.gpuType} ${r.unit}` : r.unit;
    return {
      key: r.key,
      name: r.name,
      swatch: r.swatch,
      detail: `${peak.toLocaleString()} ${unit} at peak, ${Math.round(hoursUsed(STEPS)).toLocaleString()} ${r.hours} used`,
      reserved: (peak * step * rates[r.key]) / STEPS_PER_HOUR,
      used: hoursUsed(step) * rates[r.key],
    };
  });
  const reserved = lines.reduce((total, line) => total + line.reserved, 0);
  const used = lines.reduce((total, line) => total + line.used, 0);

  return (
    <section id="cost" className={section}>
      <div className={shell}>
        <SectionHeading
          title={
            <>
              Pay for what <em>runs</em>
            </>
          }
          body="Rented servers bill around the clock, even when nothing is running. LazyCloud bills by the second, only while your code runs. Here is the same day of work billed both ways."
        />
        <MarketingReveal delay={80}>
          <MarketingCard surface="frame" asChild>
            <article
              ref={cardRef}
              className="grid min-w-0 grid-cols-1 gap-6 p-4 sm:p-6 lg:grid-cols-[minmax(0,5fr)_minmax(0,3fr)] lg:gap-10"
            >
              <div ref={plotRef} className="min-w-0">
                <svg
                  className="w-full font-mono text-2xs"
                  viewBox={`0 0 ${chart.width} ${chart.height}`}
                  role="img"
                  aria-label="Hourly cost of GPU, CPU and memory through a day, under the flat cost of machines sized for every peak"
                >
                  <defs>
                    <clipPath id="demand-sweep">
                      <rect
                        x={chart.left}
                        y={0}
                        width={plotWidth * progress}
                        height={chart.height}
                      />
                    </clipPath>
                    <pattern
                      id="demand-idle"
                      width={6}
                      height={6}
                      patternUnits="userSpaceOnUse"
                      patternTransform="rotate(45)"
                    >
                      <line className="stroke-muted-foreground/40" x1={0} x2={0} y1={0} y2={6} />
                    </pattern>
                  </defs>
                  {[0, bill.ceiling / 2, bill.ceiling].map((nanos) => (
                    <g key={nanos}>
                      <line
                        className="stroke-border/60"
                        x1={chart.left}
                        x2={chart.width}
                        y1={bill.y(nanos)}
                        y2={bill.y(nanos)}
                      />
                      <text
                        className="fill-muted-foreground"
                        x={chart.left - 6}
                        y={bill.y(nanos) + 3}
                        textAnchor="end"
                      >
                        {formatWholeDollars(nanos)}
                      </text>
                    </g>
                  ))}
                  {hourTicks.map(({ hour, label }) => (
                    <text
                      className="fill-muted-foreground"
                      key={hour}
                      x={x(hour * STEPS_PER_HOUR)}
                      y={chart.height - 6}
                      textAnchor={hour === 0 ? "start" : hour === HOURS ? "end" : "middle"}
                    >
                      {label}
                    </text>
                  ))}
                  <g clipPath="url(#demand-sweep)">
                    <path d={bill.idle} fill="url(#demand-idle)" />
                    {bill.bands.map((band) => (
                      <path className={cn(band.fill, "opacity-85")} d={band.path} key={band.key} />
                    ))}
                    <line
                      className="stroke-foreground"
                      x1={chart.left}
                      x2={chart.width}
                      y1={bill.reservedY}
                      y2={bill.reservedY}
                      strokeWidth={1.5}
                    />
                  </g>
                </svg>
                <p className="mt-3 flex flex-wrap gap-x-5 gap-y-1 text-xs text-muted-foreground">
                  <span>Cost per hour</span>
                  <span className="flex items-center gap-2">
                    <i className="h-px w-4 bg-foreground" />
                    Always-on servers
                  </span>
                  <span className="flex items-center gap-2">
                    <i className="size-2 border border-muted-foreground/60" />
                    Paid for, not used
                  </span>
                </p>
              </div>

              <table className="w-full self-center text-sm">
                <thead>
                  <tr className="text-xs text-muted-foreground">
                    <th className="pb-2 text-left font-normal">One day</th>
                    <th className="pb-2 text-right font-normal">Always-on</th>
                    <th className="pb-2 pl-4 text-right font-normal">LazyCloud</th>
                  </tr>
                </thead>
                <tbody>
                  {lines.map((line) => (
                    <tr className="border-t border-border/60 align-top" key={line.key}>
                      <th className="py-2.5 text-left font-normal">
                        <span className="flex items-center gap-2">
                          <i className={cn("size-2 shrink-0", line.swatch)} />
                          {line.name}
                        </span>
                        <span className="mt-1 block font-mono text-2xs text-muted-foreground">
                          {line.detail}
                        </span>
                      </th>
                      <td className="py-2.5 text-right font-mono text-xs text-muted-foreground tabular-nums">
                        {formatWholeDollars(line.reserved)}
                      </td>
                      <td className="py-2.5 pl-4 text-right font-mono text-xs tabular-nums">
                        {formatWholeDollars(line.used)}
                      </td>
                    </tr>
                  ))}
                </tbody>
                <tfoot>
                  <tr className="border-t border-border/60 align-baseline">
                    <th className="pt-4 text-left text-xs font-normal text-muted-foreground">
                      {progress === 1 ? (
                        <span className="text-sm font-medium text-positive">
                          {Math.round((1 - used / reserved) * 100)}% less
                        </span>
                      ) : (
                        "Total"
                      )}
                    </th>
                    <td className="pt-4 text-right text-xl font-medium tracking-tight text-muted-foreground tabular-nums">
                      {formatWholeDollars(reserved)}
                    </td>
                    <td className="pt-4 pl-4 text-right text-4xl font-medium tracking-tight tabular-nums">
                      {formatWholeDollars(used)}
                    </td>
                  </tr>
                </tfoot>
              </table>
            </article>
          </MarketingCard>
        </MarketingReveal>
      </div>
    </section>
  );
}
