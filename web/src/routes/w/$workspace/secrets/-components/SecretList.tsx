import { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Eye, EyeOff, Pencil, Search, Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { CliHint } from "@/components/shared/CliHint";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { ContentTransition } from "@/components/shared/ContentTransition";
import { CopyButton } from "@/components/shared/CopyButton";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { ResourceWorkloadLinks } from "@/components/shared/ResourceWorkloadLinks";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import type { Schemas } from "@/lib/api/client";
import { deleteSecret, revealSecretValue, secretsQueryOptions } from "@/lib/queries/storage";
import { workspaceQueryKeys } from "@/lib/queries/workspace-keys";
import { asError } from "@/lib/utils";

import { SecretDialog } from "./SecretDialog";

type Secret = Schemas["Secret"];

const DATABASE_PREFIX = "LAZYCLOUD_DB_";

const ROW_GRID =
  "grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1.5 px-3 md:grid-cols-[minmax(0,1fr)_minmax(0,1.25fr)_10rem_8.5rem] md:gap-x-4";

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
  const [rotating, setRotating] = useState<Secret | null>(null);
  const [search, setSearch] = useState("");

  const all = query.data ?? [];
  const term = search.trim().toLowerCase();
  const shown = term ? all.filter((secret) => matches(secret, term)) : all;
  const own = shown.filter((secret) => !secret.name.startsWith(DATABASE_PREFIX));
  const kept = shown.filter((secret) => secret.name.startsWith(DATABASE_PREFIX));

  return (
    <ContentTransition pending={query.isPending} className="flex min-h-full flex-col">
      {query.isPending ? (
        <SecretsSkeleton />
      ) : query.isError ? (
        <PanelError message={query.error.message} />
      ) : all.length === 0 ? (
        <div className="flex flex-1 flex-col items-center justify-center gap-3 p-6">
          <PanelEmpty
            message="No secrets"
            detail="A workload that lists a secret gets it as an environment variable. Create one here or from the CLI."
          />
          <CliHint command='lazycloud secret create NAME "$VALUE"' className="w-full max-w-sm" />
        </div>
      ) : (
        <>
          <div className="sticky top-0 z-10 border-b border-border bg-card px-3 py-2">
            <div className="relative md:max-w-72">
              <Search
                className="pointer-events-none absolute top-2 left-2.5 size-4 text-muted-foreground"
                aria-hidden="true"
              />
              <Input
                type="search"
                className="h-8 pl-8 text-xs"
                aria-label="Search secrets and workloads"
                placeholder="Search secrets and workloads"
                value={search}
                onChange={(event) => setSearch(event.target.value)}
              />
            </div>
          </div>
          {shown.length === 0 ? (
            <PanelEmpty
              message={`No secrets match "${search.trim()}"`}
              detail="Search matches secret names and the workloads that use them."
              className="flex-1 p-6"
            />
          ) : null}
          {own.length > 0 ? (
            <ul aria-label="Your secrets" className="divide-y divide-border">
              {own.map((secret) => (
                <SecretRow
                  key={rowKey(workspace, secret)}
                  workspace={workspace}
                  secret={secret}
                  onRotate={() => setRotating(secret)}
                />
              ))}
            </ul>
          ) : null}
          {own.length === 0 && kept.length > 0 && !term ? (
            <PanelEmpty
              message="No secrets of your own"
              detail="Create one for an API key or token a workload needs."
              className="p-6"
            />
          ) : null}
          {kept.length > 0 ? (
            <section aria-labelledby="database-secrets" className="border-t border-border">
              <div className="bg-muted/25 px-3 py-2">
                <h2 id="database-secrets" className="text-sm font-medium text-foreground">
                  Database secrets
                </h2>
                <p className="mt-0.5 text-xs text-muted-foreground">
                  LazyCloud keeps these for your databases and deletes them with the database. You
                  can reveal and copy them, not change them.
                </p>
              </div>
              <ul aria-label="Database secrets" className="divide-y divide-border border-t">
                {kept.map((secret) => (
                  <SecretRow
                    key={rowKey(workspace, secret)}
                    workspace={workspace}
                    secret={secret}
                  />
                ))}
              </ul>
            </section>
          ) : null}
        </>
      )}
      {creating ? (
        <SecretDialog workspace={workspace} onClose={() => onCreatingChange(false)} />
      ) : null}
      {rotating ? (
        <SecretDialog workspace={workspace} secret={rotating} onClose={() => setRotating(null)} />
      ) : null}
    </ContentTransition>
  );
}

function matches(secret: Secret, term: string) {
  return (
    secret.name.toLowerCase().includes(term) ||
    secret.used_by.some(
      (workload) =>
        workload.name.toLowerCase().includes(term) || workload.app.toLowerCase().includes(term),
    )
  );
}

function rowKey(workspace: string, secret: Secret) {
  return JSON.stringify([workspace, secret.name, secret.created_at, secret.updated_at]);
}

function SecretsSkeleton() {
  return (
    <div aria-hidden="true">
      <div className="border-b border-border px-3 py-2">
        <Skeleton className="h-8 w-full md:w-72" />
      </div>
      <div className="divide-y divide-border">
        {Array.from({ length: 4 }, (_, index) => (
          <div key={index} className={`${ROW_GRID} py-3`}>
            <Skeleton className="h-4 w-40" />
            <Skeleton className="col-span-2 h-3 w-32 md:col-span-1" />
            <Skeleton className="col-span-2 h-3 w-24 md:col-span-1" />
            <Skeleton className="col-start-2 row-start-1 h-7 w-20 justify-self-end md:col-start-4" />
          </div>
        ))}
      </div>
    </div>
  );
}

function SecretRow({
  workspace,
  secret,
  onRotate,
}: {
  workspace: string;
  secret: Secret;
  onRotate?: () => void;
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

  const revealed = revealedValue !== null;

  return (
    <li aria-label={`Secret ${secret.name}`} className={`interactive-row ${ROW_GRID} py-2.5`}>
      <span className="font-mono min-w-0 truncate text-sm font-medium text-foreground">
        {secret.name}
      </span>
      <div className="col-span-2 flex min-w-0 flex-wrap gap-x-4 gap-y-1 md:contents">
        <div className="min-w-0">
          <ResourceWorkloadLinks workspace={workspace} workloads={secret.used_by} limit={3} />
        </div>
        <span className="text-2xs text-muted-foreground">
          {secret.updated_at === secret.created_at ? "Created" : "Rotated"}{" "}
          <LiveRelativeTime value={secret.updated_at} />
        </span>
      </div>
      <div className="col-start-2 row-start-1 flex items-center justify-end gap-1 md:col-start-4">
        <Button
          variant="ghost"
          size="icon-sm"
          pending={revealing}
          disabled={remove.isPending}
          icon={revealed ? <EyeOff /> : <Eye />}
          onClick={() => void toggleReveal()}
          aria-label={`${revealed ? "Hide" : "Reveal"} secret ${secret.name}`}
          title={revealed ? "Hide value" : "Reveal value"}
        />
        {onRotate ? (
          <>
            <Button
              variant="ghost"
              size="icon-sm"
              disabled={remove.isPending}
              onClick={() => {
                hideValue();
                onRotate();
              }}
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
          </>
        ) : null}
      </div>
      {revealed ? (
        <div className="col-span-full mt-1 flex h-9 min-w-0 items-center rounded-md border border-input bg-muted pl-3">
          <code
            aria-live="polite"
            className="font-mono min-w-0 flex-1 truncate text-xs text-foreground"
            title={revealedValue}
          >
            {revealedValue}
          </code>
          <CopyButton
            value={revealedValue}
            label={`secret ${secret.name}`}
            size="icon-sm"
            className="mr-1 shrink-0"
          />
        </div>
      ) : null}
      <ActionError error={remove.error} className="col-span-full text-right" />
      <ActionError error={revealError} className="col-span-full text-right" />
    </li>
  );
}
