import type { Schemas } from "@/lib/api/client";
import { cn } from "@/lib/utils";

const CAUSES: Record<Exclude<Schemas["StopReason"], "exited">, string | null> = {
  stopped: null,
  load_error: "Its code failed to load",
  start_failed: "It failed to start",
  crashed: "Its process exited unexpectedly",
  out_of_memory: "It ran out of memory",
  host_lost: "Its machine was lost",
};

function stopCause(reason: string | undefined, exitCode: number | undefined): string | null {
  if (reason === "exited") {
    return exitCode === undefined ? "Exited" : `Exited with code ${exitCode}`;
  }
  return reason && Object.hasOwn(CAUSES, reason) ? CAUSES[reason as keyof typeof CAUSES] : null;
}

export function StopCause({
  reason,
  message,
  exitCode,
  className,
}: {
  reason: string | undefined;
  message?: string;
  exitCode?: number;
  className?: string;
}) {
  const cause = stopCause(reason, exitCode);
  if (!cause) return null;
  return (
    <p className={cn("text-sm text-muted-foreground", className)}>
      <span className="micro-label mr-2">Stopped because</span>
      {message ? `${cause}: ${message}` : cause}
    </p>
  );
}
