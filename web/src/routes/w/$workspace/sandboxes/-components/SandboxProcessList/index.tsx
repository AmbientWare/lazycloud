import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Square } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { PanelError } from "@/components/shared/PanelError";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import {
  killSandboxProcessMutationOptions,
  sandboxProcessesQueryOptions,
} from "@/lib/queries/sandboxes";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";
import { cn } from "@/lib/utils";
import { useWorkspace } from "@/lib/workspace-context";

export function SandboxProcessList({
  containerId,
  writable,
  className,
}: {
  containerId: string;
  writable: boolean;
  className?: string;
}) {
  const { workspace } = useWorkspace();
  const queryClient = useQueryClient();
  const query = useQuery(sandboxProcessesQueryOptions(workspace.name, containerId));
  const kill = useMutation({
    ...killSandboxProcessMutationOptions(workspace.name, containerId),
    onSuccess: () =>
      queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.sandboxes.processes(workspace.name, containerId),
      }),
  });

  return (
    <div className={cn("flex min-h-0 flex-col overflow-hidden", className)}>
      <div className="grid grid-cols-[4rem_1fr_2rem] border-b border-border px-3 py-2 micro-label">
        <span>PID</span>
        <span>Command</span>
        <span className="sr-only">Actions</span>
      </div>
      <ActionError error={kill.error} className="border-b border-border px-3 py-2" />
      <ContentTransition
        pending={query.isPending}
        className="min-h-0 flex-1 divide-y divide-border/60 overflow-y-auto"
      >
        {query.isPending ? (
          <div aria-hidden="true">
            {Array.from({ length: 3 }, (_, index) => (
              <div key={index} className="flex items-center gap-4 px-3 py-2">
                <Skeleton className="h-3.5 w-10" />
                <Skeleton className="h-3.5 w-56" />
              </div>
            ))}
          </div>
        ) : query.isError ? (
          <PanelError message={query.error.message} />
        ) : query.data.length === 0 ? (
          <PanelEmpty message="No processes" className="p-4" />
        ) : (
          query.data.map((process) => (
            <div
              key={process.process_id}
              className="grid min-h-9 grid-cols-[4rem_1fr_2rem] items-center px-3 text-xs"
            >
              <span className="font-mono tabular-nums text-muted-foreground">{process.pid}</span>
              <span className="font-mono truncate text-foreground" title={process.command}>
                {process.command}
              </span>
              {writable && process.running ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="icon-sm"
                  aria-label={`Stop process ${process.pid}`}
                  title="Stop process"
                  pending={kill.isPending && kill.variables === process.process_id}
                  disabled={kill.isPending}
                  icon={<Square className="fill-current" />}
                  onClick={() => kill.mutate(process.process_id)}
                />
              ) : (
                <span />
              )}
            </div>
          ))
        )}
      </ContentTransition>
    </div>
  );
}
