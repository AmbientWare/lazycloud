import { Link } from "@tanstack/react-router";
import { ChevronRight } from "lucide-react";
import type { ReactNode } from "react";

import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import type { Schemas } from "@/lib/api/client";
import { formatDuration, shortId } from "@/lib/format";
import { formatCompactCostNanos, formatCostNanos } from "@/lib/money";

import { DeletedMark, type DeletedNoun } from "./DeletedMark";
import type { UsageLevel, UsagePlace } from "./place";
import { COMPONENTS, SECTIONS, type ComponentCost, type Section } from "./sections";

type UsageCostRow = Schemas["UsageCostRow"];
type Fact = { label: string; value: (row: UsageCostRow) => string | null };

const NUMBER = "font-mono hidden w-24 text-right text-xs md:table-cell";
const DAY_SECONDS = 86_400;

export function UsageTable({
  section,
  level,
  rows,
  parts,
  currency,
}: {
  section: Section;
  level: UsageLevel;
  rows: UsageCostRow[];
  parts: ComponentCost[];
  currency: string;
}) {
  const fact = FACTS[section];
  const columns = splitsCost(section, parts) ? parts : [];
  return (
    <Table className="content-transition table-fixed">
      <TableHeader>
        <TableRow className="hover:bg-transparent">
          <TableHead>{rowNoun(section, level)}</TableHead>
          {fact ? (
            <TableHead className="hidden w-28 text-right md:table-cell">{fact.label}</TableHead>
          ) : null}
          {columns.map(({ component }) => (
            <TableHead key={component} className="hidden w-24 text-right md:table-cell">
              {COMPONENTS[component].label}
            </TableHead>
          ))}
          <TableHead className="w-28 text-right">{columns.length ? "Total" : "Cost"}</TableHead>
          <TableHead className="w-9">
            <span className="sr-only">Open</span>
          </TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {rows.map((row) => {
          const target = <RowTarget row={row} section={section} level={level} />;
          const opens = opensPlace(row, section, level) !== null || taskLink(row) !== null;
          const costs = columns.flatMap(({ component }) => {
            const part = row.components.find((entry) => entry.component === component);
            return part && part.cost_nanos > 0 ? [{ component, cost: part.cost_nanos }] : [];
          });
          return (
            <TableRow
              key={rowKey(row)}
              className={opens ? "relative border-border/50" : "border-border/50"}
            >
              <TableCell className="min-w-0">
                <div className="flex min-w-0 items-center gap-2">
                  {target}
                  <Deleted row={row} level={level} />
                  {level === "section" && section !== "seats" ? <Workspace row={row} /> : null}
                </div>
                <PhoneDetails fact={fact?.value(row) ?? null} costs={costs} currency={currency} />
              </TableCell>
              {fact ? (
                <TableCell className="hidden text-right text-xs text-muted-foreground md:table-cell">
                  {fact.value(row) ?? <None />}
                </TableCell>
              ) : null}
              {columns.map(({ component }) => {
                const cost = costs.find((entry) => entry.component === component)?.cost;
                return (
                  <TableCell key={component} className={`${NUMBER} text-muted-foreground`}>
                    {cost ? <Cost nanos={cost} currency={currency} /> : <None />}
                  </TableCell>
                );
              })}
              <TableCell className="font-mono w-28 text-right align-top text-xs md:align-middle">
                <Cost nanos={row.cost_nanos} currency={currency} />
              </TableCell>
              <TableCell className="w-9 px-0 align-top md:align-middle">
                {opens ? (
                  <ChevronRight
                    aria-hidden="true"
                    className="interactive-row-indicator size-3.5 text-muted-foreground"
                  />
                ) : null}
              </TableCell>
            </TableRow>
          );
        })}
      </TableBody>
    </Table>
  );
}

function splitsCost(section: Section, parts: ComponentCost[]): boolean {
  const rowIsOneComponent = section === "storage" || parts.length < 2;
  return !rowIsOneComponent;
}

const runtime: Fact = {
  label: "Runtime",
  value: (row) => {
    const seconds = quantity(row, "container_time");
    return seconds ? formatDuration(seconds * 1000) : null;
  },
};

const FACTS: Partial<Record<Section, Fact>> = {
  app: runtime,
  "image-build": runtime,
  storage: { label: "Type", value: (row) => (row.category === "disk" ? "Disk" : "Volume") },
  seats: {
    label: "Member-days",
    value: (row) =>
      (quantity(row, "seats") / DAY_SECONDS).toLocaleString(undefined, {
        maximumFractionDigits: 1,
      }),
  },
};

function quantity(row: UsageCostRow, component: Schemas["UsageCostComponentKind"]): number {
  return row.components.find((entry) => entry.component === component)?.quantity ?? 0;
}

function rowNoun(section: Section, level: UsageLevel): string {
  if (level === "app") return "Workload";
  return level === "section" ? SECTIONS[section].row : "Task";
}

function rowTitle(row: UsageCostRow, section: Section, level: UsageLevel): string {
  if (level === "app") return row.workload_name || "Workload deleted";
  if (level !== "section") {
    if (row.category === "network") return "Network egress";
    if (row.task_id) return `Task ${shortId(row.task_id)}`;
    if (level === "workload") return "Idle";
    return row.workload_name || (row.workload_id ? "Workload deleted" : "Compute");
  }
  switch (section) {
    case "app":
      return row.app_id ? row.app_name || "App deleted" : "No app";
    case "database":
      return row.database_name || "Database deleted";
    case "storage":
      return row.category === "disk"
        ? row.disk_name || "Disk deleted"
        : row.volume_name || "Volume deleted";
    case "image-build":
      if (!row.image_build_id) return "Earlier builds";
      return row.image_id || `Build ${shortId(row.image_build_id)}`;
    case "seats":
      return "Extra members";
  }
}

function opensPlace(row: UsageCostRow, section: Section, level: UsageLevel): UsagePlace | null {
  if (section !== "app" || !row.workspace_id) return null;
  const { workspace_id: workspaceId, app_id: appId, workload_id: workloadId } = row;
  if (level === "section") return { section, workspaceId, appId };
  if (level === "app" && workloadId && row.workload_kind === "function")
    return { section, workspaceId, appId, workloadId };
  return null;
}

function taskLink(row: UsageCostRow): { workspace: string; taskId: string } | null {
  return row.task_id && row.workspace_name && !row.workspace_deleted
    ? { workspace: row.workspace_name, taskId: row.task_id }
    : null;
}

const ROW_LINK =
  "truncate outline-none after:absolute after:inset-0 focus-visible:after:ring-2 focus-visible:after:ring-inset focus-visible:after:ring-ring";

function RowTarget({
  row,
  section,
  level,
}: {
  row: UsageCostRow;
  section: Section;
  level: UsageLevel;
}) {
  const title = rowTitle(row, section, level);
  const place = opensPlace(row, section, level);
  if (place) {
    return (
      <Link
        from="/w/$workspace/usage/"
        to="."
        search={({ range }) => ({ range, ...place })}
        className={ROW_LINK}
      >
        {title}
      </Link>
    );
  }
  const task = taskLink(row);
  if (task) {
    return (
      <Link to="/w/$workspace/tasks/$taskId" params={task} className={ROW_LINK}>
        {title}
      </Link>
    );
  }
  return (
    <span
      className="truncate"
      title={
        title === "Idle" ? "Container time no task used: starting up and staying warm." : undefined
      }
    >
      {title}
    </span>
  );
}

function Deleted({ row, level }: { row: UsageCostRow; level: UsageLevel }) {
  const noun = namedDeletion(row, level);
  return noun ? (
    <span className="relative z-10 flex">
      <DeletedMark noun={noun} />
    </span>
  ) : null;
}

function namedDeletion(row: UsageCostRow, level: UsageLevel): DeletedNoun | null {
  if (level === "app") return row.workload_name && row.workload_deleted ? "workload" : null;
  if (level !== "section") return null;
  if (row.app_name && row.app_deleted) return "app";
  if (row.database_name && row.database_deleted) return "database";
  if (row.disk_name && row.disk_deleted) return "disk";
  return row.volume_name && row.volume_deleted ? "volume" : null;
}

function Workspace({ row }: { row: UsageCostRow }) {
  return (
    <span className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
      <span className="truncate">{row.workspace_name || "Workspace deleted"}</span>
      {row.workspace_name && row.workspace_deleted ? (
        <span className="relative z-10 flex">
          <DeletedMark noun="workspace" />
        </span>
      ) : null}
    </span>
  );
}

function PhoneDetails({
  fact,
  costs,
  currency,
}: {
  fact: string | null;
  costs: ComponentCost[];
  currency: string;
}) {
  if (!fact && costs.length === 0) return null;
  return (
    <p className="mt-1 flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-muted-foreground md:hidden">
      {fact ? <span>{fact}</span> : null}
      {costs.map(({ component, cost }) => (
        <span key={component}>
          {COMPONENTS[component].label} <Cost nanos={cost} currency={currency} />
        </span>
      ))}
    </p>
  );
}

function Cost({ nanos, currency }: { nanos: number; currency: string }): ReactNode {
  return (
    <span className="tabular-nums" title={formatCostNanos(nanos, currency)}>
      {formatCompactCostNanos(nanos, currency)}
    </span>
  );
}

function None() {
  return <span className="text-muted-foreground/50">–</span>;
}

function rowKey(row: UsageCostRow): string {
  return [
    row.workspace_id,
    row.app_id,
    row.workload_id,
    row.workload_name,
    row.task_id,
    row.category,
    row.database_id,
    row.disk_id,
    row.volume_id,
    row.image_build_id,
  ].join("|");
}
