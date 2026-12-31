export const NANOS_PER_DOLLAR = 1_000_000_000;
export const MICROS_PER_DOLLAR = 1_000_000;
export const CENTS_PER_DOLLAR = 100;

export function dollarsToCents(value: string): number {
  const cents = Math.round(Number(value) * CENTS_PER_DOLLAR);
  return /^\d+(\.\d{1,2})?$/.test(value) && Number.isSafeInteger(cents) ? cents : NaN;
}

export function formatCostNanos(
  nanos: number,
  currency = "USD",
  maximumFractionDigits = Math.abs(nanos) > 0 && Math.abs(nanos) < 10_000_000 ? 9 : 2,
): string {
  const dollars = nanos / NANOS_PER_DOLLAR;
  return Intl.NumberFormat(undefined, {
    style: "currency",
    currency,
    currencyDisplay: "narrowSymbol",
    minimumFractionDigits: Math.min(2, maximumFractionDigits),
    maximumFractionDigits,
  }).format(dollars);
}

const TINY_COST_NANOS = 10_000;

export function formatCompactCostNanos(nanos: number, currency = "USD"): string {
  if (nanos <= 0 || nanos >= NANOS_PER_DOLLAR / CENTS_PER_DOLLAR)
    return formatCostNanos(nanos, currency);
  if (nanos < TINY_COST_NANOS) return `<${formatCostNanos(TINY_COST_NANOS, currency)}`;
  const twoDigits = 10 ** (Math.floor(Math.log10(nanos)) - 1);
  return formatCostNanos(Math.round(nanos / twoDigits) * twoDigits, currency);
}

const WHOLE_DOLLARS_FROM_NANOS = 10 * NANOS_PER_DOLLAR;

export function formatMonthlyNanos(nanos: number): string {
  return nanos < WHOLE_DOLLARS_FROM_NANOS ? formatCostNanos(nanos) : formatWholeDollars(nanos);
}

export function formatWholeDollars(nanos: number): string {
  return formatCostNanos(nanos, undefined, 0);
}
