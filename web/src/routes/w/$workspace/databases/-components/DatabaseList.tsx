import type { ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Database } from "lucide-react";

import { CliHint } from "@/components/shared/CliHint";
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
import { diskUsageLabel, engineLabel, statusReasonLabel } from "./database-labels";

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
    <div className="flex min-h-full flex-col gap-3">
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
        <section className="panel flex flex-1 flex-col items-center justify-center gap-3 rounded-md p-6">
          {unavailable ? (
            <PanelEmpty
              icon={Database}
              message="Databases are not available in this workspace"
              detail={unavailable.unavailable_message}
            />
          ) : (
            <>
              <PanelEmpty
                icon={Database}
                message="No databases"
                detail="A workload that lists a database gets its URL. Create a Postgres or Valkey database here or from the CLI."
              />
              <CliHint
                command="lazycloud database create shop --engine postgres"
                className="w-full max-w-md"
              />
            </>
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
  const { status, disk } = database;
  return (
    <article className="interactive-panel panel min-w-0 rounded-md">
      <Link
        to="/w/$workspace/databases/$databaseId"
        params={{ workspace, databaseId: database.id }}
        aria-label={database.name}
        className="flex h-full flex-col rounded-md p-4 outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
      >
        <header className="flex min-w-0 items-start justify-between gap-3">
          <div className="min-w-0">
            <h3 className="font-mono truncate text-base font-semibold text-foreground">
              {database.name}
            </h3>
            <p className="mt-1 truncate text-xs text-muted-foreground" title={status.message}>
              {engineLabel(database)}
              {status.reason ? `, ${statusReasonLabel(status.reason).toLowerCase()}` : null}
            </p>
          </div>
          <StatusChip status={status.phase} />
        </header>

        <dl className="mt-4 divide-y divide-border/60 border-t border-border/60 text-xs">
          <CardFact label="Size">
            <span className="font-mono">{database.size}</span>
            <span className="ml-2 text-muted-foreground">{formatCompute(database)}</span>
          </CardFact>
          <CardFact label="Disk">
            {disk ? diskUsageLabel(disk) : <span className="text-muted-foreground">None</span>}
          </CardFact>
          <CardFact label="High availability">
            {database.high_availability ? (
              "Standby in another availability zone"
            ) : (
              <span className="text-muted-foreground">Off</span>
            )}
          </CardFact>
        </dl>

        <p className="mt-auto pt-3 text-xs text-muted-foreground">
          Created <LiveRelativeTime value={database.created_at} />
        </p>
      </Link>
    </article>
  );
}

function CardFact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 items-baseline justify-between gap-3 py-2">
      <dt className="shrink-0 text-muted-foreground">{label}</dt>
      <dd className="min-w-0 truncate text-right text-foreground">{children}</dd>
    </div>
  );
}

function DatabaseCardsSkeleton() {
  return (
    <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3" aria-hidden="true">
      {Array.from({ length: 3 }, (_, index) => (
        <div key={index} className="panel rounded-md p-4">
          <Skeleton className="h-4 w-36" />
          <Skeleton className="mt-2 h-3 w-24" />
          <Skeleton className="mt-5 h-20 w-full" />
          <Skeleton className="mt-4 h-3 w-32" />
        </div>
      ))}
    </div>
  );
}
