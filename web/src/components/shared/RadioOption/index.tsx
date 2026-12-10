import type { ReactNode } from "react";

import { cn } from "@/lib/utils";

export function RadioOption({
  selected,
  onSelect,
  title,
  detail,
  aside,
}: {
  selected: boolean;
  onSelect: () => void;
  title: ReactNode;
  detail?: ReactNode;
  /** Shown at the option's right edge, such as what it costs. */
  aside?: ReactNode;
}) {
  return (
    <button
      type="button"
      role="radio"
      aria-checked={selected}
      onClick={onSelect}
      className={cn(
        "flex items-center justify-between gap-3 rounded-md border px-3 py-2 text-left text-xs transition-colors",
        selected ? "border-foreground/40 bg-muted" : "border-border hover:bg-muted/50",
      )}
    >
      <span className="min-w-0">
        <span className="block font-medium">{title}</span>
        {detail ? <span className="block text-muted-foreground">{detail}</span> : null}
      </span>
      {aside ? <span className="shrink-0 text-right text-muted-foreground">{aside}</span> : null}
    </button>
  );
}
