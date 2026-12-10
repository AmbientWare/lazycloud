import type { Schemas } from "@/lib/api/client";
import { formatCompute } from "@/lib/format";
import { formatCostNanos } from "@/lib/money";

import { MarketingCard } from "./MarketingPrimitives";

/** What each database size costs for a month of running, from the pricing catalog. */
export function DatabasePrices({
  sizes,
  monthHours,
}: {
  sizes: readonly Schemas["DatabaseSize"][];
  monthHours: number;
}) {
  return (
    <MarketingCard surface="frame" className="p-4 sm:p-5">
      <MarketingCard surface="inset" className="px-3 py-1 [--surface-grain-blend:soft-light]">
        <table className="w-full text-sm tabular-nums">
          <thead>
            <tr className="border-b border-border/50 text-left text-xs text-muted-foreground">
              <th className="py-2 pr-3 font-medium" scope="col">
                Size
              </th>
              <th className="px-3 py-2 text-right font-medium" scope="col">
                Single node
              </th>
              <th className="py-2 pl-3 text-right font-medium" scope="col">
                With high availability
              </th>
            </tr>
          </thead>
          <tbody>
            {sizes.map((size) => (
              <tr className="border-b border-border/50 last:border-b-0" key={size.name}>
                <th className="py-2 pr-3 text-left font-normal" scope="row">
                  <span className="font-mono font-medium">{size.name}</span>
                  <span className="block text-xs whitespace-nowrap text-muted-foreground sm:ml-3 sm:inline">
                    {formatCompute(size)}
                  </span>
                </th>
                <td className="px-3 py-2 text-right font-mono font-medium text-brand">
                  {formatCostNanos(size.monthly_nanos)}
                </td>
                <td className="py-2 pl-3 text-right font-mono">
                  {formatCostNanos(size.high_availability_monthly_nanos)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </MarketingCard>
      <p className="mt-3 max-w-prose text-xs leading-relaxed text-muted-foreground">
        Per month of {monthHours} hours, billed by the second while the database runs. High
        availability adds a standby in another zone. Disks and backups bill at the storage rates.
      </p>
    </MarketingCard>
  );
}
