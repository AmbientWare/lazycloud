import { Skeleton } from "@/components/ui/skeleton";
import { cn } from "@/lib/utils";

export function RowsSkeleton({
  rows,
  height,
  className,
}: {
  rows: number;
  height: string;
  className?: string;
}) {
  return (
    <div className={cn("space-y-2 p-4", className)} aria-hidden="true">
      {Array.from({ length: rows }, (_, index) => (
        <Skeleton key={index} className={cn("w-full", height)} />
      ))}
    </div>
  );
}

export function TitledRowsSkeleton({ rows }: { rows: number }) {
  return (
    <div aria-hidden="true" className="divide-y divide-border/60">
      {Array.from({ length: rows }, (_, index) => (
        <div key={index} className="space-y-2 px-3 py-3">
          <Skeleton className="h-4 w-32" />
          <Skeleton className="h-3 w-20" />
        </div>
      ))}
    </div>
  );
}
