import { RadioOption } from "@/components/shared/RadioOption";
import type { Schemas } from "@/lib/api/client";

import { replicaZoneLabel } from "@/lib/database-labels";

type Zone = Schemas["DatabaseReplicaZone"];

export function replicaZonesOffered(options: Schemas["DatabaseOptions"]): Zone[] {
  return options.replica_counts?.some((count) => count > 0) ? (options.replica_zones ?? []) : [];
}

export function DatabaseReplicaOptions({
  zones,
  value,
  onChange,
  none = false,
}: {
  zones: Zone[];
  value: Zone | null;
  onChange: (zone: Zone | null) => void;
  none?: boolean;
}) {
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <span className="text-xs font-medium text-muted-foreground">Replica</span>
      <div role="radiogroup" aria-label="Replica" className="grid gap-1.5 sm:grid-cols-3">
        {none ? (
          <RadioOption selected={value === null} onSelect={() => onChange(null)} title="None" />
        ) : null}
        {zones.map((zone) => (
          <RadioOption
            key={zone}
            selected={value === zone}
            onSelect={() => onChange(zone)}
            title={replicaZoneLabel(zone)}
          />
        ))}
      </div>
      <span className="text-xs text-muted-foreground">
        A standby takes over when the primary fails and serves reads. It is a second machine and
        disk, so the database costs about twice as much.
      </span>
    </div>
  );
}
