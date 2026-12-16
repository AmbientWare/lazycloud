import { formatCostNanos, MICROS_PER_DOLLAR, NANOS_PER_DOLLAR } from "@/lib/money";

export const usd = (micros: number) =>
  formatCostNanos((micros * NANOS_PER_DOLLAR) / MICROS_PER_DOLLAR, "USD", 2);

export const dollarsText = (micros: number | undefined) =>
  micros === undefined ? "" : String(micros / MICROS_PER_DOLLAR);

export function limitMicros(text: string): number | undefined | null {
  if (!text.trim()) return undefined;
  const micros = Math.round(Number(text) * MICROS_PER_DOLLAR);
  return Number.isFinite(micros) && micros >= 1 ? micros : null;
}
