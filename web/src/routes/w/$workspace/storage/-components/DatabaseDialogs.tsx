import { useId, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Trash2 } from "lucide-react";

import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import type { Schemas } from "@/lib/api/client";
import { deleteDatabase, refreshDatabases, updateDatabase } from "@/lib/queries/databases";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { DatabaseSizeOptions } from "./DatabaseSizeOptions";

type Database = Schemas["Database"];

type DialogProps = { workspace: string; database: Database; onClose: () => void };

export function DeleteDatabaseDialog({
  workspace,
  database,
  onClose,
  onDeleted,
}: DialogProps & { onDeleted: () => void }) {
  const queryClient = useQueryClient();
  const checkboxId = useId();
  const durable = database.volume !== undefined;
  const [finalBackup, setFinalBackup] = useState(true);
  const remove = useMutation({
    mutationFn: () => deleteDatabase(workspace, database.id, durable && finalBackup),
    onSuccess: () => {
      onDeleted();
      return refreshDatabases(queryClient, workspace);
    },
  });

  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Delete ${database.name}?`}
      description={
        durable
          ? `This deletes the database, its disk and its two secrets. Workloads that connect to ${database.name} will fail.`
          : `This deletes the cache and its two secrets. Workloads that connect to ${database.name} will fail.`
      }
      confirmLabel="Delete database"
      icon={<Trash2 />}
      pending={remove.isPending}
      error={remove.error}
      onConfirm={() => remove.mutate()}
    >
      {durable ? (
        <div className="flex items-start gap-2.5 text-sm">
          <Checkbox
            id={checkboxId}
            className="mt-0.5"
            checked={finalBackup}
            disabled={remove.isPending}
            onCheckedChange={(checked) => setFinalBackup(checked === true)}
          />
          <label htmlFor={checkboxId} className="min-w-0">
            Take a final backup
            <span
              className={
                finalBackup
                  ? "block text-xs text-muted-foreground"
                  : "block text-xs text-destructive"
              }
            >
              {finalBackup
                ? "The data can be restored to a new database later."
                : "Every backup of this database is deleted with it. The data cannot be recovered."}
            </span>
          </label>
        </div>
      ) : null}
    </ConfirmDialog>
  );
}

function useUpdate({ workspace, database, onClose }: DialogProps) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (body: Schemas["UpdateDatabaseRequest"]) =>
      updateDatabase(workspace, database.id, body),
    onSuccess: (updated) => {
      queryClient.setQueryData(
        workspaceQueryKeys.databases.detail(workspace, database.id),
        updated,
      );
      onClose();
      return queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.databases.list(workspace),
      });
    },
  });
}

export function ResizeDatabaseDialog({
  sizes,
  ...props
}: DialogProps & { sizes: Schemas["DatabaseSize"][] }) {
  const { database, onClose } = props;
  const [size, setSize] = useState(database.size);
  const update = useUpdate(props);

  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Resize ${database.name}`}
      description={
        database.status.phase === "stopped"
          ? "The database stays stopped and runs at the new size when it starts."
          : "The engine restarts on a host of the new size. Connections drop until it is ready again."
      }
      confirmLabel="Resize"
      destructive={false}
      pending={update.isPending}
      disabled={size === database.size}
      error={update.error}
      onConfirm={() => update.mutate({ size })}
    >
      <DatabaseSizeOptions sizes={sizes} value={size} onChange={setSize} />
    </ConfirmDialog>
  );
}

export function GrowDiskDialog({
  volume,
  maxGib,
  ...props
}: DialogProps & { volume: Schemas["DatabaseVolume"]; maxGib: number }) {
  const { database, onClose } = props;
  const [value, setValue] = useState("");
  const update = useUpdate(props);
  const gib = Number(value);
  const valid = Number.isInteger(gib) && gib > volume.target_gib && gib <= maxGib;

  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Grow the disk of ${database.name}`}
      description={`The disk holds ${volume.target_gib} GiB and can grow to ${maxGib.toLocaleString()} GiB. It grows while the database runs and never shrinks.`}
      confirmLabel="Grow disk"
      destructive={false}
      pending={update.isPending}
      disabled={!valid}
      error={update.error}
      onConfirm={() => update.mutate({ volume_gib: gib })}
    >
      <label className="block text-xs font-medium text-muted-foreground">
        New size in GiB
        <Input
          autoFocus
          value={value}
          onChange={(event) => setValue(event.target.value)}
          inputMode="numeric"
          disabled={update.isPending}
          aria-invalid={value.trim() !== "" && !valid}
          className="font-mono mt-1"
        />
      </label>
    </ConfirmDialog>
  );
}
