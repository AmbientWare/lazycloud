import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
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
      <Select value={value} onValueChange={onChange}>
        <SelectTrigger aria-label="Size" className="w-full">
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {sizes.map((size) => (
            <SelectItem key={size.name} value={size.name}>
              <span className="font-mono">{size.name}</span>
              <span className="text-muted-foreground">{formatCompute(size)}</span>
              <span className="font-mono">{monthlyPrice(size, highAvailability)}</span>
              <span className="text-muted-foreground">a month</span>
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      <span className="text-xs text-muted-foreground">
        About what {highAvailability ? "the primary and its standby cost" : "the database costs"}{" "}
        running all month. The disk and backups bill on top.
      </span>
    </div>
  );
}
