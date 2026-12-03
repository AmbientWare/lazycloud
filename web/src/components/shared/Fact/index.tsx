import type { ReactNode } from "react";

import { cn } from "@/lib/utils";

export function Fact({
  label,
  value,
  mono = false,
  title,
}: {
  label: ReactNode;
  value: ReactNode;
  mono?: boolean;
  title?: string;
}) {
  return (
    <div className="min-w-0">
      <dt className="micro-label mb-1 truncate">{label}</dt>
      <dd
        className={cn("truncate tabular-nums", mono && "font-mono")}
        title={title ?? (typeof value === "string" ? value : undefined)}
      >
        {value}
      </dd>
    </div>
  );
}
