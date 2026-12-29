import { useQuery } from "@tanstack/react-query";

import { Panel } from "@/components/shared/Panel";
import { PanelError } from "@/components/shared/PanelError";
import { TaskTable } from "@/components/shared/TaskTable";
import type { Schemas } from "@/lib/api/client";
import { requestsQueryOptions, servesRequests, tasksQueryOptions } from "@/lib/queries/tasks";

export function WorkloadRuns({
  workspace,
  workload,
  className,
}: {
  workspace: string;
  workload: Schemas["Workload"];
  className?: string;
}) {
  const { app, kind, name } = workload;
  const requests = servesRequests(kind);
  const tasks = useQuery({
    ...tasksQueryOptions(workspace, { app, function: name }),
    enabled: !requests,
  });
  const served = useQuery({ ...requestsQueryOptions(workspace, app, name), enabled: requests });
  const rows = requests ? served : tasks;
  return (
    <Panel
      title={requests ? "Requests" : "Tasks"}
      className={className}
      contentClassName="flex flex-col overflow-hidden"
    >
      {rows.isError ? (
        <PanelError message={rows.error.message} />
      ) : (
        <TaskTable
          tasks={rows.isPending ? undefined : rows.data}
          ofWorkload
          emptyMessage={requests ? "No requests yet" : "No tasks yet"}
        />
      )}
    </Panel>
  );
}
