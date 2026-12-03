import type { Schemas } from "@/lib/api/client";

type AccountActivitySeries = Schemas["AccountActivitySeries"];

export const ACTIVITY_SERIES_LIMIT = 4;

const ACTIVITY_COLORS: readonly string[] = [
  "var(--chart-2)",
  "var(--chart-4)",
  "var(--chart-3)",
  "var(--chart-1)",
];

const FOLDED_COLOR = "var(--muted-foreground)";

export function activitySeriesColor(series: AccountActivitySeries, index: number): string {
  if (series.kind === "other") return FOLDED_COLOR;
  return ACTIVITY_COLORS[index] ?? FOLDED_COLOR;
}

export function activitySeriesLabels(series: readonly AccountActivitySeries[]): string[] {
  const bases = series.map(baseLabel);
  const seen = new Map<string, number>();
  for (const base of bases) seen.set(base, (seen.get(base) ?? 0) + 1);
  return bases.map((base, index) => {
    const workspace = series[index]?.workspace;
    if ((seen.get(base) ?? 0) < 2 || !workspace) return base;
    return `${base} · ${workspace}`;
  });
}

function baseLabel(series: AccountActivitySeries): string {
  if (series.kind === "other") return "Other apps";
  if (series.kind === "unassigned") return "Outside an app";
  return series.app || "Deleted app";
}

export function activitySeriesKey(index: number): string {
  return `series-${index}`;
}

export function splitGeneratedName(label: string): { name: string; identifier: string } {
  const match = /^(.+[-_])([0-9a-f]{8,})$/i.exec(label);
  if (!match) return { name: label, identifier: "" };
  return { name: match[1] ?? label, identifier: match[2] ?? "" };
}
