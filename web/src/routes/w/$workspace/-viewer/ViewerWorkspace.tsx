import { useQuery } from "@tanstack/react-query";
import { ExternalLink, LogOut } from "lucide-react";

import { WorkspaceSwitcher } from "@/components/shared/AppShell/WorkspaceSwitcher";
import { useSession } from "@/components/shared/AuthGate/session";
import { CopyButton } from "@/components/shared/CopyButton";
import { Panel } from "@/components/shared/Panel";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { StatusChip } from "@/components/shared/StatusChip";
import { Wordmark } from "@/components/shared/Wordmark";
import { Button } from "@/components/ui/button";
import type { Schemas } from "@/lib/api/client";
import { workloadKindLabel } from "@/lib/format";
import { invokeUrl, workloadQueryOptions, workloadsQueryOptions } from "@/lib/queries/deployments";
import { useWorkspace } from "@/lib/workspace-context";

export function ViewerWorkspace() {
  const { logout } = useSession();
  const { workspace } = useWorkspace();
  const workloads = useQuery(workloadsQueryOptions(workspace.name));
  const apps = new Map<string, Schemas["Workload"][]>();
  for (const workload of workloads.data ?? []) {
    apps.set(workload.app, [...(apps.get(workload.app) ?? []), workload]);
  }

  return (
    <div className="flex h-dvh flex-col bg-background text-foreground">
      <header className="flex h-14 shrink-0 items-center justify-between gap-3 border-b border-border px-3 md:px-4">
        <Wordmark />
        <span className="flex min-w-0 items-center gap-2">
          <WorkspaceSwitcher compact />
          <Button
            aria-label="Sign out"
            onClick={logout}
            size="icon"
            title="Sign out"
            type="button"
            variant="ghost"
          >
            <LogOut className="size-4" />
          </Button>
        </span>
      </header>
      <main className="min-h-0 flex-1 overflow-auto p-3 md:p-4">
        <div className="mx-auto flex w-full max-w-workspace flex-col gap-3">
          <h1 className="text-xl font-semibold">Apps shared with you</h1>
          {workloads.isPending ? (
            <div className="panel rounded-md">
              <RowsSkeleton rows={3} height="h-14" />
            </div>
          ) : workloads.error ? (
            <PanelError message={workloads.error.message} />
          ) : apps.size === 0 ? (
            <div className="panel rounded-md">
              <PanelEmpty
                message="No apps yet"
                detail={`A member of ${workspace.name} chooses the apps you can use. Ask them to share one with you.`}
                className="min-h-48"
              />
            </div>
          ) : (
            [...apps].map(([app, deployed]) => (
              <Panel
                key={app}
                title={<span className="font-mono">{app}</span>}
                contentClassName="p-0"
              >
                <ul className="divide-y divide-border">
                  {deployed.map((workload) => (
                    <WorkloadRow key={workload.id} workspace={workspace.name} workload={workload} />
                  ))}
                </ul>
              </Panel>
            ))
          )}
        </div>
      </main>
    </div>
  );
}

function WorkloadRow({
  workspace,
  workload,
}: {
  workspace: string;
  workload: Schemas["Workload"];
}) {
  const detail = useQuery(workloadQueryOptions(workspace, workload));
  const url = workload.url ?? (detail.data ? invokeUrl(workspace, detail.data) : undefined);
  const page = workload.url !== undefined || detail.data?.http !== undefined;

  return (
    <li className="flex items-center justify-between gap-3 px-3 py-2">
      <span className="min-w-0">
        <span className="flex items-center gap-2">
          <span className="truncate text-sm font-medium">{workload.name}</span>
          <span className="shrink-0 text-xs text-muted-foreground">
            {workloadKindLabel(workload.kind, workload.role)}
          </span>
          {workload.state === "active" ? null : <StatusChip status={workload.state} />}
        </span>
        {url ? (
          <span className="block truncate font-mono text-xs text-muted-foreground">{url}</span>
        ) : null}
      </span>
      {url ? (
        <span className="flex shrink-0 items-center gap-1">
          <CopyButton value={url} label={`Copy the address of ${workload.name}`} />
          {page ? (
            <Button asChild size="sm" variant="outline">
              <a href={url} rel="noreferrer" target="_blank">
                <ExternalLink className="size-3.5" />
                Open
              </a>
            </Button>
          ) : null}
        </span>
      ) : null}
    </li>
  );
}
