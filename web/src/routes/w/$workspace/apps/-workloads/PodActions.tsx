import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Play, Square } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { Button } from "@/components/ui/button";
import type { Schemas } from "@/lib/api/client";
import { invalidateWorkloadState } from "@/lib/queries/apps";
import {
  startWorkloadMutationOptions,
  stopWorkloadMutationOptions,
  workloadRunning,
} from "@/lib/queries/deployments";

export function PodActions({
  workspace,
  workload,
}: {
  workspace: string;
  workload: Schemas["Workload"];
}) {
  const queryClient = useQueryClient();
  const refresh = () => invalidateWorkloadState(queryClient, workspace);
  const start = useMutation({
    ...startWorkloadMutationOptions(workspace, workload),
    onSuccess: refresh,
  });
  const stop = useMutation({
    ...stopWorkloadMutationOptions(workspace, workload),
    onSuccess: refresh,
  });
  const running = workloadRunning(workload);
  if (!running && workload.app_state === "paused") return null;
  const error = start.error ?? stop.error;

  return (
    <>
      <ActionError error={error} />
      <Button
        type="button"
        variant="outline"
        size="sm"
        className="min-w-26"
        pending={start.isPending || stop.isPending}
        icon={running ? <Square className="fill-current" /> : <Play />}
        onClick={() => {
          start.reset();
          stop.reset();
          (running ? stop : start).mutate();
        }}
      >
        {running ? "Stop" : "Start"}
      </Button>
    </>
  );
}
