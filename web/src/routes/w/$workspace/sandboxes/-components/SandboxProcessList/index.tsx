import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Square } from "lucide-react";

import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { PanelError } from "@/components/shared/PanelError";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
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
  const [stopping, setStopping] = useState<Schemas["ProcessSummary"] | null>(null);
  const [confirming, setConfirming] = useState(false);
  const kill = useMutation({
    ...killSandboxProcessMutationOptions(workspace.name, containerId),
    onSuccess: () => {
      setConfirming(false);
      return queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.sandboxes.processes(workspace.name, containerId),
      });
    },
  });

  return (
    <div className={cn("flex min-h-0 flex-col overflow-hidden", className)}>
      <div className="grid grid-cols-[4rem_1fr_auto] gap-2 border-b border-border px-3 py-2 micro-label">
        <span>PID</span>
        <span>Command</span>
        <span className="sr-only">Actions</span>
      </div>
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
              className="grid min-h-9 grid-cols-[4rem_1fr_auto] items-center gap-2 px-3 text-xs"
            >
              <span className="font-mono tabular-nums text-muted-foreground">{process.pid}</span>
              <span
                className={cn(
                  "font-mono truncate",
                  process.running ? "text-foreground" : "text-muted-foreground",
                )}
                title={process.command}
              >
                {process.command}
              </span>
              {!process.running ? (
                <span className="text-muted-foreground">
                  {process.exit_code === undefined ? "Exited" : `Exited ${process.exit_code}`}
                </span>
              ) : writable ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="icon-sm"
                  aria-label={`Stop process ${process.pid}`}
                  title="Stop process"
                  icon={<Square className="fill-current" />}
                  onClick={() => {
                    kill.reset();
                    setStopping(process);
                    setConfirming(true);
                  }}
                />
              ) : (
                <span />
              )}
            </div>
          ))
        )}
      </ContentTransition>
      <ConfirmDialog
        open={confirming}
        onCancel={() => setConfirming(false)}
        title={`Stop process ${stopping?.pid}?`}
        description={
          <>
            This ends <span className="font-mono break-all">{stopping?.command}</span> in the
            sandbox. Work it has not saved is lost.
          </>
        }
        confirmLabel="Stop process"
        icon={<Square className="fill-current" />}
        pending={kill.isPending}
        error={kill.error}
        onConfirm={() => stopping && kill.mutate(stopping.process_id)}
      />
    </div>
  );
}
