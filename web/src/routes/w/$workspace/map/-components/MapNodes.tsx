import { useContext, type ReactNode } from "react";
import { Link, linkOptions, type LinkProps } from "@tanstack/react-router";
import { Handle, Position, type NodeProps, type NodeTypes } from "@xyflow/react";
import {
  ArrowUpRight,
  Boxes,
  Braces,
  Database,
  Disc,
  HardDrive,
  KeyRound,
  Shapes,
  LayoutGrid,
  ListOrdered,
  type LucideIcon,
} from "lucide-react";

import { DisclosureChevron } from "@/components/shared/DisclosureChevron";
import { statusTextClass } from "@/components/shared/StatusChip/tone";
import { StubKindIcon } from "@/components/shared/StubKindIcon";
import type { Schemas } from "@/lib/api/client";
import { countLabel, diskStatusLabel, humanize, shortId, workloadKindLabel } from "@/lib/format";
import { cn } from "@/lib/utils";
import { workloadRouteParams } from "@/lib/workload-route";

import type { StorageTab } from "../../storage";

import { MapActionsContext } from "./actions";
import {
  containerCounts,
  resourceFailed,
  resourceUnused,
  type AppNode,
  type Counts,
  type DataNode,
  type KindNode,
  type MoreNode,
  type Resource,
  type ResourceKind,
  type ResourceNode,
  type WorkloadNode,
  type WorkspaceNode,
} from "./graph";
import { LINK_HANDLE, STACK_HANDLE, STACK_SPINE } from "./layout";

const shell =
  "map-node view-enter interactive-panel panel flex size-full items-center gap-2 px-2.5";

const press = "text-left outline-none focus-visible:ring-2 focus-visible:ring-ring";

const card = `${shell} ${press}`;

const MAX_SQUARES = 5;

function WorkspaceMapNode({ data }: NodeProps<WorkspaceNode>) {
  const { fit } = useContext(MapActionsContext);
  return (
    <>
      <button type="button" onClick={fit} className={cn(card, "border-brand")}>
        <Icon icon={Boxes} label="Workspace" />
        <Title text={data.name} strong />
        <Live counts={data.counts} />
      </button>
      <Out />
    </>
  );
}

function AppMapNode({ id, data }: NodeProps<AppNode>) {
  return (
    <>
      <In />
      <OpenCard
        nodeId={id}
        name={data.name}
        open={data.open}
        page={linkOptions({
          to: "/w/$workspace/apps/$app",
          params: { workspace: data.workspace, app: data.name },
        })}
      >
        <Icon icon={LayoutGrid} label="App" />
        <Title text={data.name} />
        {data.paused ? <Detail>Paused</Detail> : null}
        <Live counts={data.counts} />
      </OpenCard>
      <Stack />
      <LinkOut />
    </>
  );
}

function DataMapNode({ id, data }: NodeProps<DataNode>) {
  return (
    <>
      <In />
      <OpenCard nodeId={id} name="Data" open={data.open}>
        <Icon icon={Shapes} label="Data" />
        <Title text="Data" />
        <Failed count={data.failed} noun="resource" />
      </OpenCard>
      <Stack />
      <LinkIn />
    </>
  );
}

function WorkloadMapNode({ data }: NodeProps<WorkloadNode>) {
  const { workload, containers } = data;
  return (
    <>
      <In position={Position.Left} />
      <Link
        to="/w/$workspace/apps/$app/workloads/$kind/$name"
        params={workloadRouteParams(data.workspace, workload)}
        draggable={false}
        className={card}
      >
        <span
          title={workloadKindLabel(workload.kind, workload.role)}
          className="flex shrink-0 text-muted-foreground"
        >
          <StubKindIcon kind={workload.kind} className="size-3.5" />
        </span>
        <Title text={workload.name} mono muted={containers.length === 0} />
        {workload.state === "stopped" ? <Detail>Stopped</Detail> : null}
        <Containers containers={containers} />
      </Link>
      <LinkOut />
    </>
  );
}

function Containers({ containers }: { containers: Schemas["Container"][] }) {
  if (containers.length === 0) return null;
  const hidden = containers.length - MAX_SQUARES;
  return (
    <span
      role="img"
      aria-label={containersLabel(containers)}
      className="flex shrink-0 items-center gap-1 text-2xs text-muted-foreground"
    >
      {containers.slice(0, MAX_SQUARES).map((container) => (
        <span
          key={container.id}
          title={containerTitle(container)}
          className={cn(
            "size-2 bg-current transition-colors duration-150",
            statusTextClass(container.state),
            container.running_tasks > 0 && "pulse-live",
          )}
        />
      ))}
      {hidden > 0 ? <span>+{hidden.toLocaleString()}</span> : null}
    </span>
  );
}

function containersLabel(containers: Schemas["Container"][]): string {
  const { running, starting } = containerCounts(containers);
  return [
    running > 0 ? countLabel(running, "running container") : "",
    starting > 0 ? countLabel(starting, "starting container") : "",
  ]
    .filter(Boolean)
    .join(", ");
}

function containerTitle({ id, state, running_tasks }: Schemas["Container"]): string {
  const title = `${shortId(id)} ${state}`;
  return running_tasks > 0 ? `${title}, ${countLabel(running_tasks, "running task")}` : title;
}

function MoreMapNode({ id, data }: NodeProps<MoreNode>) {
  const { showMore } = useContext(MapActionsContext);
  return (
    <>
      <In position={Position.Left} />
      <button
        type="button"
        onClick={() => showMore(data.owner, id)}
        className={cn(card, "text-xs text-muted-foreground")}
      >
        <span className="min-w-0 flex-1 truncate">{data.label}</span>
      </button>
      <LinkIn />
      <LinkOut />
    </>
  );
}

const RESOURCE_KINDS: Record<ResourceKind, { icon: LucideIcon; label: string; view?: StorageTab }> =
  {
    database: { icon: Database, label: "Database" },
    volume: { icon: HardDrive, label: "Volume", view: "volumes" },
    disk: { icon: Disc, label: "Disk", view: "disks" },
    secret: { icon: KeyRound, label: "Secret" },
    map: { icon: Braces, label: "Map", view: "maps" },
    queue: { icon: ListOrdered, label: "Queue", view: "queues" },
  };

function KindMapNode({ id, data }: NodeProps<KindNode>) {
  const { icon, label } = RESOURCE_KINDS[data.kind];
  const plural = `${label}s`;
  return (
    <>
      <In position={Position.Left} />
      <OpenCard
        nodeId={id}
        name={plural}
        open={data.open}
        page={kindPage(data.workspace, data.kind)}
      >
        <Icon icon={icon} label={plural} />
        <Title text={plural} />
        <Failed count={data.failed} noun={data.kind} />
      </OpenCard>
      <Stack />
      <LinkIn />
    </>
  );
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
        <span className={cn("shrink-0 text-2xs", statusTextClass(database.status.phase))}>
          {humanize(database.status.phase)}
        </span>
      );
    }
    case "volume":
      return <Detail>{usersLabel(resource.volume.used_by, "Not mounted")}</Detail>;
    case "secret":
      return <Detail>{usersLabel(resource.secret.used_by, "Not used")}</Detail>;
    case "disk":
      if (resourceFailed(resource)) {
        return (
          <span
            title={resource.disk.failure?.message}
            className="shrink-0 text-2xs text-destructive"
          >
            Save failed
          </span>
        );
      }
      return (
        <Detail>
          {resource.disk.holder ? resource.disk.holder.name : diskStatusLabel(resource.disk.status)}
        </Detail>
      );
    case "map":
      return <Detail>{countLabel(resource.map.count, "key")}</Detail>;
    case "queue":
      return <Detail>{countLabel(resource.queue.size, "item")}</Detail>;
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

function OpenCard({
  nodeId,
  name,
  open,
  page,
  children,
}: {
  nodeId: string;
  name: string;
  open: boolean;
  page?: LinkProps;
  children: ReactNode;
}) {
  const { toggle } = useContext(MapActionsContext);
  return (
    <div className={cn(shell, "relative gap-0 p-0")}>
      <button
        type="button"
        aria-expanded={open}
        onClick={() => toggle(nodeId)}
        className={cn(
          "flex size-full min-w-0 items-center gap-2 pl-2",
          page ? "pr-8" : "pr-2.5",
          press,
        )}
      >
        <DisclosureChevron open={open} />
        {children}
      </button>
      {page ? (
        <Link
          {...page}
          draggable={false}
          aria-label={`Open ${name}`}
          className="absolute top-1/2 right-1 flex size-7 -translate-y-1/2 items-center justify-center text-muted-foreground outline-none transition-colors duration-150 hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring"
        >
          <ArrowUpRight className="size-3.5" aria-hidden="true" />
        </Link>
      ) : null}
    </div>
  );
}

function Icon({ icon: Glyph, label }: { icon: LucideIcon; label: string }) {
  return (
    <span title={label} className="flex shrink-0 text-muted-foreground">
      <Glyph className="size-3.5" aria-hidden="true" />
    </span>
  );
}

function Title({
  text,
  strong = false,
  mono = false,
  muted = false,
}: {
  text: string;
  strong?: boolean;
  mono?: boolean;
  muted?: boolean;
}) {
  return (
    <span
      title={text}
      className={cn(
        "min-w-0 flex-1 truncate text-sm",
        muted ? "text-muted-foreground" : "text-foreground",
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

function Failed({ count, noun }: { count: number; noun: string }) {
  if (count === 0) return null;
  return (
    <span
      title={countLabel(count, `failed ${noun}`)}
      className="shrink-0 text-2xs text-destructive"
    >
      {count.toLocaleString()} failed
    </span>
  );
}

function Live({ counts }: { counts: Counts }) {
  return (
    <>
      <Dot count={counts.starting} status="starting" />
      <Dot count={counts.running} status="running" />
    </>
  );
}

function Dot({ count, status }: { count: number; status: "running" | "starting" }) {
  if (count === 0) return null;
  const label = countLabel(count, `${status} container`);
  return (
    <span
      role="img"
      title={label}
      aria-label={label}
      className={cn(
        "flex shrink-0 items-center gap-1.5 font-mono text-xs",
        statusTextClass(status),
      )}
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
  data: DataMapNode,
  kind: KindMapNode,
  resource: ResourceMapNode,
  more: MoreMapNode,
} satisfies NodeTypes;
