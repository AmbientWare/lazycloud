import type { ReactNode } from "react";
import { Link } from "@tanstack/react-router";

import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { LiveDuration, LiveRelativeTime } from "@/components/shared/LiveTime";
import { StatusChip } from "@/components/shared/StatusChip";
import { TaskPendingNotice } from "@/components/shared/TaskPendingNotice";
import { StubKindIcon } from "@/components/shared/StubKindIcon";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { shortId, startupBetween } from "@/lib/format";
import { isRequest, rowFacts, type TaskRow } from "@/lib/queries/tasks";
import { taskLink } from "@/lib/task-link";
import { cn } from "@/lib/utils";
import { useWorkspace } from "@/lib/workspace-context";

export function TaskTable({
  tasks,
  ofWorkload = false,
  emptyMessage = "No tasks",
  continuation,
}: {
  tasks: readonly TaskRow[] | undefined;
  /** The rows all belong to the workload on screen, so they leave its name out. */
  ofWorkload?: boolean;
  emptyMessage?: string;
  continuation?: ReactNode;
}) {
  const { workspace } = useWorkspace();
  const rows = tasks ?? [];

  return (
    <ContentTransition
      pending={!tasks}
      data-task-table-scroll=""
      className="min-h-0 flex-1 overflow-auto"
    >
      {!tasks ? (
        <RowsSkeleton rows={5} height="h-10" />
      ) : rows.length === 0 ? (
        <PanelEmpty message={emptyMessage} className="h-40" />
      ) : (
        <>
          <Table className={ofWorkload ? "table-fixed" : "min-w-[820px]"}>
            <TableHeader className="sticky top-0 z-10 bg-card">
              <TableRow className="border-b border-border hover:bg-transparent">
                <TableHead>
                  {rows[0] && isRequest(rows[0]) && ofWorkload ? "Request" : "Task"}
                </TableHead>
                {!ofWorkload ? <TableHead>Workload</TableHead> : null}
                {!ofWorkload ? <TableHead>App</TableHead> : null}
                <TableHead className={ofWorkload ? "w-26" : undefined}>Status</TableHead>
                <TableHead className={ofWorkload ? "w-30 max-sm:hidden" : undefined}>
                  Requested
                </TableHead>
                {!ofWorkload ? <TableHead>Started</TableHead> : null}
                {!ofWorkload ? <TableHead>Startup</TableHead> : null}
                <TableHead className={ofWorkload ? "w-22" : undefined}>Duration</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {rows.map((row) => {
                const facts = rowFacts(row);
                return (
                  <TableRow
                    key={row.id}
                    className="has-[[aria-current=page]]:bg-accent has-[[aria-current=page]]:hover:bg-accent"
                  >
                    <TableCell className="max-w-[280px]">
                      <Link
                        {...taskLink(workspace.name, { id: row.id, app: row.app, ...facts })}
                        className="interactive-link flex min-w-0 items-center gap-2 font-medium text-foreground"
                      >
                        <span
                          className={cn("truncate", ofWorkload && "font-mono text-xs")}
                          title={ofWorkload ? `${rowTitle(row)} (${row.id})` : row.id}
                        >
                          {ofWorkload ? rowTitle(row) : facts.name}
                        </span>
                      </Link>
                    </TableCell>
                    {!ofWorkload ? (
                      <TableCell className="max-w-[220px]">
                        <span className="flex min-w-0 items-center gap-2">
                          <StubKindIcon kind={facts.kind} className="size-3 shrink-0" />
                          <Link
                            to="/w/$workspace/apps/$app/workloads/$kind/$name"
                            params={{
                              workspace: workspace.name,
                              app: row.app,
                              kind: facts.kind,
                              name: facts.name,
                            }}
                            className="interactive-link min-w-0 truncate text-xs text-foreground disabled:pointer-events-none"
                          >
                            {facts.name}
                          </Link>
                          <span className="shrink-0 text-2xs text-muted-foreground">
                            {facts.kind}
                            {row.version ? ` · v${row.version}` : ""}
                          </span>
                        </span>
                      </TableCell>
                    ) : null}
                    {!ofWorkload ? (
                      <TableCell className="max-w-[160px] truncate text-xs text-muted-foreground">
                        <Link
                          to="/w/$workspace/apps/$app"
                          params={{ workspace: workspace.name, app: row.app }}
                          className="interactive-link"
                        >
                          {row.app}
                        </Link>
                      </TableCell>
                    ) : null}
                    <TableCell>
                      <StatusChip status={facts.status} live={facts.status === "running"} />
                      {isRequest(row) ? null : <TaskPendingNotice task={row} compact />}
                    </TableCell>
                    <TableCell
                      className={cn("text-xs text-muted-foreground", ofWorkload && "max-sm:hidden")}
                    >
                      <LiveRelativeTime value={facts.createdAt} />
                    </TableCell>
                    {!ofWorkload ? (
                      <TableCell className="text-xs text-muted-foreground">
                        {facts.startedAt ? <LiveRelativeTime value={facts.startedAt} /> : "—"}
                      </TableCell>
                    ) : null}
                    {!ofWorkload ? (
                      <TableCell className="text-xs tabular-nums text-muted-foreground">
                        {startupBetween(facts.createdAt, facts.startedAt) ?? "—"}
                      </TableCell>
                    ) : null}
                    <TableCell className="text-xs tabular-nums text-muted-foreground">
                      <LiveDuration startedAt={facts.startedAt} finishedAt={facts.finishedAt} />
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
          {continuation}
        </>
      )}
    </ContentTransition>
  );
}

function rowTitle(row: TaskRow): string {
  return isRequest(row) ? `${row.method} ${row.path}` : shortId(row.id);
}
