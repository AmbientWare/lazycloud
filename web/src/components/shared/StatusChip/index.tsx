import { Badge } from "@/components/ui/badge";

import { statusTone } from "./tone";

export function StatusChip({ status, live = false }: { status: string; live?: boolean }) {
  return (
    <Badge tone={statusTone(status)} className="gap-1.5">
      {live ? (
        <span className="pulse-live size-1.5 rounded-full bg-current" aria-hidden="true" />
      ) : null}
      {status || "None"}
    </Badge>
  );
}
