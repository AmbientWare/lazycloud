import { useContext, type ReactNode } from "react";
import { Link, linkOptions } from "@tanstack/react-router";
import { Handle, Position, type NodeProps, type NodeTypes } from "@xyflow/react";
import { ArrowUpRight, Box, Boxes, LayoutGrid } from "lucide-react";

import { statusTextClass } from "@/components/shared/StatusChip/tone";
import { StubKindIcon } from "@/components/shared/StubKindIcon";
import type { Schemas } from "@/lib/api/client";
import { countLabel, humanize, shortId, workloadKindLabel } from "@/lib/format";
import { cn } from "@/lib/utils";
import { workloadRouteParams } from "@/lib/workload-route";

import { MapFocusContext } from "./focus";
import {
  STACK_HANDLE,
  STACK_SPINE,
  type AppNode,
  type ContainerNode,
  type GroupNode,
  type IdleNode,
  type WorkloadNode,
  type WorkspaceNode,
} from "./graph";

const card =
  "map-node view-enter interactive-panel panel flex items-stretch text-left outline-none focus-visible:ring-2 focus-visible:ring-ring";

const framedCard = "map-node view-enter interactive-panel panel relative flex items-stretch";

const cardFace =
  "flex min-w-0 flex-1 items-stretch pr-6 text-left outline-none focus-visible:ring-2 focus-visible:ring-ring";

const openLink =
  "absolute top-1 right-1 flex size-6 items-center justify-center text-muted-foreground outline-none transition-colors duration-150 hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring";

const SQUARES_IN_WORKLOAD = 8;

function WorkspaceMapNode({ id, data }: NodeProps<WorkspaceNode>) {
  const frame = useContext(MapFocusContext);
  return (
    <>
      <button
        type="button"
        onClick={() => frame(id)}
        aria-current="true"
        className={cn(card, "border-brand")}
      >
        <Kind label="Workspace">
          <Boxes className="size-4" aria-hidden="true" />
        </Kind>
        <Body title={data.name} strong detail={countLabel(data.apps, "app")} />
        <Running count={data.running} />
      </button>
      <Out />
    </>
  );
}

function AppMapNode({ id, data }: NodeProps<AppNode>) {
  return (
    <>
      <In />
      <div className={framedCard}>
        <Face nodeId={id}>
          <Kind label="App">
            <LayoutGrid className="size-4" aria-hidden="true" />
          </Kind>
          <Body
            title={data.name}
            detail={data.paused ? "Paused" : countLabel(data.workloads, "workload")}
          />
          <Running count={data.running} />
        </Face>
        <Link
          to="/w/$workspace/apps/$app"
          params={{ workspace: data.workspace, app: data.name }}
          draggable={false}
          aria-label={`Open ${data.name}`}
          title="Open app"
          className={openLink}
        >
          <ArrowUpRight className="size-3.5" aria-hidden="true" />
        </Link>
      </div>
      <Stack />
    </>
  );
}

function WorkloadMapNode({ id, data }: NodeProps<WorkloadNode>) {
  const { workload, containers } = data;
  const shown = containers.slice(0, SQUARES_IN_WORKLOAD);
  return (
    <>
      <In position={Position.Left} />
      <div className={framedCard}>
        <Face nodeId={id}>
          <Kind label={workloadKindLabel(workload.kind, workload.role)}>
            <StubKindIcon kind={workload.kind} className="size-4" />
          </Kind>
          <Body
            title={workload.name}
            mono
            detail={
              containers.length === 0 ? (
                countLabel(workload.running_containers, "container")
              ) : (
                <span className="flex items-center gap-1">
                  {shown.map((container) => (
                    <Square key={container.id} container={container} />
                  ))}
                  {containers.length > shown.length ? (
                    <span className="ml-0.5">+{containers.length - shown.length}</span>
                  ) : null}
                </span>
              )
            }
          />
          <Running count={workload.running_containers} />
        </Face>
        <Link
          to="/w/$workspace/apps/$app/workloads/$kind/$name"
          params={workloadRouteParams(data.workspace, workload)}
          draggable={false}
          aria-label={`Open ${workload.name}`}
          title="Open workload"
          className={openLink}
        >
          <ArrowUpRight className="size-3.5" aria-hidden="true" />
        </Link>
      </div>
      <Stack />
    </>
  );
}

function ContainerMapNode({ data }: NodeProps<ContainerNode>) {
  const { container, workload } = data;
  const content = (
    <>
      <span className="flex w-9 shrink-0 items-center justify-center border-r border-border">
        <Box className={cn("size-3.5", statusTextClass(container.state))} aria-hidden="true" />
      </span>
      <Body
        title={shortId(container.id)}
        mono
        detail={
          container.running_tasks > 0
            ? `${humanize(container.state)}, ${countLabel(container.running_tasks, "task")}`
            : humanize(container.state)
        }
      />
      {container.host ? (
        <span className="max-w-20 shrink-0 self-center truncate pr-3 font-mono text-2xs text-muted-foreground">
          {container.host}
        </span>
      ) : null}
    </>
  );
  const params = workloadRouteParams(data.workspace, workload);
  const link =
    workload.kind === "sandbox"
      ? linkOptions({
          to: "/w/$workspace/sandboxes/$containerId",
          params: { workspace: data.workspace, containerId: container.id },
        })
      : workload.kind === "pod"
        ? linkOptions({
            to: "/w/$workspace/apps/$app/workloads/$kind/$name/instances/$containerId",
            params: { ...params, containerId: container.id },
          })
        : linkOptions({ to: "/w/$workspace/apps/$app/workloads/$kind/$name", params });
  return (
    <>
      <In position={Position.Left} />
      <Link {...link} draggable={false} data-state={container.state} className={card}>
        {content}
      </Link>
    </>
  );
}

function GroupMapNode({ data }: NodeProps<GroupNode>) {
  const states = new Map<string, number>();
  for (const container of data.containers) {
    states.set(container.state, (states.get(container.state) ?? 0) + 1);
  }
  return (
    <>
      <In position={Position.Left} />
      <Link
        to="/w/$workspace/apps/$app/workloads/$kind/$name"
        params={workloadRouteParams(data.workspace, data.workload)}
        draggable={false}
        className={cn(card, "items-center justify-between gap-3 px-3 text-xs")}
      >
        <span className="shrink-0 text-muted-foreground">
          {countLabel(data.containers.length, "more container")}
        </span>
        <span className="truncate text-2xs text-muted-foreground">
          {[...states].map(([state, count]) => `${count.toLocaleString()} ${state}`).join(", ")}
        </span>
      </Link>
    </>
  );
}

function IdleMapNode({ data }: NodeProps<IdleNode>) {
  return (
    <>
      <In position={Position.Left} />
      <Link
        to="/w/$workspace/apps/$app"
        params={{ workspace: data.workspace, app: data.app }}
        draggable={false}
        className={cn(card, "items-center px-3 text-xs text-muted-foreground")}
      >
        {countLabel(data.count, "idle workload")}
      </Link>
    </>
  );
}

function Face({ nodeId, children }: { nodeId: string; children: ReactNode }) {
  const frame = useContext(MapFocusContext);
  return (
    <button type="button" onClick={() => frame(nodeId)} className={cardFace}>
      {children}
    </button>
  );
}

function Kind({ label, children }: { label: string; children: ReactNode }) {
  return (
    <span className="flex w-16 shrink-0 flex-col items-center justify-center gap-1 border-r border-border bg-muted text-muted-foreground">
      {children}
      <span className="text-2xs leading-none">{label}</span>
    </span>
  );
}

function Body({
  title,
  detail,
  strong = false,
  mono = false,
}: {
  title: string;
  detail: ReactNode;
  strong?: boolean;
  mono?: boolean;
}) {
  return (
    <span className="flex min-w-0 flex-1 flex-col justify-center gap-0.5 px-3">
      <span
        className={cn(
          "truncate text-sm text-foreground",
          strong ? "font-semibold" : "font-medium",
          mono && "font-mono text-xs",
        )}
      >
        {title}
      </span>
      <span className="truncate text-2xs text-muted-foreground">{detail}</span>
    </span>
  );
}

function Square({ container }: { container: Schemas["Container"] }) {
  return (
    <span
      title={`${shortId(container.id)} ${container.state}`}
      className={cn(
        "size-2 shrink-0 bg-current transition-colors duration-150",
        statusTextClass(container.state),
      )}
    />
  );
}

function Running({ count }: { count: number }) {
  if (count === 0) return null;
  const label = countLabel(count, "running container");
  return (
    <span
      title={label}
      aria-label={label}
      className="flex shrink-0 items-center gap-1.5 self-center pr-3 font-mono text-xs text-positive"
    >
      <span className="size-1.5 rounded-full bg-current" aria-hidden="true" />
      {count.toLocaleString()}
    </span>
  );
}

function In({ position = Position.Top }: { position?: Position }) {
  return <Handle type="target" position={position} isConnectable={false} />;
}

function Stack() {
  return (
    <Handle
      id={STACK_HANDLE}
      type="source"
      position={Position.Bottom}
      isConnectable={false}
      style={{ left: STACK_SPINE }}
    />
  );
}

function Out() {
  return <Handle type="source" position={Position.Bottom} isConnectable={false} />;
}

export const mapNodeTypes = {
  workspace: WorkspaceMapNode,
  app: AppMapNode,
  workload: WorkloadMapNode,
  container: ContainerMapNode,
  containers: GroupMapNode,
  idle: IdleMapNode,
} satisfies NodeTypes;
