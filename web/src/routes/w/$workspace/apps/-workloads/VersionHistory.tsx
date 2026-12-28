import { useState } from "react";
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { Pause, Play, Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { InfiniteScrollBoundary } from "@/components/shared/InfiniteScrollBoundary";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { PanelError } from "@/components/shared/PanelError";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { StatusChip } from "@/components/shared/StatusChip";
import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { Button } from "@/components/ui/button";
import type { Schemas } from "@/lib/api/client";
import { invalidateAppLists } from "@/lib/queries/apps";
import {
  deleteWorkloadMutationOptions,
  selectVersionList,
  startWorkloadMutationOptions,
  stopWorkloadMutationOptions,
  versionsInfiniteQueryOptions,
  workloadRunning,
} from "@/lib/queries/deployments";

import { WORKLOAD_DELETION_EFFECT } from "../-components/workload-deletion";

export function VersionHistory({
  workspace,
  workload,
}: {
  workspace: string;
  workload: Schemas["Workload"];
}) {
  const versions = useInfiniteQuery(versionsInfiniteQueryOptions(workspace, workload));
  const list = selectVersionList(versions.data, versions.hasNextPage);
  if (versions.isPending) return <RowsSkeleton rows={3} height="h-12" />;
  if (versions.isError && !versions.isFetchNextPageError) {
    return <PanelError message={versions.error.message} />;
  }
  const newest = list.items[0]?.version;
  const onlyVersion = list.items.length === 1 && !list.nextCursor;

  return (
    <div className="@container min-w-0">
      <VersionListHeader />
      <div className="divide-y divide-border/70">
        {list.items.map((version) => (
          <VersionRow
            key={version.version}
            version={version}
            workload={workload}
            latest={version.version === newest}
            deletable={onlyVersion}
            workspace={workspace}
          />
        ))}
      </div>
      <InfiniteScrollBoundary
        nextCursor={list.nextCursor}
        query={versions}
        resourceLabel="versions"
      />
    </div>
  );
}

const VERSION_COLUMNS = "@2xl:grid @2xl:grid-cols-[6rem_6rem_minmax(0,1fr)_auto] @2xl:items-center";

function VersionListHeader() {
  return (
    <div
      className={`hidden min-h-9 shrink-0 gap-3 border-b border-border/80 px-3 text-2xs font-medium text-muted-foreground ${VERSION_COLUMNS}`}
      aria-hidden="true"
    >
      <span>Version</span>
      <span>State</span>
      <span>Deployed</span>
      <span />
    </div>
  );
}

function VersionRow({
  version,
  workload,
  latest,
  deletable,
  workspace,
}: {
  version: Schemas["Version"];
  workload: Schemas["Workload"];
  latest: boolean;
  deletable: boolean;
  workspace: string;
}) {
  const [deleting, setDeleting] = useState(false);
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const refresh = () => invalidateAppLists(queryClient, workspace);
  const start = useMutation({
    ...startWorkloadMutationOptions(workspace, workload, version.version),
    onSuccess: refresh,
  });
  const stop = useMutation({
    ...stopWorkloadMutationOptions(workspace, workload),
    onSuccess: refresh,
  });
  const remove = useMutation({
    ...deleteWorkloadMutationOptions(workspace, workload),
    onSuccess: async () => {
      await navigate({
        to: "/w/$workspace/apps/$app",
        params: { workspace, app: workload.app },
      });
      await refresh();
    },
  });
  const running = version.active && workloadRunning(workload);
  const canDelete = deletable && workload.state !== "deleted";
  const pending = start.isPending || stop.isPending || remove.isPending;
  const error = start.error ?? stop.error;

  return (
    <div
      className={`grid min-h-12 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-2 px-3 py-3 text-sm ${VERSION_COLUMNS}`}
    >
      <span className="flex min-w-0 items-center gap-2">
        <span className="font-mono font-medium">v{version.version}</span>
        {latest ? <span className="micro-label">Latest</span> : null}
      </span>
      <span className="flex min-w-0 justify-end @2xl:justify-start">
        <StatusChip status={running ? "active" : "stopped"} />
      </span>
      <span className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
        <span className="whitespace-nowrap">
          <LiveRelativeTime value={version.created_at} />
        </span>
        <Link
          to="/w/$workspace/tasks"
          params={{ workspace }}
          search={{ app: workload.app, workload: workload.name, version: version.version }}
          className="interactive-link text-brand"
        >
          Tasks
        </Link>
      </span>
      <span className="flex min-w-0 flex-wrap items-center justify-end gap-1">
        {running ? (
          <Button
            pending={stop.isPending}
            icon={<Pause />}
            type="button"
            variant="ghost"
            size="icon"
            aria-label="Stop workload"
            title="Stop workload"
            disabled={pending}
            onClick={() => stop.mutate()}
          />
        ) : (
          <Button
            pending={start.isPending}
            icon={<Play />}
            type="button"
            variant="ghost"
            size="icon"
            aria-label={`Start v${version.version}`}
            title={`Start v${version.version}`}
            disabled={pending}
            onClick={() => start.mutate()}
          />
        )}
        {canDelete ? (
          <>
            <Button
              icon={<Trash2 />}
              type="button"
              variant="ghost"
              size="icon"
              className="text-muted-foreground hover:bg-destructive/10 hover:text-destructive"
              aria-label="Delete workload"
              title="Delete workload"
              disabled={pending}
              onClick={() => setDeleting(true)}
            />
            <ConfirmDialog
              open={deleting}
              onCancel={() => setDeleting(false)}
              title={`Delete ${workload.name}?`}
              description={WORKLOAD_DELETION_EFFECT}
              confirmLabel="Delete workload"
              icon={<Trash2 />}
              pending={remove.isPending}
              error={remove.error}
              onConfirm={() => remove.mutate()}
            />
          </>
        ) : null}
      </span>
      <ActionError error={error} className="col-span-full @2xl:text-right" />
    </div>
  );
}
