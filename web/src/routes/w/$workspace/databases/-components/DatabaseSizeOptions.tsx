import { RadioOption } from "@/components/shared/RadioOption";
import type { Schemas } from "@/lib/api/client";

import { computeLabel } from "@/lib/database-labels";

export function DatabaseSizeOptions({
  sizes,
  value,
  onChange,
}: {
  sizes: Schemas["DatabaseSize"][];
  value: string | undefined;
  onChange: (size: string) => void;
}) {
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <span className="text-xs font-medium text-muted-foreground">Size</span>
      <div role="radiogroup" aria-label="Size" className="grid gap-1.5 sm:grid-cols-3">
        {sizes.map((size) => (
          <RadioOption
            key={size.name}
            selected={value === size.name}
            onSelect={() => onChange(size.name)}
            title={<span className="font-mono">{size.name}</span>}
            detail={computeLabel(size)}
          />
        ))}
      </div>
    </div>
  );
}
