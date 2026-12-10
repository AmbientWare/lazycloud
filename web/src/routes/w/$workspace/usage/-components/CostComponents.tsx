import type { Schemas } from "@/lib/api/client";
import { formatCostNanos } from "@/lib/money";

import { COST_COMPONENT_LABELS } from "./cost-colors";

export function CostComponents({
  components,
  currency,
  labels,
}: {
  components: Schemas["UsageCostComponent"][];
  currency: string;
  labels?: Partial<typeof COST_COMPONENT_LABELS>;
}) {
  return (
    <ul className="flex flex-wrap gap-x-3 gap-y-1 text-2xs text-muted-foreground">
      {components
        .filter((component) => component.quantity > 0)
        .map((component) => (
          <li key={component.component} className="flex items-center gap-1.5">
            {labels?.[component.component] ?? COST_COMPONENT_LABELS[component.component]}
            <span className="font-mono tabular-nums text-foreground">
              {formatCostNanos(component.cost_nanos, currency)}
            </span>
          </li>
        ))}
    </ul>
  );
}
