import { useState, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { createFileRoute, Link } from "@tanstack/react-router";
import { ChevronRight, Play, Square, Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { LinearTab, LinearTabsList } from "@/components/shared/LinearSelect";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { Notice } from "@/components/shared/Notice";
import { Panel } from "@/components/shared/Panel";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { StatusChip } from "@/components/shared/StatusChip";
import { LogViewer } from "@/components/shared/LogViewer";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import type { Schemas } from "@/lib/api/client";
import { formatBytes, formatCompute } from "@/lib/format";
import {
  createDatabaseBackup,
  databaseBackupsQueryOptions,
  databaseOptionsQueryOptions,
  databaseQueryOptions,
  keepDatabase,
  startDatabase,
} from "@/lib/queries/databases";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";
import { useWorkspace } from "@/lib/workspace-context";

import { DatabaseBackupTable } from "./-components/DatabaseBackupTable";
import { DatabaseCredentials } from "./-components/DatabaseCredentials";
import {
  ConfigureDiskDialog,
  DeleteDatabaseDialog,
  HighAvailabilityOffDialog,
  HighAvailabilityOnDialog,
  PublicAddressDialog,
  ResizeDatabaseDialog,
  StopDatabaseDialog,
  UpgradeDatabaseDialog,
} from "./-components/DatabaseDialogs";
import {
  diskLabel,
  engineLabel,
  newerVersion,
  statusReasonLabel,
} from "./-components/database-labels";

type Database = Schemas["Database"];

export const Route = createFileRoute("/w/$workspace/databases/$databaseId")({
  component: DatabasePage,
  errorComponent: RouteErrorFallback,
});

function DatabasePage() {
  const { databaseId } = Route.useParams();
  const { workspace } = useWorkspace();
  const query = useQuery(databaseQueryOptions(workspace.name, databaseId));

  if (query.isPending) return <DatabaseSkeleton />;
  if (query.isError) return <PanelError message={query.error.message} layout="centered" />;

  const database = query.data;

  return (
    <WorkspacePage
      title={<span className="font-mono">{database.name}</span>}
      description={
        <nav aria-label="Location" className="flex flex-wrap items-center gap-1">
          <Link
            to="/w/$workspace/databases"
            params={{ workspace: workspace.name }}
            className="text-brand hover:underline"
          >
            Databases
          </Link>
          <ChevronRight className="size-3" aria-hidden="true" />
          <span>{engineLabel(database)}</span>
        </nav>
      }
      actions={
        <>
          <StatusChip status={database.status.phase} />
          <DatabaseActions workspace={workspace.name} database={database} />
        </>
      }
      contentClassName="overflow-y-auto"
    >
      <div className="flex min-h-full flex-col gap-3 lg:h-full lg:min-h-0">
        <StatusReason status={database.status} />
        {database.upgrade_failure ? (
          <Notice tone="warning" className="shrink-0">
            <span className="font-medium">The upgrade did not finish. </span>
            {database.upgrade_failure}
          </Notice>
        ) : null}
        <div className="grid shrink-0 gap-3 lg:grid-cols-[minmax(0,1.3fr)_minmax(20rem,0.7fr)]">
          <div className="relative h-80 min-w-0 lg:h-auto">
            <DatabaseCredentials
              workspace={workspace.name}
              database={database}
              className="h-full lg:absolute lg:inset-0"
            />
          </div>
          <div className="flex min-w-0 flex-col gap-3">
            <Panel title="Database" className="flex-1" contentClassName="px-4 py-3">
              <DatabaseFacts workspace={workspace.name} database={database} />
            </Panel>
            <DatabaseNodes database={database} />
          </div>
        </div>
        <DatabaseInspector key={database.id} workspace={workspace.name} database={database} />
      </div>
    </WorkspacePage>
  );
}

function StatusReason({ status }: { status: Schemas["DatabaseStatus"] }) {
  if (!status.reason && !status.message) return null;
  return (
    <Notice tone={status.phase === "failed" ? "danger" : "warning"} className="shrink-0">
      <p>
        {status.reason ? (
          <span className="font-medium">{statusReasonLabel(status.reason)}. </span>
        ) : null}
        {status.message}
      </p>
      {status.since || status.retry_at ? (
        <p className="mt-1 text-xs text-muted-foreground">
          {status.since ? (
            <>
              Since <LiveRelativeTime value={status.since} />.{" "}
            </>
          ) : null}
          {status.retry_at ? (
            <>
              Next try <LiveRelativeTime value={status.retry_at} upcoming />.
            </>
          ) : null}
        </p>
      ) : null}
    </Notice>
  );
}

function DatabaseActions({ workspace, database }: { workspace: string; database: Database }) {
  const queryClient = useQueryClient();
  const navigate = Route.useNavigate();
  const [confirming, setConfirming] = useState<"stop" | "delete" | null>(null);
  const start = useMutation({
    mutationFn: () => startDatabase(workspace, database.id),
    onSuccess: (started) => keepDatabase(queryClient, workspace, started),
  });
  const { phase } = database.status;
  const close = () => setConfirming(null);

  return (
    <div className="flex max-w-full flex-wrap justify-end gap-2">
      {phase === "stopped" ? (
        <Button
          type="button"
          variant="outline"
          size="sm"
          pending={start.isPending}
          icon={<Play />}
          onClick={() => start.mutate()}
        >
          Start
        </Button>
      ) : (
        <Button
          type="button"
          variant="outline"
          size="sm"
          pending={phase === "stopping"}
          icon={<Square className="fill-current" />}
          onClick={() => {
            start.reset();
            setConfirming("stop");
          }}
        >
          {phase === "stopping" ? "Stopping" : "Stop"}
        </Button>
      )}
      <Button
        type="button"
        variant="outline"
        size="sm"
        icon={<Trash2 />}
        onClick={() => setConfirming("delete")}
      >
        Delete
      </Button>
      <ActionError error={start.error} className="basis-full text-right" />
      {confirming === "stop" ? (
        <StopDatabaseDialog workspace={workspace} database={database} onClose={close} />
      ) : null}
      {confirming === "delete" ? (
        <DeleteDatabaseDialog
          workspace={workspace}
          database={database}
          onClose={close}
          onDeleted={() => void navigate({ to: "/w/$workspace/databases", params: { workspace } })}
        />
      ) : null}
    </div>
  );
}

const NODE_ROLE_LABELS: Record<Schemas["DatabaseNodeRole"], string> = {
  primary: "Primary",
  standby: "Standby",
};

function DatabaseNodes({ database }: { database: Database }) {
  const nodes = database.nodes ?? [];
  if (nodes.length === 0 || (nodes.length < 2 && !database.high_availability)) return null;
  return (
    <Panel
      title="Nodes"
      action={<SyncState state={database.sync_state} />}
      className="shrink-0"
      contentClassName="px-4 py-1.5"
    >
      <ul className="divide-y divide-border/60">
        {nodes.map((node, index) => (
          <li
            key={`${node.role}-${index}`}
            className="grid min-h-11 grid-cols-[4rem_minmax(0,1fr)_auto] items-center gap-3 py-1.5 text-xs"
          >
            <span className="text-muted-foreground">{NODE_ROLE_LABELS[node.role]}</span>
            <span className="min-w-0">
              {node.availability_zone ? (
                <span className="font-mono block truncate">{node.availability_zone}</span>
              ) : (
                <span className="block text-muted-foreground">Not placed yet</span>
              )}
              <NodeReplication node={node} />
            </span>
            <StatusChip status={node.phase} />
          </li>
        ))}
      </ul>
    </Panel>
  );
}

function NodeReplication({ node }: { node: Schemas["DatabaseNode"] }) {
  if (node.streaming === undefined) return null;
  if (!node.streaming) return <span className="block text-warning">Not streaming</span>;
  return (
    <span className="block text-muted-foreground">
      Streaming
      {node.lag_bytes === undefined ? null : `, ${formatBytes(node.lag_bytes)} behind`}
    </span>
  );
}

function SyncState({ state }: { state: Schemas["DatabaseSyncState"] | undefined }) {
  if (state === undefined) return null;
  return state === "sync" ? (
    <Badge tone="success" title="Every commit waits for the standby, so a failover loses none.">
      In sync
    </Badge>
  ) : (
    <Badge
      tone="warning"
      title="The primary commits alone until the standby catches up. The standby does not take over until then."
    >
      Not in sync
    </Badge>
  );
}

function DatabaseFacts({ workspace, database }: { workspace: string; database: Database }) {
  const [editing, setEditing] = useState<
    "version" | "size" | "disk" | "high-availability" | "public" | null
  >(null);
  const options = useQuery(databaseOptionsQueryOptions(workspace)).data;
  const upgrade = options ? newerVersion(database, options.engines) : undefined;
  const { disk } = database;
  const close = () => setEditing(null);

  return (
    <dl className="divide-y divide-border/60">
      {upgrade === undefined ? null : (
        <FactRow
          label="Version"
          action={
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="w-28"
              disabled={database.status.reason === "upgrading"}
              onClick={() => setEditing("version")}
            >
              Upgrade
            </Button>
          }
        >
          {engineLabel(database)}
          <span className="ml-2 text-muted-foreground">{upgrade} is available</span>
        </FactRow>
      )}
      <FactRow
        label="Size"
        action={
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="w-28"
            disabled={!options}
            onClick={() => setEditing("size")}
          >
            Resize
          </Button>
        }
      >
        <span className="font-mono">{database.size}</span>
        <span className="ml-2 text-muted-foreground">{formatCompute(database)}</span>
      </FactRow>
      <FactRow
        label="Disk"
        action={
          disk ? (
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="w-28"
              disabled={!options}
              onClick={() => setEditing("disk")}
            >
              Configure
            </Button>
          ) : null
        }
      >
        {disk ? (
          diskLabel(disk)
        ) : (
          <span className="text-muted-foreground">None. A cache keeps its data in memory.</span>
        )}
      </FactRow>
      <FactRow
        label="High availability"
        action={
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="w-28"
            onClick={() => setEditing("high-availability")}
          >
            {database.high_availability ? "Turn off" : "Turn on"}
          </Button>
        }
      >
        {database.high_availability ? (
          "A standby in another availability zone"
        ) : (
          <span className="text-muted-foreground">Off</span>
        )}
      </FactRow>
      {database.public === undefined ? null : (
        <FactRow
          label="Public"
          action={
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="w-28"
              onClick={() => setEditing("public")}
            >
              {database.public ? "Make private" : "Make public"}
            </Button>
          }
        >
          {database.public ? "On the internet" : <span className="text-muted-foreground">Off</span>}
        </FactRow>
      )}
      <FactRow label="Created">
        <LiveRelativeTime value={database.created_at} />
      </FactRow>
      {editing === "version" && upgrade !== undefined ? (
        <UpgradeDatabaseDialog
          workspace={workspace}
          database={database}
          version={upgrade}
          onClose={close}
        />
      ) : null}
      {editing === "size" && options ? (
        <ResizeDatabaseDialog
          workspace={workspace}
          database={database}
          sizes={options.sizes}
          onClose={close}
        />
      ) : null}
      {editing === "disk" && disk && options ? (
        <ConfigureDiskDialog
          workspace={workspace}
          database={database}
          disk={disk}
          options={options.disk}
          onClose={close}
        />
      ) : null}
      {editing === "high-availability" && database.high_availability ? (
        <HighAvailabilityOffDialog workspace={workspace} database={database} onClose={close} />
      ) : null}
      {editing === "high-availability" && !database.high_availability ? (
        <HighAvailabilityOnDialog
          workspace={workspace}
          database={database}
          size={options?.sizes.find((size) => size.name === database.size)}
          onClose={close}
        />
      ) : null}
      {editing === "public" ? (
        <PublicAddressDialog workspace={workspace} database={database} onClose={close} />
      ) : null}
    </dl>
  );
}

function FactRow({
  label,
  action,
  children,
}: {
  label: string;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <div className="grid min-h-11 grid-cols-[4rem_minmax(0,1fr)_auto] items-center gap-3 py-1.5 text-xs">
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="min-w-0">{children}</dd>
      {action}
    </div>
  );
}

function DatabaseInspector({ workspace, database }: { workspace: string; database: Database }) {
  const queryClient = useQueryClient();
  const [view, setView] = useState("logs");
  const durable = database.disk !== undefined;
  const backups = useQuery({
    ...databaseBackupsQueryOptions(workspace, database.id),
    enabled: durable,
  });
  const backup = useMutation({
    mutationFn: () => createDatabaseBackup(workspace, database.id),
    onSuccess: () =>
      queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.databases.backups(workspace, database.id),
      }),
  });
  const taking = backup.isPending || Boolean(backups.data?.some((b) => b.state === "creating"));

  return (
    <Tabs
      value={view}
      onValueChange={setView}
      className="panel flex min-h-[32rem] flex-col overflow-hidden rounded-md lg:min-h-64 lg:flex-1"
    >
      <LinearTabsList
        ariaLabel="Database views"
        className="min-h-11 shrink-0 bg-card px-2"
        action={
          view === "backups" && durable ? (
            <Button
              type="button"
              size="sm"
              pending={taking}
              onClick={() => backup.mutate()}
              title={taking ? "A backup is being taken" : undefined}
            >
              Back up now
            </Button>
          ) : null
        }
      >
        <LinearTab value="logs">Logs</LinearTab>
        <LinearTab value="backups">Backups</LinearTab>
      </LinearTabsList>
      <TabsContent value="logs" className="m-0 min-h-0 flex-1 overflow-hidden">
        <LogViewer workspace={workspace} source={{ database: database.id }} className="h-full" />
      </TabsContent>
      <TabsContent value="backups" className="m-0 min-h-0 flex-1 overflow-auto">
        <ActionError error={backup.error} className="border-b border-border px-3 py-2" />
        {!durable ? (
          <PanelEmpty
            message="A cache has no backups"
            detail="Its data lives in memory and is gone after a restart."
            className="h-56"
          />
        ) : backups.isPending ? (
          <RowsSkeleton rows={2} height="h-9" />
        ) : backups.isError ? (
          <PanelError message={backups.error.message} />
        ) : backups.data.length === 0 ? (
          <PanelEmpty
            message="No backups yet"
            detail="One is taken every day and the latest is kept. Back up now takes one at once."
            className="h-56"
          />
        ) : (
          <DatabaseBackupTable workspace={workspace} backups={backups.data} />
        )}
      </TabsContent>
    </Tabs>
  );
}

function DatabaseSkeleton() {
  return (
    <WorkspacePage pending title={<Skeleton className="h-7 w-72" />}>
      <div
        className="grid h-full min-h-0 gap-3 lg:grid-rows-[10rem_minmax(0,1fr)]"
        aria-hidden="true"
      >
        <div className="grid gap-3 lg:grid-cols-[minmax(0,1.3fr)_minmax(20rem,0.7fr)]">
          <Skeleton className="h-full min-h-40 w-full" />
          <Skeleton className="h-full min-h-40 w-full" />
        </div>
        <Skeleton className="h-full min-h-[32rem] w-full lg:min-h-0" />
      </div>
    </WorkspacePage>
  );
}
