import { LiveRelativeTime } from "@/components/shared/LiveTime";

export function TimeCell({ label, value }: { label: string; value: string | undefined }) {
  return (
    <div className="min-w-0 text-xs text-muted-foreground lg:col-span-2">
      <div className="micro-label mb-1 lg:hidden">{label}</div>
      {value ? <LiveRelativeTime value={value} /> : "Never"}
    </div>
  );
}
