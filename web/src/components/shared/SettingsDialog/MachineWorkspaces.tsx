import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";

import { ActionError } from "@/components/shared/ActionError";
import { NameChecklist } from "@/components/shared/NameChecklist";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import type { Schemas } from "@/lib/api/client";
import { updateMachineWorkspaces } from "@/lib/queries/compute";
import { accountQueryKeys } from "@/lib/queries/workspace-keys";
import { useWorkspace } from "@/lib/workspace-context";

export function EditMachineWorkspacesDialog({
  machine,
  onOpenChange,
}: {
  machine: Schemas["Machine"] | null;
  onOpenChange: (open: boolean) => void;
}) {
  return (
    <Dialog open={machine !== null} onOpenChange={onOpenChange}>
      {machine ? (
        <EditMachineWorkspacesForm machine={machine} onDone={() => onOpenChange(false)} />
      ) : null}
    </Dialog>
  );
}

function EditMachineWorkspacesForm({
  machine,
  onDone,
}: {
  machine: Schemas["Machine"];
  onDone: () => void;
}) {
  const { workspaces } = useWorkspace();
  const queryClient = useQueryClient();
  const [selected, setSelected] = useState<Set<string>>(() => new Set(machine.workspaces));
  const update = useMutation({
    mutationFn: () => updateMachineWorkspaces(machine.id, [...selected]),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: accountQueryKeys.compute.machines() });
      onDone();
    },
  });

  return (
    <DialogContent className="max-w-md">
      <DialogHeader>
        <DialogTitle>Workspaces for {machine.name || machine.id}</DialogTitle>
        <DialogDescription>
          Only workloads from the selected workspaces can run on this machine.
        </DialogDescription>
      </DialogHeader>
      <form
        className="space-y-4"
        onSubmit={(event) => {
          event.preventDefault();
          if (selected.size === 0 || update.isPending) return;
          update.mutate();
        }}
      >
        <NameChecklist
          items={workspaces}
          selected={selected}
          onChange={setSelected}
          disabled={update.isPending}
        />
        {selected.size === 0 ? (
          <p className="text-xs text-muted-foreground">Select at least one workspace.</p>
        ) : null}
        <ActionError error={update.error} />
        <div className="flex justify-end gap-2">
          <Button type="button" variant="outline" onClick={onDone} disabled={update.isPending}>
            Cancel
          </Button>
          <Button pending={update.isPending} type="submit" disabled={selected.size === 0}>
            Save workspaces
          </Button>
        </div>
      </form>
    </DialogContent>
  );
}
