import { RadioOption } from "@/components/shared/RadioOption";
import type { Schemas } from "@/lib/api/client";
import { formatCompute } from "@/lib/format";

import { monthlyPrice } from "./database-labels";

export function DatabaseSizeOptions({
  sizes,
  highAvailability,
  value,
  onChange,
}: {
  sizes: Schemas["DatabaseSize"][];
  highAvailability: boolean;
  value: string | undefined;
  onChange: (size: string) => void;
}) {
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <span className="text-xs font-medium text-muted-foreground">Size</span>
      <div role="radiogroup" aria-label="Size" className="grid gap-1.5">
        {sizes.map((size) => (
          <RadioOption
            key={size.name}
            selected={value === size.name}
            onSelect={() => onChange(size.name)}
            title={<span className="font-mono">{size.name}</span>}
            detail={formatCompute(size)}
            aside={
              <>
                <span className="font-mono text-foreground">
                  {monthlyPrice(size, highAvailability)}
                </span>{" "}
                a month
              </>
            }
          />
        ))}
      </div>
      <span className="text-xs text-muted-foreground">
        About what {highAvailability ? "the primary and its standby cost" : "the database costs"}{" "}
        running all month. The disk and backups bill on top.
      </span>
    </div>
  );
}
