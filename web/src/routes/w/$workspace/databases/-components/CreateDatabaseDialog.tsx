import { useId, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";

import { ActionError } from "@/components/shared/ActionError";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { RadioOption } from "@/components/shared/RadioOption";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { ApiError, type Schemas } from "@/lib/api/client";
import { exactTime } from "@/lib/format";
import { resourceNameError } from "@/lib/resource-name";
import {
  createDatabase,
  databaseOptionsQueryOptions,
  refreshDatabases,
} from "@/lib/queries/databases";

import { DatabaseSizeOptions } from "./DatabaseSizeOptions";
import { engineLabel, standbyRateShare } from "./database-labels";

type Options = Schemas["DatabaseOptions"];

type DialogProps = {
  workspace: string;
  backup?: Schemas["DatabaseBackup"];
  onClose: () => void;
};

const ENGINE_DETAILS: Record<Schemas["DatabaseEngine"], string> = {
  postgres: "SQL database",
  valkey: "Speaks the Redis protocol",
};

export function CreateDatabaseDialog(props: DialogProps) {
  const { workspace, backup, onClose } = props;
  const [busy, setBusy] = useState(false);
  const options = useQuery(databaseOptionsQueryOptions(workspace));

  return (
    <Dialog open onOpenChange={(next) => (next || busy ? undefined : onClose())}>
      <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{backup ? "Restore to a new database" : "New database"}</DialogTitle>
          <DialogDescription>
            {backup
              ? `A new ${engineLabel(backup)} database starts with the data ${backup.database_name} held on ${exactTime(backup.taken_at)}.`
              : "Workloads in this workspace reach it by name."}
          </DialogDescription>
        </DialogHeader>
        {options.isPending ? (
          <RowsSkeleton rows={3} height="h-12" className="p-0" />
        ) : options.isError ? (
          <PanelError message={options.error.message} />
        ) : options.data.available ? (
          <DatabaseForm {...props} options={options.data} onBusyChange={setBusy} />
        ) : (
          <Unavailable
            message="Databases are not available in this workspace"
            detail={options.data.unavailable_message}
            onClose={onClose}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}

function Unavailable({
  message,
  detail,
  onClose,
}: {
  message: string;
  detail: string | undefined;
  onClose: () => void;
}) {
  return (
    <>
      <PanelEmpty message={message} detail={detail} className="py-6" />
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onClose}>
          Close
        </Button>
      </DialogFooter>
    </>
  );
}

function DatabaseForm({
  workspace,
  backup,
  options,
  onClose,
  onBusyChange,
}: DialogProps & { options: Options; onBusyChange: (busy: boolean) => void }) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const { min_gib: minGib, max_gib: maxGib, default_gib: defaultGib } = options.volume;
  const [engine, setEngine] = useState(options.engines[0]?.engine);
  const [name, setName] = useState("");
  const [size, setSize] = useState(options.sizes[0]?.name);
  const [cacheChosen, setCacheChosen] = useState(false);
  const [diskGib, setDiskGib] = useState(backup ? "" : String(defaultGib));
  const [highAvailability, setHighAvailability] = useState(false);
  const [publicAddress, setPublicAddress] = useState(true);
  const publicId = useId();
  const highAvailabilityId = useId();

  const cache = !backup && engine === "valkey" && cacheChosen;
  const chosen = options.sizes.find((offered) => offered.name === size);
  const standbyCost = chosen
    ? `The standby bills at ${standbyRateShare(chosen)} of the primary's rate, and its disk at the full rate.`
    : "The standby and its disk bill on top.";
  const disk = diskGib.trim() === "" ? undefined : Number(diskGib);
  const diskValid =
    disk === undefined
      ? Boolean(backup)
      : Number.isInteger(disk) && disk >= minGib && disk <= maxGib;
  const nameError = resourceNameError(name.trim());
  const ready =
    nameError === null &&
    size !== undefined &&
    (backup !== undefined || engine !== undefined) &&
    (cache || diskValid);

  const create = useMutation({
    mutationFn: () => {
      if (size === undefined) throw new Error("Choose a size.");
      const base = {
        name: name.trim(),
        size,
        ...(highAvailability ? { high_availability: true } : {}),
        ...(publicAddress ? { public: true } : {}),
      };
      if (backup) {
        return createDatabase(workspace, { ...base, restore_from: backup.id, volume_gib: disk });
      }
      if (cache) return createDatabase(workspace, { ...base, engine, mode: "cache" });
      return createDatabase(workspace, { ...base, engine, mode: "durable", volume_gib: disk });
    },
    onMutate: () => onBusyChange(true),
    onSettled: () => onBusyChange(false),
    onSuccess: (database) => {
      void refreshDatabases(queryClient, workspace);
      void navigate({
        to: "/w/$workspace/databases/$databaseId",
        params: { workspace, databaseId: database.id },
      });
    },
  });

  if (create.error instanceof ApiError && create.error.code === "unsupported") {
    return (
      <Unavailable
        message={backup ? "This backup can't be restored here" : "This database can't be created"}
        detail={create.error.message}
        onClose={onClose}
      />
    );
  }

  return (
    <form
      className="flex min-w-0 flex-col gap-4"
      onSubmit={(event) => {
        event.preventDefault();
        if (ready && !create.isPending) create.mutate();
      }}
    >
      <fieldset disabled={create.isPending} className="flex min-w-0 flex-col gap-4">
        {backup ? null : (
          <div className="flex flex-col gap-1.5">
            <span className="text-xs font-medium text-muted-foreground">Engine</span>
            <div role="radiogroup" aria-label="Engine" className="grid grid-cols-2 gap-1.5">
              {options.engines.map((option) => (
                <RadioOption
                  key={option.engine}
                  selected={engine === option.engine}
                  onSelect={() => setEngine(option.engine)}
                  title={engineLabel(option)}
                  detail={ENGINE_DETAILS[option.engine]}
                />
              ))}
            </div>
          </div>
        )}
        <label className="block text-xs font-medium text-muted-foreground">
          Name
          <Input
            autoFocus
            value={name}
            onChange={(event) => setName(event.target.value)}
            placeholder="database-name"
            className="font-mono mt-1"
            aria-invalid={name !== "" && nameError !== null}
          />
          {name !== "" && nameError ? (
            <span className="mt-1 block font-normal">{nameError}</span>
          ) : null}
        </label>
        <DatabaseSizeOptions
          sizes={options.sizes}
          highAvailability={highAvailability}
          value={size}
          onChange={setSize}
        />
        {!backup && engine === "valkey" ? (
          <div className="flex flex-col gap-1.5">
            <span className="text-xs font-medium text-muted-foreground">Data</span>
            <div role="radiogroup" aria-label="Data" className="grid grid-cols-2 gap-1.5">
              <RadioOption
                selected={!cacheChosen}
                onSelect={() => setCacheChosen(false)}
                title="Durable"
                detail="Kept on a disk and backed up daily"
              />
              <RadioOption
                selected={cacheChosen}
                onSelect={() => setCacheChosen(true)}
                title="Cache"
                detail="In memory only, gone after a restart"
              />
            </div>
          </div>
        ) : null}
        {cache ? null : (
          <label className="block text-xs font-medium text-muted-foreground">
            Disk size in GiB
            <Input
              value={diskGib}
              onChange={(event) => setDiskGib(event.target.value)}
              inputMode="numeric"
              placeholder={backup ? "Same as the backup" : undefined}
              aria-invalid={disk !== undefined && !diskValid}
              className="font-mono mt-1"
            />
            <span
              className={
                disk !== undefined && !diskValid
                  ? "mt-1 block font-normal text-destructive"
                  : "mt-1 block font-normal"
              }
            >
              Between {minGib} and {maxGib.toLocaleString()} GiB. A disk can grow later and never
              shrinks.
            </span>
          </label>
        )}
        <div className="flex items-start gap-2.5 text-sm">
          <Checkbox
            id={publicId}
            className="mt-0.5"
            checked={publicAddress}
            onCheckedChange={(checked) => setPublicAddress(checked === true)}
          />
          <label htmlFor={publicId} className="min-w-0">
            Public address
            <span className="block text-xs text-muted-foreground">
              {publicAddress
                ? "Open to the internet, behind TLS and the password."
                : "Only workloads in this workspace can connect."}
            </span>
          </label>
        </div>
        <div className="flex items-start gap-2.5 text-sm">
          <Checkbox
            id={highAvailabilityId}
            className="mt-0.5"
            checked={highAvailability}
            onCheckedChange={(checked) => setHighAvailability(checked === true)}
          />
          <label htmlFor={highAvailabilityId} className="min-w-0">
            High availability
            <span className="block text-xs text-muted-foreground">
              {highAvailability
                ? `A standby in another zone takes over when the primary fails and serves reads. ${standbyCost}`
                : "One machine. Nothing takes over if it fails."}
            </span>
          </label>
        </div>
      </fieldset>
      <div className="flex items-center gap-2">
        <Button pending={create.isPending} type="submit" size="sm" disabled={!ready}>
          {backup ? "Restore database" : "Create database"}
        </Button>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          disabled={create.isPending}
          onClick={onClose}
        >
          Cancel
        </Button>
      </div>
      <ActionError error={create.error} />
    </form>
  );
}
