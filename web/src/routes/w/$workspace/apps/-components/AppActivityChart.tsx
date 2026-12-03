import type { TaskActivityBand } from "@/lib/format";
import { cn } from "@/lib/utils";

import {
  ActivitySparkline,
  taskActivityBandLabel,
  taskActivityBandStyle,
} from "./ActivitySparkline";
import type { AppRunActivity } from "./app-activity-buckets";

export function AppActivityChart({
  activity,
  label,
  className,
  chartClassName,
  showAxis = false,
}: {
  activity: AppRunActivity;
  label: string;
  className?: string;
  chartClassName?: string;
  showAxis?: boolean;
}) {
  return (
    <div className={cn("flex min-h-0 flex-col", className)}>
      <ActivitySparkline
        values={activity.tasks}
        bands={activity.bands}
        label={label}
        className={chartClassName}
      />
      {showAxis ? (
        <div
          className="mt-1 flex shrink-0 justify-between text-2xs text-muted-foreground"
          aria-hidden="true"
        >
          <span>24h ago</span>
          <span>Now</span>
        </div>
      ) : null}
    </div>
  );
}

export function AppActivityLegend({
  activity,
  className,
}: {
  activity: AppRunActivity;
  className?: string;
}) {
  const bands: TaskActivityBand[] = ["succeeded", "inFlight", "failed"];
  if (activity.totals.other > 0) bands.push("other");

  return (
    <span
      className={cn("flex items-center gap-3 text-2xs text-muted-foreground", className)}
      aria-hidden="true"
    >
      {bands.map((band) => (
        <span key={band} className="flex items-center gap-1.5">
          <span className={cn("size-1.5", taskActivityBandStyle[band])} />
          {taskActivityBandLabel[band]}
        </span>
      ))}
    </span>
  );
}
