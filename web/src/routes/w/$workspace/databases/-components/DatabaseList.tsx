import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";

import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { Notice } from "@/components/shared/Notice";
import { Panel } from "@/components/shared/Panel";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { StatusChip } from "@/components/shared/StatusChip";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { formatCompute } from "@/lib/format";
import {
  databaseBackupsQueryOptions,
  databaseOptionsQueryOptions,
  databasesQueryOptions,
} from "@/lib/queries/databases";

import { DatabaseBackupTable } from "./DatabaseBackupTable";
import { diskLabel, engineLabel, statusReasonLabel } from "./database-labels";

export function DatabaseList({ workspace }: { workspace: string }) {
  const query = useQuery(databasesQueryOptions(workspace));
  const backups = useQuery(databaseBackupsQueryOptions(workspace, null));
  const options = useQuery(databaseOptionsQueryOptions(workspace));
  const unavailable = options.data?.available === false ? options.data : null;

  if (query.isPending) return <DatabaseCardsSkeleton />;
  if (query.isError) return <PanelError message={query.error.message} layout="framed" />;

  const live = new Set(query.data.map((database) => database.id));
  const kept = (backups.data ?? []).filter((b) => !live.has(b.database_id));

  return (
    <div className="flex flex-col gap-3">
      {unavailable && query.data.length > 0 ? (
        <Notice tone="warning">
          <p className="font-medium">New databases are not available in this workspace</p>
          <p className="mt-0.5 text-xs text-muted-foreground">{unavailable.unavailable_message}</p>
        </Notice>
      ) : null}
      {query.data.length > 0 ? (
        <section className="grid gap-3 md:grid-cols-2 xl:grid-cols-3" aria-label="Databases">
          {query.data.map((database) => (
            <DatabaseCard key={database.id} workspace={workspace} database={database} />
          ))}
        </section>
      ) : (
        <section className="panel rounded-md">
          {unavailable ? (
            <PanelEmpty
              message="Databases are not available in this workspace"
              detail={unavailable.unavailable_message}
              className="p-6"
            />
          ) : (
            <PanelEmpty
              message="No databases"
              detail="Create a Postgres or Valkey database for the workloads in this workspace."
              className="p-6"
            />
          )}
        </section>
      )}
      {kept.length > 0 ? (
        <Panel title="Backups of deleted databases">
          <DatabaseBackupTable workspace={workspace} backups={kept} showDatabase />
        </Panel>
      ) : null}
    </div>
  );
}

function DatabaseCard({
  workspace,
  database,
}: {
  workspace: string;
  database: Schemas["Database"];
}) {
  const { status, volume } = database;
  return (
    <article className="interactive-panel panel min-w-0 rounded-md">
      <Link
        to="/w/$workspace/databases/$databaseId"
        params={{ workspace, databaseId: database.id }}
        aria-label={database.name}
        className="flex h-full flex-col rounded-md p-4 outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
      >
        <header className="min-w-0">
          <div className="flex min-w-0 items-center gap-2">
            <h3 className="font-mono truncate text-base font-semibold text-foreground">
              {database.name}
            </h3>
            <StatusChip status={status.phase} />
          </div>
          <p className="mt-1.5 truncate text-xs text-muted-foreground" title={status.message}>
            {engineLabel(database)}
            {status.reason ? `, ${statusReasonLabel(status.reason).toLowerCase()}` : null}
          </p>
        </header>

        <div className="mt-6">
          <div className="micro-label">Size</div>
          <div className="mt-1 flex items-baseline gap-2">
            <span className="readout text-figure text-foreground">{database.size}</span>
            <span className="text-xs text-muted-foreground">{formatCompute(database)}</span>
          </div>
        </div>

        <dl className="mt-5 grid grid-cols-2 gap-x-4 text-xs">
          <div className="min-w-0">
            <dt className="micro-label">Disk</dt>
            <dd className="mt-1 truncate text-foreground">
              {volume ? diskLabel(volume) : <span className="text-muted-foreground">None</span>}
            </dd>
          </div>
          <div className="min-w-0">
            <dt className="micro-label">High availability</dt>
            <dd className="mt-1 truncate text-foreground">
              {database.high_availability ? (
                "Standby in another zone"
              ) : (
                <span className="text-muted-foreground">Off</span>
              )}
            </dd>
          </div>
        </dl>

        <p className="mt-5 text-xs text-muted-foreground">
          Created <LiveRelativeTime value={database.created_at} />
        </p>
      </Link>
    </article>
  );
}

function DatabaseCardsSkeleton() {
  return (
    <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3" aria-hidden="true">
      {Array.from({ length: 3 }, (_, index) => (
        <div key={index} className="panel rounded-md p-4">
          <Skeleton className="h-4 w-36" />
          <Skeleton className="mt-2 h-3 w-24" />
          <Skeleton className="mt-6 h-8 w-28" />
          <Skeleton className="mt-5 h-8 w-full" />
          <Skeleton className="mt-5 h-3 w-32" />
        </div>
      ))}
    </div>
  );
}
