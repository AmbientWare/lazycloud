import { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Eye, EyeOff, KeyRound, Pencil, Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { CopyButton } from "@/components/shared/CopyButton";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { PanelError } from "@/components/shared/PanelError";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import {
  deleteSecret,
  revealSecretValue,
  setSecret,
  secretsQueryOptions,
} from "@/lib/queries/storage";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";
import type { Schemas } from "@/lib/api/client";
import { asError } from "@/lib/utils";
import { ResourceWorkloadLinks } from "@/components/shared/ResourceWorkloadLinks";

export function SecretList({
  workspace,
  creating,
  onCreatingChange,
}: {
  workspace: string;
  creating: boolean;
  onCreatingChange: (open: boolean) => void;
}) {
  const query = useQuery(secretsQueryOptions(workspace));
  const [editing, setEditing] = useState<string | null>(null);

  return (
    <ContentTransition
      pending={query.isPending}
      className="flex min-h-full flex-col lg:h-full lg:min-h-0"
    >
      <div className="min-h-[24rem] flex-1 divide-y divide-border overflow-visible lg:min-h-0 lg:overflow-y-auto">
        <div
          aria-hidden="true"
          data-secret-table-header=""
          className="hidden min-h-11 grid-cols-[minmax(11rem,0.9fr)_minmax(14rem,1.35fr)_auto] items-center gap-4 px-4 py-2 text-2xs text-muted-foreground sm:grid"
        >
          <span>Secret</span>
          <span>Value</span>
          <span className="text-right">Actions</span>
        </div>
        {creating ? (
          <SecretForm
            workspace={workspace}
            mode="create"
            onDone={() => onCreatingChange(false)}
            onCancel={() => onCreatingChange(false)}
          />
        ) : null}
        {query.isPending ? (
          <SecretsSkeleton />
        ) : query.isError ? (
          <PanelError message={query.error.message} />
        ) : query.data.length === 0 && !creating ? (
          <PanelEmpty
            message="No secrets"
            detail="Create one to inject into a workload."
            className="p-6"
          />
        ) : (
          query.data.map((secret) =>
            editing === secret.name ? (
              <SecretForm
                key={secret.name}
                workspace={workspace}
                mode="update"
                name={secret.name}
                onDone={() => setEditing(null)}
                onCancel={() => setEditing(null)}
              />
            ) : (
              <SecretRow
                key={JSON.stringify([workspace, secret.name, secret.created_at, secret.updated_at])}
                workspace={workspace}
                secret={secret}
                onEdit={() => setEditing(secret.name)}
              />
            ),
          )
        )}
      </div>
    </ContentTransition>
  );
}

function SecretsSkeleton() {
  return (
    <div aria-hidden="true">
      {Array.from({ length: 3 }, (_, index) => (
        <div
          key={index}
          className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-3 px-4 py-3 sm:grid-cols-[minmax(11rem,0.9fr)_minmax(14rem,1.35fr)_auto] sm:gap-4"
        >
          <div className="space-y-2">
            <Skeleton className="h-4 w-40" />
            <Skeleton className="h-3 w-24" />
          </div>
          <Skeleton className="col-span-2 h-9 w-full sm:col-span-1" />
          <Skeleton className="col-start-2 row-start-1 h-7 w-16 sm:col-auto sm:row-auto" />
        </div>
      ))}
    </div>
  );
}

function SecretRow({
  workspace,
  secret,
  onEdit,
}: {
  workspace: string;
  secret: Schemas["Secret"];
  onEdit: () => void;
}) {
  const queryClient = useQueryClient();
  const [revealedValue, setRevealedValue] = useState<string | null>(null);
  const [revealing, setRevealing] = useState(false);
  const [revealError, setRevealError] = useState<string | null>(null);
  const revealRequest = useRef(0);
  useEffect(
    () => () => {
      revealRequest.current += 1;
    },
    [],
  );
  const remove = useMutation({
    mutationFn: () => deleteSecret(workspace, secret.name),
    onSuccess: () =>
      queryClient.invalidateQueries({ queryKey: workspaceQueryKeys.storage.secrets(workspace) }),
  });

  const toggleReveal = async () => {
    const request = ++revealRequest.current;
    if (revealedValue !== null) {
      setRevealedValue(null);
      setRevealError(null);
      return;
    }
    setRevealing(true);
    setRevealError(null);
    try {
      const value = await revealSecretValue(workspace, secret.name);
      if (request === revealRequest.current) setRevealedValue(value);
    } catch (error) {
      if (request === revealRequest.current) {
        setRevealError(asError(error, "Could not reveal the secret. Try again.").message);
      }
    } finally {
      if (request === revealRequest.current) setRevealing(false);
    }
  };

  const hideValue = () => {
    revealRequest.current += 1;
    setRevealing(false);
    setRevealedValue(null);
    setRevealError(null);
  };

  return (
    <div
      aria-label={`Secret ${secret.name}`}
      className="interactive-row group grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-3 px-4 py-3 sm:grid-cols-[minmax(11rem,0.9fr)_minmax(14rem,1.35fr)_auto] sm:gap-x-4"
    >
      <div className="min-w-0">
        <div className="flex min-w-0 items-center gap-2">
          <KeyRound className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
          <span className="font-mono truncate text-sm font-medium text-foreground">
            {secret.name}
          </span>
        </div>
        <p className="mt-1 pl-5.5 text-2xs text-muted-foreground">
          Rotated <LiveRelativeTime value={secret.updated_at} />
        </p>
        <div className="mt-1 pl-5.5">
          <ResourceWorkloadLinks workspace={workspace} workloads={secret.used_by} />
        </div>
      </div>

      <div className="col-span-2 flex h-9 min-w-0 items-center rounded-md border border-input bg-muted pl-3 transition-colors focus-within:border-ring sm:col-span-1">
        <code
          aria-live="polite"
          className="font-mono min-w-0 flex-1 truncate text-xs text-foreground"
        >
          {revealedValue ?? "********"}
        </code>
        <CopyButton
          value={revealedValue ?? ""}
          label={`secret ${secret.name}`}
          disabled={revealedValue === null}
          size="icon-sm"
          className={revealedValue === null ? "invisible shrink-0" : "shrink-0"}
        />
        <Button
          variant="ghost"
          size="icon-sm"
          className="mr-1 shrink-0"
          pending={revealing}
          disabled={remove.isPending}
          icon={revealedValue !== null ? <EyeOff /> : <Eye />}
          onClick={() => void toggleReveal()}
          aria-label={`${revealedValue !== null ? "Hide" : "Reveal"} secret ${secret.name}`}
          title={revealedValue !== null ? "Hide secret" : "Reveal secret"}
        />
      </div>

      <div className="col-start-2 row-start-1 flex items-center justify-end gap-1 sm:col-auto sm:row-auto">
        <Button
          variant="ghost"
          size="icon-sm"
          onClick={onEdit}
          aria-label={`Rotate secret ${secret.name}`}
          title="Rotate secret"
        >
          <Pencil />
        </Button>
        <ConfirmButton
          label={`Delete secret ${secret.name}`}
          icon={Trash2}
          onArm={hideValue}
          pending={remove.isPending}
          onConfirm={() => remove.mutate()}
        />
      </div>
      <ActionError error={remove.error} className="col-span-2 text-right sm:col-span-3" />
      <ActionError error={revealError} className="col-span-2 text-right sm:col-span-3" />
    </div>
  );
}

function SecretForm({
  workspace,
  mode,
  name: fixedName,
  onDone,
  onCancel,
}: {
  workspace: string;
  mode: "create" | "update";
  name?: string;
  onDone: () => void;
  onCancel: () => void;
}) {
  const queryClient = useQueryClient();
  const [name, setName] = useState(fixedName ?? "");
  const [value, setValue] = useState("");
  const mutation = useMutation({
    mutationFn: () =>
      mode === "create"
        ? setSecret(workspace, name.trim(), value, false)
        : setSecret(workspace, fixedName ?? name, value, true),
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: workspaceQueryKeys.storage.secrets(workspace),
      });
      onDone();
    },
  });

  return (
    <form
      className="grid gap-3 bg-muted/25 px-4 py-4 sm:grid-cols-[minmax(11rem,0.9fr)_minmax(14rem,1.35fr)_auto] sm:items-end sm:gap-4"
      onSubmit={(event) => {
        event.preventDefault();
        mutation.mutate();
      }}
    >
      <label className="min-w-0">
        <span className="micro-label mb-1.5 block">Secret</span>
        <Input
          autoFocus={mode === "create"}
          value={name}
          disabled={mode === "update"}
          onChange={(event) => setName(event.target.value)}
          placeholder="SECRET_NAME"
          className="font-mono"
        />
      </label>
      <label className="min-w-0">
        <span className="micro-label mb-1.5 block">
          {mode === "create" ? "Value" : "New value"}
        </span>
        <Input
          autoFocus={mode === "update"}
          value={value}
          onChange={(event) => setValue(event.target.value)}
          type="password"
        />
      </label>
      <div className="flex items-center justify-end gap-2">
        <Button
          type="submit"
          size="sm"
          pending={mutation.isPending}
          disabled={!value || (mode === "create" && !name.trim())}
        >
          {mode === "create" ? "Create secret" : "Rotate secret"}
        </Button>
        <Button type="button" variant="ghost" size="sm" onClick={onCancel}>
          Cancel
        </Button>
      </div>
      <ActionError error={mutation.error} className="sm:col-span-3 sm:text-right" />
    </form>
  );
}
