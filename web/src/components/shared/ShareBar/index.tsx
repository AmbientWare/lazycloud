import { cn } from "@/lib/utils";

const MINIMUM_FILL_PERCENT = 3;

type ShareBarTone = "brand" | "capacity";

export function ShareBar({
  share,
  label,
  tone = "brand",
  color,
  className,
}: {
  share: number;
  label?: string;
  tone?: ShareBarTone;
  color?: string;
  className?: string;
}) {
  const bounded = Number.isFinite(share) ? Math.min(Math.max(share, 0), 1) : 0;
  const width = bounded === 0 ? 0 : Math.max(bounded * 100, MINIMUM_FILL_PERCENT);

  return (
    <span
      role={label ? "img" : undefined}
      aria-label={label}
      aria-hidden={label ? undefined : true}
      className={cn("block h-1.5 overflow-hidden rounded-md bg-border", className)}
    >
      <span
        className={cn(
          "block h-full rounded-md",
          color ? undefined : tone === "capacity" ? capacityFill(bounded) : "bg-brand",
        )}
        style={{ width: `${width}%`, background: color }}
      />
    </span>
  );
}

function capacityFill(share: number): string {
  if (share >= 1) return "bg-destructive";
  if (share >= 0.8) return "bg-warning";
  return "bg-foreground/45";
}
