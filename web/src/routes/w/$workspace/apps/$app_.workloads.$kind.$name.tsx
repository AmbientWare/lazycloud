import { useState } from "react";
import { createFileRoute, Link, Outlet, useParams } from "@tanstack/react-router";
import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { ArrowLeft } from "lucide-react";

import { PanelErrorBoundary, RouteErrorFallback } from "@/components/shared/ErrorBoundary";
import { LinearTab, LinearTabsList } from "@/components/shared/LinearSelect";
import { PanelError } from "@/components/shared/PanelError";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { StubKindIcon } from "@/components/shared/StubKindIcon";
import { WorkspacePage } from "@/components/shared/WorkspacePage";
import { PageFacts } from "@/components/shared/WorkspacePage/PageFacts";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import { notFound, type Schemas } from "@/lib/api/client";
import { countLabel, workloadKindLabel } from "@/lib/format";
import { containersQueryOptions, selectContainerList } from "@/lib/queries/containers";
import { isWorkloadKind, workloadQueryOptions, workloadRunning } from "@/lib/queries/deployments";
import type { WorkloadRef } from "@/lib/queries/workspace-keys";
import { cn } from "@/lib/utils";
import { useWorkspace } from "@/lib/workspace-context";

import { CallMethods } from "./-workloads/CallMethods";
import { DevboxActions, DevboxConnect, DevboxWorkspace } from "./-workloads/DevboxDetail";
import { metricSearch } from "./-workloads/metric-search";
import { Playground } from "./-workloads/Playground";
import { PodActions } from "./-workloads/PodActions";
import { PLAYGROUND_KINDS } from "./-workloads/playground-form";
import { PodInstances, type PodInstanceStatusFilter } from "./-workloads/PodInstances";
import { VersionHistory } from "./-workloads/VersionHistory";
import { WorkloadConfiguration } from "./-workloads/WorkloadConfiguration";
import { WorkloadOperation } from "./-workloads/WorkloadOperation";
import { WorkloadRuns } from "./-workloads/WorkloadRuns";

export const Route = createFileRoute("/w/$workspace/apps/$app_/workloads/$kind/$name")({
  validateSearch: metricSearch,
  component: WorkloadDetailRoute,
  errorComponent: RouteErrorFallback,
});

const CALLABLE_KINDS = new Set<Schemas["WorkloadKind"]>(["function", "endpoint", "web"]);

function WorkloadDetailRoute() {
  const { app, kind, name } = Route.useParams();
  if (!isWorkloadKind(kind)) return <WorkloadNotFound name={name} />;
  return <WorkloadDetail address={{ app, kind, name }} />;
}

/** A task or container the pane is narrowed to, by the child route that shows it. */
function useNarrowed(): boolean {
  const { taskId, containerId } = useParams({ strict: false });
  return Boolean(taskId ?? containerId);
}

/** What the workload is doing, or the task or container a child route narrows it to. */
function Pane() {
  return (
    <section
      aria-label="Activity"
      className="flex min-w-0 flex-col gap-3 xl:h-full xl:min-h-0 xl:overflow-y-auto"
    >
      <Outlet />
    </section>
  );
}

function WorkloadNotFound({ name }: { name: string }) {
  return (
    <PanelEmpty message={`No deployed workload named ${name} in this app`} className="h-full" />
  );
}

function WorkloadDetail({ address }: { address: WorkloadRef }) {
  const { app, name } = address;
  const { workspace } = useWorkspace();
  const narrowed = useNarrowed();
  const [podInstanceStatus, setPodInstanceStatus] = useState<PodInstanceStatusFilter>("active");
  const query = useQuery(workloadQueryOptions(workspace.name, address));
  const loaded = query.data?.workload;
  const containers = useInfiniteQuery(
    containersQueryOptions(
      workspace.name,
      { ...address, id: loaded?.id ?? "" },
      {
        live: podInstanceStatus === "active",
        enabled: loaded?.kind === "pod" && loaded.role !== "devbox",
      },
    ),
  );

  if (query.isPending) return <WorkloadSkeleton />;
  if (notFound(query.error)) {
    // Tasks outlive their workload, so a link to one still shows it.
    return narrowed ? (
      <WorkspacePage
        title={<span className="font-mono">{name}</span>}
        description="No longer deployed"
        contentClassName="overflow-y-auto"
      >
        <Pane />
      </WorkspacePage>
    ) : (
      <WorkloadNotFound name={name} />
    );
  }
  if (query.isError) return <PanelError message={query.error.message} />;

  const detail = query.data;
  const { workload, release } = detail;
  const isPublic = release.spec.authorized === false;
  const isPod = workload.kind === "pod";
  const kindFact = (
    <span key="kind" className="flex items-center gap-1.5">
      <StubKindIcon kind={workload.kind} className="size-3.5" />
      {kindLabel(detail)}
    </span>
  );
  const backLink = (
    <Link
      to="/w/$workspace/apps/$app"
      params={{ workspace: workspace.name, app }}
      className="flex h-8 min-w-0 items-center gap-1.5 rounded-md border border-input bg-card px-2.5 text-xs text-muted-foreground outline-none transition-colors hover:border-brand/40 hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring"
    >
      <ArrowLeft className="size-3.5 shrink-0" aria-hidden="true" />
      {workload.app}
    </Link>
  );

  if (workload.role === "devbox") {
    return (
      <WorkspacePage
        title={<span className="font-mono">{workload.name}</span>}
        description={
          <PageFacts
            items={[
              kindFact,
              <span key="version" className="font-mono">
                v{workload.version}
              </span>,
              isPublic ? "Public" : "Token required",
            ]}
          />
        }
        actions={
          <>
            <DevboxActions workspace={workspace.name} workload={workload} />
            {backLink}
          </>
        }
        headerDetails={
          <PanelErrorBoundary title="Devbox status could not be displayed">
            <DevboxConnect workspace={workspace.name} workload={workload} />
          </PanelErrorBoundary>
        }
        contentClassName="flex flex-col gap-3 overflow-y-auto xl:grid xl:grid-cols-[minmax(0,3fr)_minmax(22rem,2fr)] xl:overflow-hidden"
      >
        <DevboxWorkspace workspace={workspace.name} workload={workload} spec={release.spec} />
      </WorkspacePage>
    );
  }

  const showsInvoke = workloadRunning(workload) && PLAYGROUND_KINDS.has(workload.kind);
  // A realtime app answers WebSocket messages only, so no request or typed package calls it.
  const showsCall = CALLABLE_KINDS.has(workload.kind) && release.spec.http?.kind !== "realtime";
  const containerList = selectContainerList(containers.data, containers.hasNextPage);

  return (
    <WorkspacePage
      title={<span className="font-mono">{workload.name}</span>}
      description={
        <PageFacts
          items={[
            kindFact,
            <span key="version" className="font-mono">
              v{workload.version}
            </span>,
            isPublic ? "Public" : "Token required",
            countLabel(workload.running_containers, "running", "running"),
          ]}
        />
      }
      actions={
        isPod ? (
          <>
            <PodActions workspace={workspace.name} workload={workload} />
            {backLink}
          </>
        ) : (
          backLink
        )
      }
      headerDetails={<WorkloadOperation workspace={workspace.name} detail={detail} />}
      contentClassName="flex flex-col gap-3 overflow-y-auto xl:grid xl:grid-cols-[minmax(20rem,2fr)_minmax(0,3fr)] xl:overflow-hidden"
    >
      <div className={cn("flex flex-col gap-3 xl:min-h-0", narrowed && "max-xl:hidden")}>
        <Tabs
          key={JSON.stringify([app, workload.kind, workload.name])}
          defaultValue={defaultInspectorTab(detail, showsInvoke)}
          className="panel flex shrink-0 flex-col overflow-hidden rounded-md xl:min-h-0 xl:flex-1"
        >
          <LinearTabsList
            ariaLabel="Workload inspector views"
            className="min-h-11 shrink-0 bg-card px-2"
          >
            {showsInvoke ? <LinearTab value="invoke">Invoke</LinearTab> : null}
            {isPod ? <LinearTab value="containers">Containers</LinearTab> : null}
            <LinearTab value="versions">Versions</LinearTab>
            <LinearTab value="configuration">Configuration</LinearTab>
            {showsCall ? <LinearTab value="call">Call</LinearTab> : null}
          </LinearTabsList>

          {showsInvoke ? (
            <TabsContent value="invoke" className="m-0 min-h-0 flex-1 overflow-hidden">
              <PanelErrorBoundary title="Invoke could not be displayed">
                <Playground workspace={workspace.name} detail={detail} />
              </PanelErrorBoundary>
            </TabsContent>
          ) : null}

          {isPod ? (
            <TabsContent value="containers" className="m-0 min-h-0 flex-1 overflow-hidden">
              <PodInstances
                workspace={workspace.name}
                workload={workload}
                statusFilter={podInstanceStatus}
                onStatusFilterChange={setPodInstanceStatus}
                containers={containerList.items}
                loading={containers.isPending}
                error={containers.isFetchNextPageError ? null : containers.error}
                nextCursor={containerList.nextCursor}
                query={containers}
              />
            </TabsContent>
          ) : null}

          <TabsContent
            value="versions"
            className="m-0 min-h-0 flex-1 overflow-auto max-xl:flex-none"
          >
            <VersionHistory workspace={workspace.name} workload={workload} />
          </TabsContent>

          <TabsContent
            value="configuration"
            className="m-0 min-h-0 flex-1 overflow-auto max-xl:flex-none"
          >
            <WorkloadConfiguration spec={release.spec} />
          </TabsContent>
          {showsCall ? (
            <TabsContent value="call" className="m-0 min-h-0 flex-1 overflow-auto max-xl:flex-none">
              <PanelErrorBoundary title="Call methods could not be displayed">
                <CallMethods workspace={workspace.name} detail={detail} />
              </PanelErrorBoundary>
            </TabsContent>
          ) : null}
        </Tabs>

        {!isPod ? (
          <WorkloadRuns
            workspace={workspace.name}
            workload={workload}
            className="max-xl:h-96 shrink-0 xl:min-h-0 xl:flex-1"
          />
        ) : null}
      </div>

      <Pane />
    </WorkspacePage>
  );
}

function WorkloadSkeleton() {
  return (
    <WorkspacePage
      pending
      title={<Skeleton className="h-7 w-64" />}
      headerDetails={<Skeleton className="h-12 w-full" />}
      contentClassName="grid gap-3 overflow-y-auto xl:grid-cols-[minmax(20rem,2fr)_minmax(0,3fr)] xl:overflow-hidden"
    >
      <Skeleton className="h-[30rem] w-full lg:h-auto lg:min-h-0 lg:flex-1" aria-hidden="true" />
      <Skeleton className="h-[30rem] w-full lg:h-auto lg:min-h-0" aria-hidden="true" />
    </WorkspacePage>
  );
}

function defaultInspectorTab(
  { workload, release }: Schemas["WorkloadDetail"],
  showsInvoke: boolean,
): string {
  if (workload.kind === "pod") return "containers";
  if (showsInvoke && !release.spec.cron) return "invoke";
  return "versions";
}

function kindLabel({ workload, release }: Schemas["WorkloadDetail"]): string {
  if (release.spec.cron) return "Schedule";
  return workloadKindLabel(workload.kind, workload.role);
}
