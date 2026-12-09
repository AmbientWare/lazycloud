import { useContext, type ReactNode } from "react";
import { Link, linkOptions, type LinkProps } from "@tanstack/react-router";
import { Handle, Position, type NodeProps, type NodeTypes } from "@xyflow/react";
import {
  ArrowUpRight,
  Box,
  Boxes,
  Braces,
  Database,
  Disc,
  HardDrive,
  KeyRound,
  Layers,
  LayoutGrid,
  ListOrdered,
  type LucideIcon,
} from "lucide-react";

import { statusTextClass } from "@/components/shared/StatusChip/tone";
import { StubKindIcon } from "@/components/shared/StubKindIcon";
import type { Schemas } from "@/lib/api/client";
import { engineLabel } from "@/lib/database-labels";
import { countLabel, humanize, shortId, workloadKindLabel } from "@/lib/format";
import { cn } from "@/lib/utils";
import { workloadRouteParams } from "@/lib/workload-route";

import { MapFocusContext } from "./focus";
import {
  LINK_HANDLE,
  resourceUnused,
  STACK_HANDLE,
  STACK_SPINE,
  type AppNode,
  type ContainerNode,
  type DataNode,
  type GroupNode,
  type IdleNode,
  type KindNode,
  type MoreNode,
  type Resource,
  type ResourceKind,
  type ResourceNode,
  type WorkloadNode,
  type WorkspaceNode,
} from "./graph";

const shell = "map-node view-enter interactive-panel panel flex items-center gap-2 px-2.5";

const press = "text-left outline-none focus-visible:ring-2 focus-visible:ring-ring";

const card = `${shell} ${press}`;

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
        <Icon icon={Boxes} label="Workspace" />
        <Title text={data.name} strong />
        <Detail>{countLabel(data.apps, "app")}</Detail>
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
      <FramedCard
        nodeId={id}
        name={data.name}
        open={linkOptions({
          to: "/w/$workspace/apps/$app",
          params: { workspace: data.workspace, app: data.name },
        })}
      >
        <Icon icon={LayoutGrid} label="App" />
        <Title text={data.name} />
        {data.paused ? <Detail>Paused</Detail> : null}
        <Running count={data.running} />
      </FramedCard>
      <Stack />
      <LinkOut />
    </>
  );
}

function DataMapNode({ id, data }: NodeProps<DataNode>) {
  const frame = useContext(MapFocusContext);
  return (
    <>
      <In />
      <button type="button" onClick={() => frame(id)} className={card}>
        <Icon icon={Layers} label="Data" />
        <Title text="Data" />
        <Detail>{countLabel(data.resources, "resource")}</Detail>
      </button>
      <Stack />
      <LinkIn />
    </>
  );
}

function WorkloadMapNode({ id, data }: NodeProps<WorkloadNode>) {
  const { workload, containers } = data;
  const shown = containers.slice(0, SQUARES_IN_WORKLOAD);
  return (
    <>
      <In position={Position.Left} />
      <FramedCard
        nodeId={id}
        name={workload.name}
        open={linkOptions({
          to: "/w/$workspace/apps/$app/workloads/$kind/$name",
          params: workloadRouteParams(data.workspace, workload),
        })}
      >
        <span
          title={workloadKindLabel(workload.kind, workload.role)}
          className="flex shrink-0 text-muted-foreground"
        >
          <StubKindIcon kind={workload.kind} className="size-3.5" />
        </span>
        <Title text={workload.name} mono />
        {containers.length === 0 ? (
          <Detail>{countLabel(workload.running_containers, "container")}</Detail>
        ) : (
          <span className="flex shrink-0 items-center gap-1 text-2xs text-muted-foreground">
            {shown.map((container) => (
              <Square key={container.id} container={container} />
            ))}
            {containers.length > shown.length ? (
              <span className="ml-0.5">+{containers.length - shown.length}</span>
            ) : null}
          </span>
        )}
      </FramedCard>
      <Stack />
      <LinkOut />
    </>
  );
}

function ContainerMapNode({ data }: NodeProps<ContainerNode>) {
  const { container, workload } = data;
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
        <Box
          className={cn("size-3.5 shrink-0", statusTextClass(container.state))}
          aria-hidden="true"
        />
        <Title text={shortId(container.id)} mono />
        <Detail>
          {container.running_tasks > 0
            ? `${humanize(container.state)}, ${countLabel(container.running_tasks, "task")}`
            : humanize(container.state)}
        </Detail>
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
        className={cn(card, "justify-between text-xs")}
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
        className={cn(card, "text-xs text-muted-foreground")}
      >
        {countLabel(data.count, "idle workload")}
      </Link>
      <LinkOut />
    </>
  );
}

type StorageView = "volumes" | "disks" | "maps" | "queues";

const RESOURCE_KINDS: Record<
  ResourceKind,
  { icon: LucideIcon; label: string; plural: string; view?: StorageView }
> = {
  database: { icon: Database, label: "Database", plural: "Databases" },
  volume: { icon: HardDrive, label: "Volume", plural: "Volumes", view: "volumes" },
  disk: { icon: Disc, label: "Disk", plural: "Disks", view: "disks" },
  secret: { icon: KeyRound, label: "Secret", plural: "Secrets" },
  map: { icon: Braces, label: "Map", plural: "Maps", view: "maps" },
  queue: { icon: ListOrdered, label: "Queue", plural: "Queues", view: "queues" },
};

function KindMapNode({ id, data }: NodeProps<KindNode>) {
  const { icon, plural } = RESOURCE_KINDS[data.kind];
  return (
    <>
      <In position={Position.Left} />
      <FramedCard nodeId={id} name={plural} open={kindPage(data.workspace, data.kind)}>
        <Icon icon={icon} label={plural} />
        <Title text={plural} />
        <Linked count={data.linked} />
        <Detail>{data.count.toLocaleString()}</Detail>
      </FramedCard>
      <Stack />
      <LinkIn />
    </>
  );
}

function MoreMapNode({ data }: NodeProps<MoreNode>) {
  const { plural } = RESOURCE_KINDS[data.kind];
  return (
    <>
      <In position={Position.Left} />
      <Link
        {...kindPage(data.workspace, data.kind)}
        draggable={false}
        className={cn(card, "text-xs text-muted-foreground")}
      >
        <span className="min-w-0 flex-1 truncate">
          {data.count.toLocaleString()} more {plural.toLowerCase()}
        </span>
        <Linked count={data.linked} />
      </Link>
      <LinkIn />
    </>
  );
}

function Linked({ count }: { count?: number }) {
  if (!count) return null;
  return <span className="shrink-0 text-2xs text-brand">{count.toLocaleString()} linked</span>;
}

function kindPage(workspace: string, kind: ResourceKind): LinkProps {
  if (kind === "database") {
    return linkOptions({ to: "/w/$workspace/databases", params: { workspace } });
  }
  const view = RESOURCE_KINDS[kind].view;
  if (!view) return linkOptions({ to: "/w/$workspace/secrets", params: { workspace } });
  return linkOptions({ to: "/w/$workspace/storage", params: { workspace }, search: { view } });
}

function ResourceMapNode({ data }: NodeProps<ResourceNode>) {
  const { resource, workspace } = data;
  const { icon, label } = RESOURCE_KINDS[resource.kind];
  return (
    <>
      <In position={Position.Left} />
      <Link
        {...resourceLink(workspace, resource)}
        draggable={false}
        data-unused={resourceUnused(resource) ? "" : undefined}
        className={card}
      >
        <Icon icon={icon} label={label} />
        <Title text={resource.name} mono={resource.kind === "secret"} />
        <ResourceDetail resource={resource} />
      </Link>
      <LinkIn />
    </>
  );
}

function ResourceDetail({ resource }: { resource: Resource }) {
  switch (resource.kind) {
    case "database": {
      const { database } = resource;
      return (
        <>
          <span className="sr-only">{engineLabel(database)}</span>
          <span className={cn("shrink-0 text-2xs", statusTextClass(database.status.phase))}>
            {humanize(database.status.phase)}
          </span>
        </>
      );
    }
    case "volume":
      return <Detail>{usersLabel(resource.usedBy, "Not mounted")}</Detail>;
    case "secret":
      return <Detail>{usersLabel(resource.usedBy, "Not used")}</Detail>;
    case "disk":
      return (
        <Detail>
          {resource.disk.holder ? resource.disk.holder.name : humanize(resource.disk.status)}
        </Detail>
      );
    case "map":
      return <Detail>{countLabel(resource.map.count, "key")}</Detail>;
    case "queue":
      return <Detail>{countLabel(resource.queue.size, "message")}</Detail>;
  }
}

function usersLabel(users: Schemas["WorkloadRef"][], none: string): string {
  if (users.length === 0) return none;
  return users.length === 1 ? users[0].name : countLabel(users.length, "workload");
}

function resourceLink(workspace: string, resource: Resource): LinkProps {
  if (resource.kind === "database") {
    return linkOptions({
      to: "/w/$workspace/databases/$databaseId",
      params: { workspace, databaseId: resource.database.id },
    });
  }
  return kindPage(workspace, resource.kind);
}

function FramedCard({
  nodeId,
  name,
  open,
  children,
}: {
  nodeId: string;
  name: string;
  open: LinkProps;
  children: ReactNode;
}) {
  const frame = useContext(MapFocusContext);
  return (
    <div className={cn(shell, "relative gap-0 p-0")}>
      <button
        type="button"
        onClick={() => frame(nodeId)}
        className={cn("flex size-full min-w-0 items-center gap-2 pr-8 pl-2.5", press)}
      >
        {children}
      </button>
      <Link
        {...open}
        draggable={false}
        aria-label={`Open ${name}`}
        className="absolute top-1/2 right-1 flex size-7 -translate-y-1/2 items-center justify-center text-muted-foreground outline-none transition-colors duration-150 hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring"
      >
        <ArrowUpRight className="size-3.5" aria-hidden="true" />
      </Link>
    </div>
  );
}

function Icon({ icon: Glyph, label }: { icon: LucideIcon; label: string }) {
  return (
    <span title={label} className="flex shrink-0 text-muted-foreground">
      <Glyph className="size-3.5" aria-label={label} />
    </span>
  );
}

function Title({
  text,
  strong = false,
  mono = false,
}: {
  text: string;
  strong?: boolean;
  mono?: boolean;
}) {
  return (
    <span
      className={cn(
        "min-w-0 flex-1 truncate text-sm text-foreground",
        strong ? "font-semibold" : "font-medium",
        mono && "font-mono text-xs",
      )}
    >
      {text}
    </span>
  );
}

function Detail({ children }: { children: ReactNode }) {
  return (
    <span className="max-w-28 shrink-0 truncate text-2xs text-muted-foreground">{children}</span>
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
      className="flex shrink-0 items-center gap-1.5 font-mono text-xs text-positive"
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

function LinkOut() {
  return <Handle id={LINK_HANDLE} type="source" position={Position.Right} isConnectable={false} />;
}

function LinkIn() {
  return <Handle id={LINK_HANDLE} type="target" position={Position.Left} isConnectable={false} />;
}

export const mapNodeTypes = {
  workspace: WorkspaceMapNode,
  app: AppMapNode,
  workload: WorkloadMapNode,
  container: ContainerMapNode,
  containers: GroupMapNode,
  idle: IdleMapNode,
  data: DataMapNode,
  kind: KindMapNode,
  resource: ResourceMapNode,
  more: MoreMapNode,
} satisfies NodeTypes;
