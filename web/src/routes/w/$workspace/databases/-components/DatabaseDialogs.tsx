import { useId, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Trash2 } from "lucide-react";

import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import type { Schemas } from "@/lib/api/client";
import { deleteDatabase, refreshDatabases, updateDatabase } from "@/lib/queries/databases";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { standbyMonthlyPrice } from "./database-labels";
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
          ? `This deletes the database, its disk and its secrets. Workloads that connect to ${database.name} will fail.`
          : `This deletes the cache and its secrets. Workloads that connect to ${database.name} will fail.`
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
          : database.high_availability
            ? "The standby moves to the new size, then takes over. Connections drop once, when it does."
            : "The engine restarts at the new size. Connections drop until it is ready again."
      }
      confirmLabel="Resize"
      destructive={false}
      pending={update.isPending}
      disabled={size === database.size}
      error={update.error}
      onConfirm={() => update.mutate({ size })}
    >
      <DatabaseSizeOptions
        sizes={sizes}
        highAvailability={database.high_availability}
        value={size}
        onChange={setSize}
      />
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

export function HighAvailabilityOnDialog({
  size,
  ...props
}: DialogProps & { size: Schemas["DatabaseSize"] | undefined }) {
  const { database, onClose } = props;
  const update = useUpdate(props);
  const cost = size
    ? `about ${standbyMonthlyPrice(size)} a month for the standby`
    : "half the primary's rate for the standby";

  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Turn on high availability for ${database.name}`}
      description={`A standby in another zone copies the primary while the database runs, then takes over when the primary fails and serves reads. It adds ${cost}, and a second disk. Connections stay open.`}
      confirmLabel="Turn on"
      destructive={false}
      pending={update.isPending}
      error={update.error}
      onConfirm={() => update.mutate({ high_availability: true })}
    />
  );
}

export function HighAvailabilityOffDialog(props: DialogProps) {
  const { database, onClose } = props;
  const update = useUpdate(props);

  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Turn off high availability for ${database.name}?`}
      description={`This deletes the standby and its disk. ${database.name} keeps running on the primary, and nothing takes over if that machine fails. Move workloads off the read address first.`}
      confirmLabel="Turn off"
      icon={<Trash2 />}
      pending={update.isPending}
      error={update.error}
      onConfirm={() => update.mutate({ high_availability: false })}
    />
  );
}

export function PublicAddressDialog(props: DialogProps) {
  const { database, onClose } = props;
  const update = useUpdate(props);

  return database.public ? (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Close the public address of ${database.name}?`}
      description="Connections from outside the workspace stop working. Workloads in the workspace keep their address."
      confirmLabel="Make private"
      pending={update.isPending}
      error={update.error}
      onConfirm={() => update.mutate({ public: false })}
    />
  ) : (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Give ${database.name} a public address?`}
      description="Anyone on the internet who has the password can then connect, over TLS only. There is no IP allow list. Workloads in the workspace keep their address."
      confirmLabel="Make public"
      destructive={false}
      pending={update.isPending}
      error={update.error}
      onConfirm={() => update.mutate({ public: true })}
    />
  );
}
