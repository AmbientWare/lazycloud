import type { Schemas } from "@/lib/api/client";

type AccountActivityMeasure = Schemas["ActivityMeasure"];
type AccountActivityUnit = Schemas["ActivityUnit"];

export const MEASURE_GROUPS: readonly {
  label: string;
  measures: readonly AccountActivityMeasure[];
}[] = [
  { label: "Started", measures: ["containers", "tasks"] },
  { label: "Allocated", measures: ["cpu", "memory", "gpu"] },
];

export const measureLabels = {
  containers: "Containers",
  tasks: "Tasks",
  cpu: "CPU",
  memory: "Memory",
  gpu: "GPUs",
} as const satisfies Record<AccountActivityMeasure, string>;

export const unitAxisLabels = {
  starts: "starts",
  cores: "CPU",
  gibibytes: "GiB",
  gpus: "GPUs",
} as const satisfies Record<AccountActivityUnit, string>;

function formatQuantity(value: number, unit: AccountActivityUnit): string {
  if (unit === "starts") return Math.round(value).toLocaleString();
  if (value <= 0) return "0";
  if (value < 0.01) return "<0.01";
  const digits = value >= 100 ? 0 : value >= 10 ? 1 : 2;
  return value.toLocaleString(undefined, { maximumFractionDigits: digits });
}

export function formatTick(value: number, unit: AccountActivityUnit): string {
  if (unit === "starts") return Math.round(value).toLocaleString();
  const digits = value >= 100 ? 0 : value >= 10 ? 1 : value >= 1 ? 2 : 4;
  return value.toLocaleString(undefined, { maximumFractionDigits: digits });
}

export function formatReading(value: number, unit: AccountActivityUnit): string {
  const quantity = formatQuantity(value, unit);
  return unit === "starts" ? quantity : `${quantity} ${unitAxisLabels[unit]}`;
}

export function windowSummary(
  total: number,
  unit: AccountActivityUnit,
): { reading: string; caption: string } {
  return unit === "starts"
    ? { reading: formatQuantity(total, unit), caption: "total starts" }
    : { reading: formatReading(total, unit), caption: "average allocation" };
}

export function emptyWindowMessage(measure: AccountActivityMeasure, rangeLabel: string): string {
  return countsEvents(measure)
    ? `No ${measureLabels[measure].toLowerCase()} started in the last ${rangeLabel}`
    : `Nothing was metered in the last ${rangeLabel}`;
}

export function flatWindowNote(measure: AccountActivityMeasure): string {
  return countsEvents(measure)
    ? "No starts in this period"
    : "No resources allocated in this period";
}

function countsEvents(measure: AccountActivityMeasure): boolean {
  return measure === "containers" || measure === "tasks";
}
