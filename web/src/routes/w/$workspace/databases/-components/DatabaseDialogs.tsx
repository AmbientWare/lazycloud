import { useId, useState, type ComponentProps } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Square, Trash2 } from "lucide-react";

import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import type { Schemas } from "@/lib/api/client";
import { countLabel } from "@/lib/format";
import {
  deleteDatabase,
  keepDatabase,
  refreshDatabases,
  stopDatabase,
  updateDatabase,
} from "@/lib/queries/databases";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";

import { engineLabel, standbyMonthlyPrice } from "./database-labels";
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
  const durable = database.disk !== undefined;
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
                ? "The final backup replaces earlier backups, except one from before an unfinished upgrade. You can restore it to a new database."
                : "Every backup of this database is deleted with it. The data cannot be recovered."}
            </span>
          </label>
        </div>
      ) : null}
    </ConfirmDialog>
  );
}

export function StopDatabaseDialog({ workspace, database, onClose }: DialogProps) {
  const queryClient = useQueryClient();
  const stop = useMutation({
    mutationFn: () => stopDatabase(workspace, database.id),
    onSuccess: (stopped) => {
      keepDatabase(queryClient, workspace, stopped);
      onClose();
    },
  });

  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Stop ${database.name}?`}
      description={`Every connection drops, and workloads that connect to ${database.name} will fail until it starts again. ${
        database.disk
          ? "Its disk and backups are kept."
          : "A cache keeps its data in memory, so the data is lost."
      }`}
      confirmLabel="Stop database"
      icon={<Square className="fill-current" />}
      pending={stop.isPending}
      error={stop.error}
      onConfirm={() => stop.mutate()}
    />
  );
}

function useUpdate({ workspace, database, onClose }: DialogProps) {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (body: Schemas["UpdateDatabaseRequest"]) =>
      updateDatabase(workspace, database.id, body),
    onSuccess: (updated) => {
      keepDatabase(queryClient, workspace, updated);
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

export function ConfigureDiskDialog({
  disk,
  options,
  ...props
}: DialogProps & {
  disk: Schemas["DatabaseDisk"];
  options: Schemas["DatabaseDiskOptions"];
}) {
  const { database, onClose } = props;
  const { max_gib: maxGib, auto_grow: rule } = options;
  const autoGrowId = useId();
  const [size, setSize] = useState(String(disk.target_gib));
  const [autoGrow, setAutoGrow] = useState(disk.auto_grow_limit_gib !== undefined);
  const [limit, setLimit] = useState(String(disk.auto_grow_limit_gib ?? ""));
  const update = useUpdate(props);

  const gib = Number(size);
  const sizeValid = Number.isInteger(gib) && gib >= disk.target_gib && gib <= maxGib;
  const limitGib = Number(limit);
  const limitValid = Number.isInteger(limitGib) && limitGib >= gib && limitGib <= maxGib;

  const body: Schemas["UpdateDatabaseRequest"] = {};
  if (gib > disk.target_gib) body.disk_gib = gib;
  if (autoGrow && limitGib !== disk.auto_grow_limit_gib) {
    body.disk_auto_grow = true;
    body.disk_auto_grow_limit_gib = limitGib;
  }
  if (!autoGrow && disk.auto_grow_limit_gib !== undefined) body.disk_auto_grow = false;
  const ready = sizeValid && (!autoGrow || limitValid) && Object.keys(body).length > 0;

  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Configure the disk of ${database.name}`}
      description={`The disk holds ${disk.target_gib} GiB and can grow to ${maxGib.toLocaleString()} GiB. It grows while the database runs and never shrinks.`}
      confirmLabel="Save"
      destructive={false}
      pending={update.isPending}
      disabled={!ready}
      error={update.error}
      onConfirm={() => update.mutate(body)}
    >
      <fieldset disabled={update.isPending} className="flex flex-col gap-3">
        <label className="block text-xs font-medium text-muted-foreground">
          Disk size in GiB
          <Input
            autoFocus
            value={size}
            onChange={(event) => setSize(event.target.value)}
            inputMode="numeric"
            aria-invalid={!sizeValid}
            className="font-mono mt-1"
          />
        </label>
        <div className="flex items-start gap-2.5 text-sm">
          <Checkbox
            id={autoGrowId}
            className="mt-0.5"
            checked={autoGrow}
            onCheckedChange={(checked) => {
              setAutoGrow(checked === true);
              if (checked === true && limit.trim() === "") {
                setLimit(String(Math.min((sizeValid ? gib : disk.target_gib) * 2, maxGib)));
              }
            }}
          />
          <label htmlFor={autoGrowId} className="min-w-0">
            Auto growth
            <span className="block text-xs text-muted-foreground">
              At {rule.at_percent}% full the disk grows by {rule.step_percent}% of its size, at
              least {rule.step_min_gib} GiB, at most once every{" "}
              {countLabel(rule.wait_hours, "hour")}.
            </span>
          </label>
        </div>
        {autoGrow ? (
          <label className="block text-xs font-medium text-muted-foreground">
            Grow up to, GiB
            <Input
              value={limit}
              onChange={(event) => setLimit(event.target.value)}
              inputMode="numeric"
              aria-invalid={!limitValid}
              className="font-mono mt-1"
            />
            <span
              className={
                limitValid ? "mt-1 block font-normal" : "mt-1 block font-normal text-destructive"
              }
            >
              Between the disk size and {maxGib.toLocaleString()} GiB.
            </span>
          </label>
        ) : null}
      </fieldset>
    </ConfirmDialog>
  );
}

function ConfirmUpdateDialog({
  body,
  workspace,
  database,
  onClose,
  ...text
}: DialogProps &
  Pick<
    ComponentProps<typeof ConfirmDialog>,
    "title" | "description" | "confirmLabel" | "destructive" | "icon"
  > & { body: Schemas["UpdateDatabaseRequest"] }) {
  const update = useUpdate({ workspace, database, onClose });

  return (
    <ConfirmDialog
      {...text}
      open
      onCancel={onClose}
      pending={update.isPending}
      error={update.error}
      onConfirm={() => update.mutate(body)}
    />
  );
}

export function HighAvailabilityOnDialog({
  size,
  ...props
}: DialogProps & { size: Schemas["DatabaseSize"] | undefined }) {
  const { database } = props;
  const cost = size
    ? `about ${standbyMonthlyPrice(size)} a month for the standby`
    : "the standby's compute";

  return (
    <ConfirmUpdateDialog
      {...props}
      title={`Turn on high availability for ${database.name}`}
      description={`A standby in another availability zone copies the primary while the database runs, then takes over when the primary fails and serves reads. It adds ${cost}, and a second disk. Connections stay open.`}
      confirmLabel="Turn on"
      destructive={false}
      body={{ high_availability: true }}
    />
  );
}

export function HighAvailabilityOffDialog(props: DialogProps) {
  const { database } = props;

  return (
    <ConfirmUpdateDialog
      {...props}
      title={`Turn off high availability for ${database.name}?`}
      description={`This deletes the standby and its disk. ${database.name} keeps running on the primary, and nothing takes over if that machine fails. Move workloads off the read address first.`}
      confirmLabel="Turn off"
      icon={<Trash2 />}
      body={{ high_availability: false }}
    />
  );
}

export function UpgradeDatabaseDialog({ version, ...props }: DialogProps & { version: number }) {
  const { database } = props;
  const target = engineLabel({ engine: database.engine, major_version: version });

  return (
    <ConfirmUpdateDialog
      {...props}
      title={`Upgrade ${database.name} to ${target}?`}
      description={
        !database.disk
          ? `The cache restarts on ${target} and its data is lost. Its addresses and passwords stay the same.`
          : database.engine === "postgres"
            ? `The database stops, a backup is taken and its data is converted, then it starts, so connections fail until it is ready again. Its addresses and passwords stay the same. If the data cannot be converted, it goes back to ${engineLabel(database)}. Once it runs ${target} it cannot go back.`
            : `The database stops, a backup is taken and it starts on ${target}, so connections fail until it is ready again. Its addresses and passwords stay the same. Once it starts on ${target} it cannot go back.`
      }
      confirmLabel="Upgrade"
      destructive={false}
      body={{ major_version: version }}
    />
  );
}

export function PublicAddressDialog(props: DialogProps) {
  const { database } = props;

  return database.public ? (
    <ConfirmUpdateDialog
      {...props}
      title={`Close the public address of ${database.name}?`}
      description="Connections from outside the workspace stop working. Workloads in the workspace keep their address."
      confirmLabel="Make private"
      body={{ public: false }}
    />
  ) : (
    <ConfirmUpdateDialog
      {...props}
      title={`Give ${database.name} a public address?`}
      description="Anyone on the internet who has the password can then connect, over TLS only. There is no IP allow list. Workloads in the workspace keep their address."
      confirmLabel="Make public"
      destructive={false}
      body={{ public: true }}
    />
  );
}
