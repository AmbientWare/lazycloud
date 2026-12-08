import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";

import { ContentTransition } from "@/components/shared/ContentTransition";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { TitledRowsSkeleton } from "@/components/shared/RowsSkeleton";
import { StatusChip } from "@/components/shared/StatusChip";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import type { Schemas } from "@/lib/api/client";
import { Notice } from "@/components/shared/Notice";
import {
  databaseBackupsQueryOptions,
  databaseOptionsQueryOptions,
  databasesQueryOptions,
} from "@/lib/queries/databases";

import { CreateDatabaseDialog } from "./CreateDatabaseDialog";
import { DatabaseBackupTable } from "./DatabaseBackupTable";
import { computeLabel, diskLabel, engineLabel, statusReasonLabel } from "./database-labels";

export function DatabasesTab({
  workspace,
  creating,
  onCreatingChange,
}: {
  workspace: string;
  creating: boolean;
  onCreatingChange: (open: boolean) => void;
}) {
  const query = useQuery(databasesQueryOptions(workspace));
  const backups = useQuery(databaseBackupsQueryOptions(workspace, null));
  const options = useQuery(databaseOptionsQueryOptions(workspace));
  const unavailable = options.data?.available === false ? options.data : null;
  const live = new Set(query.data?.map((database) => database.id));
  const kept = query.data ? (backups.data ?? []).filter((b) => !live.has(b.database_id)) : [];

  return (
    <ContentTransition pending={query.isPending} className="flex min-h-full flex-col">
      {query.isPending ? (
        <TitledRowsSkeleton />
      ) : query.isError ? (
        <PanelError message={query.error.message} />
      ) : (
        <>
          {unavailable && query.data.length > 0 ? (
            <Notice tone="warning" className="m-3">
              <p className="font-medium">New databases are not available in this workspace</p>
              <p className="mt-0.5 text-xs text-muted-foreground">
                {unavailable.unavailable_message}
              </p>
            </Notice>
          ) : null}
          {query.data.length > 0 ? null : unavailable ? (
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
          {query.data.length === 0 ? null : (
            <div className="overflow-x-auto">
              <Table className="min-w-[60rem] table-fixed text-xs">
                <TableHeader>
                  <TableRow>
                    <TableHead>Database</TableHead>
                    <TableHead className="w-28">Engine</TableHead>
                    <TableHead className="w-40">Size</TableHead>
                    <TableHead className="w-44">Disk</TableHead>
                    <TableHead className="w-48">Status</TableHead>
                    <TableHead className="w-32">Created</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {query.data.map((database) => (
                    <DatabaseRow key={database.id} workspace={workspace} database={database} />
                  ))}
                </TableBody>
              </Table>
            </div>
          )}
          {kept.length > 0 ? (
            <section className="border-t border-border">
              <h2 className="px-3 py-2 text-sm font-medium text-foreground">
                Backups of deleted databases
              </h2>
              <DatabaseBackupTable workspace={workspace} backups={kept} showDatabase />
            </section>
          ) : null}
        </>
      )}
      {creating ? (
        <CreateDatabaseDialog workspace={workspace} onClose={() => onCreatingChange(false)} />
      ) : null}
    </ContentTransition>
  );
}

function DatabaseRow({
  workspace,
  database,
}: {
  workspace: string;
  database: Schemas["Database"];
}) {
  const { status } = database;
  return (
    <TableRow>
      <TableCell>
        <Link
          to="/w/$workspace/storage/databases/$databaseId"
          params={{ workspace, databaseId: database.id }}
          className="font-mono block truncate text-sm font-medium text-foreground hover:underline"
        >
          {database.name}
        </Link>
      </TableCell>
      <TableCell>{engineLabel(database)}</TableCell>
      <TableCell>
        <span className="font-mono text-foreground">{database.size}</span>
        <span className="mt-0.5 block text-2xs text-muted-foreground">
          {computeLabel(database)}
        </span>
      </TableCell>
      <TableCell className={database.volume ? undefined : "text-muted-foreground"}>
        {database.volume ? diskLabel(database.volume) : "None, cache"}
      </TableCell>
      <TableCell title={status.message}>
        <StatusChip status={status.phase} />
        {status.reason ? (
          <span className="mt-0.5 block truncate text-2xs text-muted-foreground">
            {statusReasonLabel(status.reason)}
          </span>
        ) : null}
      </TableCell>
      <TableCell className="text-muted-foreground">
        <LiveRelativeTime value={database.created_at} />
      </TableCell>
    </TableRow>
  );
}
