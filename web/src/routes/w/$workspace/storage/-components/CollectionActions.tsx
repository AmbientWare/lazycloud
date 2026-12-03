import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";

import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { Button } from "@/components/ui/button";
import {
  deleteCollection,
  refreshCollection,
  type CollectionKind,
} from "@/lib/queries/collections";

export function ConfirmCollectionAction({
  label,
  description,
  action,
  disabled = false,
}: {
  label: string;
  description: string;
  action: () => Promise<void>;
  disabled?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const [confirmedAction, setConfirmedAction] = useState<(() => Promise<void>) | null>(null);
  const mutation = useMutation({
    mutationFn: async () => {
      if (!confirmedAction) throw new Error("Choose an action before confirming.");
      await confirmedAction();
    },
    onSuccess: () => setOpen(false),
  });
  return (
    <>
      <Button
        variant="outline"
        size="sm"
        disabled={disabled}
        onClick={() => {
          mutation.reset();
          setConfirmedAction(() => action);
          setOpen(true);
        }}
      >
        {label}
      </Button>
      <ConfirmDialog
        open={open}
        onCancel={() => setOpen(false)}
        title={label}
        description={description}
        confirmLabel={label}
        pending={mutation.isPending}
        error={mutation.error}
        onConfirm={() => mutation.mutate()}
      />
    </>
  );
}

export function DeleteCollection({
  workspace,
  kind,
  name,
}: {
  workspace: string;
  kind: CollectionKind;
  name: string;
}) {
  const client = useQueryClient();
  return (
    <ConfirmCollectionAction
      label={kind === "maps" ? "Delete map" : "Delete queue"}
      description={`Delete "${name}" and all its ${kind === "maps" ? "keys" : "remaining messages"}? This cannot be undone. Running code can recreate it.`}
      action={async () => {
        await deleteCollection(workspace, kind, name);
        await refreshCollection(client, workspace, kind, name);
      }}
    />
  );
}
