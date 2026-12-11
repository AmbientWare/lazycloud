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
    <div className="flex min-w-0 flex-col">
      <dt className="micro-label mb-1">{label}</dt>
      <dd
        className={cn("mt-auto truncate tabular-nums", mono && "font-mono")}
        title={title ?? (typeof value === "string" ? value : undefined)}
      >
        {value}
      </dd>
    </div>
  );
}
