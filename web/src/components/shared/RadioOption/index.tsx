import type { ReactNode } from "react";

import { cn } from "@/lib/utils";

export function RadioOption({
  selected,
  onSelect,
  title,
  detail,
}: {
  selected: boolean;
  onSelect: () => void;
  title: ReactNode;
  detail?: ReactNode;
}) {
  return (
    <button
      type="button"
      role="radio"
      aria-checked={selected}
      onClick={onSelect}
      className={cn(
        "rounded-md border px-3 py-2 text-left text-xs transition-colors",
        selected ? "border-foreground/40 bg-muted" : "border-border hover:bg-muted/50",
      )}
    >
      <span className="block font-medium">{title}</span>
      {detail ? <span className="block text-muted-foreground">{detail}</span> : null}
    </button>
  );
}
