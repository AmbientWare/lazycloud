import type { ReactNode } from "react";

import { cn } from "@/lib/utils";

export function RangeControl<Key extends string>({
  options,
  value,
  onChange,
  ariaLabel = "Range",
  className,
}: {
  options: readonly { key: Key; label: string; icon?: ReactNode }[];
  value: Key;
  onChange: (range: Key) => void;
  ariaLabel?: string;
  className?: string;
}) {
  return (
    <div
      role="group"
      aria-label={ariaLabel}
      className={cn(
        "flex items-center gap-0.5 rounded-md border border-input bg-card p-0.5",
        className,
      )}
    >
      {options.map(({ key, label, icon }) => {
        const selected = key === value;
        return (
          <button
            key={key}
            type="button"
            aria-pressed={selected}
            onClick={() => onChange(key)}
            className={cn(
              "flex h-6 items-center gap-1.5 rounded-xs px-2 text-xs whitespace-nowrap outline-none transition-colors",
              "focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-inset",
              selected
                ? "bg-accent font-medium text-foreground"
                : "text-muted-foreground hover:text-foreground",
            )}
          >
            {icon}
            {label}
          </button>
        );
      })}
    </div>
  );
}
