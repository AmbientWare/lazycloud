import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Eye, EyeOff, RotateCw, Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { CopyButton } from "@/components/shared/CopyButton";
import { LiveRelativeTime } from "@/components/shared/LiveTime";
import { LinearTab, LinearTabsList } from "@/components/shared/LinearSelect";
import { NewButton } from "@/components/shared/NewButton";
import { PanelEmpty } from "@/components/shared/PanelEmpty";
import { PanelError } from "@/components/shared/PanelError";
import { RadioOption } from "@/components/shared/RadioOption";
import { RowsSkeleton } from "@/components/shared/RowsSkeleton";
import { StatusChip } from "@/components/shared/StatusChip";
import { StubKindIcon } from "@/components/shared/StubKindIcon";
import { Button } from "@/components/ui/button";
import { CodeBlock } from "@/components/ui/code-block";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Tabs, TabsContent } from "@/components/ui/tabs";
import type { Schemas } from "@/lib/api/client";
import {
  createDatabaseCredential,
  databaseCredentialsQueryOptions,
  deleteDatabaseCredential,
  refreshDatabaseCredentials,
  rotateDatabaseCredential,
} from "@/lib/queries/databases";
import { revealSecretValue } from "@/lib/queries/storage";
import { cn } from "@/lib/utils";
import { workloadRouteParams } from "@/lib/workload-route";

import { PublicAddressDialog } from "./DatabaseDialogs";

type Database = Schemas["Database"];
type Credential = Schemas["DatabaseCredential"];
type Access = Schemas["DatabaseCredentialAccess"];

const ACCESS: Record<Access, { label: string; detail: string }> = {
  admin: { label: "Admin", detail: "Every privilege" },
  read_write: { label: "Read-write", detail: "Reads and writes data" },
  read_only: { label: "Read-only", detail: "Reads data" },
};

const ACCESS_ORDER: Access[] = ["read_write", "read_only", "admin"];

const ROW_GRID =
  "grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1 px-3 py-2 md:grid-cols-[minmax(0,1fr)_5.5rem_5.5rem_7.5rem_auto]";

export function DatabaseCredentials({
  workspace,
  database,
  className,
}: {
  workspace: string;
  database: Database;
  className?: string;
}) {
  const query = useQuery(databaseCredentialsQueryOptions(workspace, database.id));
  const [view, setView] = useState("credentials");
  const [chosen, setChosen] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [rotating, setRotating] = useState<Credential | null>(null);
  const credentials = query.data ?? [];
  const selected = credentials.find((c) => c.name === chosen) ?? credentials[0];

  return (
    <Tabs
      value={view}
      onValueChange={setView}
      className={cn("panel flex min-h-0 flex-col overflow-hidden rounded-md", className)}
    >
      <LinearTabsList
        ariaLabel="Credential views"
        className="min-h-11 shrink-0 bg-card px-2"
        action={
          <NewButton
            label="New credential"
            disabled={!query.isSuccess}
            onClick={() => setCreating(true)}
          />
        }
      >
        <LinearTab value="credentials">Credentials</LinearTab>
        <LinearTab value="connect" disabled={!selected}>
          Connect
        </LinearTab>
      </LinearTabsList>
      <TabsContent value="credentials" className="m-0 min-h-0 flex-1 overflow-y-auto">
        {query.isPending ? (
          <RowsSkeleton rows={2} height="h-9" />
        ) : query.isError ? (
          <PanelError message={query.error.message} />
        ) : !selected ? (
          <PanelEmpty
            message="No credentials yet"
            detail="The database gets its default credential once it is created."
            className="h-40"
          />
        ) : (
          <ul aria-label="Credentials" className="divide-y divide-border/60">
            {credentials.map((credential) => (
              <CredentialRow
                key={credential.name}
                workspace={workspace}
                database={database}
                credential={credential}
                selected={credential.name === selected.name}
                onSelect={() => setChosen(credential.name)}
                onRotate={() => setRotating(credential)}
              />
            ))}
          </ul>
        )}
      </TabsContent>
      <TabsContent value="connect" className="m-0 min-h-0 flex-1 overflow-y-auto">
        {selected ? (
          <CredentialConnect workspace={workspace} database={database} credential={selected} />
        ) : null}
      </TabsContent>
      {creating ? (
        <CreateCredentialDialog
          workspace={workspace}
          database={database}
          onCreated={(credential) => setChosen(credential.name)}
          onClose={() => setCreating(false)}
        />
      ) : null}
      {rotating ? (
        <RotateCredentialDialog
          workspace={workspace}
          database={database}
          credential={rotating}
          onClose={() => setRotating(null)}
        />
      ) : null}
    </Tabs>
  );
}

function CredentialRow({
  workspace,
  database,
  credential,
  selected,
  onSelect,
  onRotate,
}: {
  workspace: string;
  database: Database;
  credential: Credential;
  selected: boolean;
  onSelect: () => void;
  onRotate: () => void;
}) {
  const queryClient = useQueryClient();
  const remove = useMutation({
    mutationFn: () => deleteDatabaseCredential(workspace, database.id, credential.name),
    onSuccess: () => refreshDatabaseCredentials(queryClient, workspace, database.id),
  });
  const urlSecret = database.public ? credential.url_secret : undefined;

  return (
    <li
      aria-label={`Credential ${credential.name}`}
      data-selected={selected}
      className={`interactive-row ${ROW_GRID}`}
    >
      <button
        type="button"
        aria-pressed={selected}
        onClick={onSelect}
        className="flex min-w-0 items-baseline gap-2 text-left"
      >
        <span className="font-mono truncate text-sm font-medium text-foreground">
          {credential.name}
        </span>
        {credential.default ? (
          <span className="shrink-0 text-2xs text-muted-foreground">Default</span>
        ) : null}
      </button>
      <div className="col-span-2 row-start-2 flex min-w-0 flex-wrap items-center gap-x-4 gap-y-1 md:contents">
        <span className="text-xs text-muted-foreground">{ACCESS[credential.access].label}</span>
        <StatusChip status={credential.state} />
        <span className="text-2xs text-muted-foreground">
          {credential.rotated_at === credential.created_at ? "Created" : "Rotated"}{" "}
          <LiveRelativeTime value={credential.rotated_at} />
        </span>
      </div>
      <div className="col-start-2 row-start-1 flex items-center justify-end gap-1 md:col-start-5">
        {urlSecret ? (
          <CopyButton
            value={() => revealSecretValue(workspace, urlSecret)}
            label={`URL of ${credential.name}`}
            size="icon-sm"
            className="shrink-0"
          />
        ) : null}
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          disabled={remove.isPending}
          onClick={onRotate}
          aria-label={`Rotate credential ${credential.name}`}
          title="Rotate password"
        >
          <RotateCw />
        </Button>
        {credential.default ? (
          <span className="size-8" aria-hidden="true" />
        ) : (
          <ConfirmButton
            label={`Delete credential ${credential.name}`}
            icon={Trash2}
            pending={remove.isPending}
            onConfirm={() => remove.mutate()}
          />
        )}
      </div>
      {credential.state === "failed" && credential.message ? (
        <p className="col-span-full text-xs text-destructive">{credential.message}</p>
      ) : null}
      <ActionError error={remove.error} className="col-span-full text-right" />
    </li>
  );
}

function CredentialConnect({
  workspace,
  database,
  credential,
}: {
  workspace: string;
  database: Database;
  credential: Credential;
}) {
  const [opening, setOpening] = useState(false);
  const handle = database.name.replaceAll("-", "_");
  const kind = database.engine === "postgres" ? "Postgres" : "Valkey";
  const listed = credential.default ? handle : `${handle}.credential("${credential.name}")`;

  return (
    <div className="min-w-0 space-y-3 p-3">
      <p className="text-xs text-muted-foreground">
        Connecting as <span className="font-mono text-foreground">{credential.name}</span>, the
        credential selected under Credentials.
      </p>
      <CodeBlock bodyClassName="p-3">
        {`${handle} = ${kind}("${database.name}")\n\n@app.function(databases=[${listed}])\ndef query():\n    url = os.environ[${listed}.url_secret]`}
      </CodeBlock>
      {database.public ? (
        <div className="min-w-0 space-y-2">
          {credential.url_secret ? (
            <SecretUrl
              key={`${credential.name}-url`}
              workspace={workspace}
              label="URL"
              secret={credential.url_secret}
              owner={credential.name}
            />
          ) : null}
          {credential.read_url_secret ? (
            <SecretUrl
              key={`${credential.name}-read`}
              workspace={workspace}
              label="Read URL"
              secret={credential.read_url_secret}
              owner={credential.name}
            />
          ) : null}
          <p className="text-xs leading-5 text-muted-foreground">
            Workloads that list the database connect inside the workspace. Anyone on the internet
            who has this URL can connect too, over TLS only.
          </p>
        </div>
      ) : (
        <div className="flex min-w-0 flex-wrap items-center justify-between gap-3">
          <p className="max-w-prose text-xs leading-5 text-muted-foreground">
            Only workloads that list the database can reach {credential.name}. Make the database
            public to connect from the internet.
          </p>
          {database.public === false ? (
            <Button type="button" variant="outline" size="sm" onClick={() => setOpening(true)}>
              Make public
            </Button>
          ) : null}
        </div>
      )}
      {opening ? (
        <PublicAddressDialog
          workspace={workspace}
          database={database}
          onClose={() => setOpening(false)}
        />
      ) : null}
    </div>
  );
}

function SecretUrl({
  workspace,
  label,
  secret,
  owner,
}: {
  workspace: string;
  label: string;
  secret: string;
  owner: string;
}) {
  const [value, setValue] = useState<string | null>(null);
  const reveal = useMutation({
    mutationFn: () => revealSecretValue(workspace, secret),
    onSuccess: setValue,
  });
  const name = `${label.toLowerCase()} of ${owner}`;

  return (
    <div className="grid min-w-0 grid-cols-[4.5rem_minmax(0,1fr)] items-center gap-3">
      <span className="text-xs text-muted-foreground">{label}</span>
      <div className="flex h-9 min-w-0 items-center gap-1 rounded-md border border-input bg-muted pl-3">
        <code
          aria-live="polite"
          className="font-mono min-w-0 flex-1 truncate text-xs text-foreground"
          title={value ?? undefined}
        >
          {value ?? "••••••••••••••••"}
        </code>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          pending={reveal.isPending}
          icon={value === null ? <Eye /> : <EyeOff />}
          onClick={() => {
            if (value === null) reveal.mutate();
            else setValue(null);
          }}
          aria-label={`${value === null ? "Reveal" : "Hide"} ${name}`}
          title={value === null ? "Reveal" : "Hide"}
        />
        {value === null ? (
          <CopyButton
            value={() => revealSecretValue(workspace, secret)}
            label={name}
            size="icon-sm"
            className="shrink-0"
          />
        ) : (
          <CopyButton value={value} label={name} size="icon-sm" className="mr-1 shrink-0" />
        )}
      </div>
      <ActionError error={reveal.error} className="col-span-full text-right" />
    </div>
  );
}

function CreateCredentialDialog({
  workspace,
  database,
  onCreated,
  onClose,
}: {
  workspace: string;
  database: Database;
  onCreated: (credential: Credential) => void;
  onClose: () => void;
}) {
  const queryClient = useQueryClient();
  const [name, setName] = useState("");
  const [access, setAccess] = useState<Access>("read_write");
  const create = useMutation({
    mutationFn: () =>
      createDatabaseCredential(workspace, database.id, { name: name.trim(), access }),
    onSuccess: (credential) => {
      onCreated(credential);
      onClose();
      return refreshDatabaseCredentials(queryClient, workspace, database.id);
    },
  });
  const ready = name.trim() !== "";

  return (
    <Dialog open onOpenChange={(next) => (next || create.isPending ? undefined : onClose())}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>New credential</DialogTitle>
          <DialogDescription>
            A user of {database.name} with a password of its own, so a workload can connect with
            only the access it needs.
          </DialogDescription>
        </DialogHeader>
        <form
          className="flex min-w-0 flex-col gap-4"
          onSubmit={(event) => {
            event.preventDefault();
            if (ready && !create.isPending) create.mutate();
          }}
        >
          <fieldset disabled={create.isPending} className="flex min-w-0 flex-col gap-4">
            <label className="block text-xs font-medium text-muted-foreground">
              Name
              <Input
                autoFocus
                value={name}
                onChange={(event) => setName(event.target.value)}
                placeholder="reporting"
                className="font-mono mt-1"
              />
              <span className="mt-1 block font-normal">
                Lower-case letters, digits and underscores, starting with a letter.
              </span>
            </label>
            <div className="flex flex-col gap-1.5">
              <span className="text-xs font-medium text-muted-foreground">Access</span>
              <div role="radiogroup" aria-label="Access" className="grid grid-cols-3 gap-1.5">
                {ACCESS_ORDER.map((option) => (
                  <RadioOption
                    key={option}
                    selected={access === option}
                    onSelect={() => setAccess(option)}
                    title={ACCESS[option].label}
                    detail={ACCESS[option].detail}
                  />
                ))}
              </div>
            </div>
          </fieldset>
          <div className="flex items-center gap-2">
            <Button pending={create.isPending} type="submit" size="sm" disabled={!ready}>
              Create credential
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
      </DialogContent>
    </Dialog>
  );
}

function RotateCredentialDialog({
  workspace,
  database,
  credential,
  onClose,
}: {
  workspace: string;
  database: Database;
  credential: Credential;
  onClose: () => void;
}) {
  const queryClient = useQueryClient();
  const rotate = useMutation({
    mutationFn: () => rotateDatabaseCredential(workspace, database.id, credential.name),
    onSuccess: () => refreshDatabaseCredentials(queryClient, workspace, database.id),
  });

  if (rotate.data) {
    const restarted = rotate.data.restarted_workloads;
    return (
      <Dialog open onOpenChange={(next) => (next ? undefined : onClose())}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>Rotated {credential.name}</DialogTitle>
            <DialogDescription>
              {restarted.length === 0
                ? "No workload uses it, so none restarts."
                : "These workloads restart with the new password once the database takes it."}
            </DialogDescription>
          </DialogHeader>
          {restarted.length > 0 ? (
            <ul aria-label="Restarted workloads" className="space-y-1.5 text-sm">
              {restarted.map((workload) => (
                <li key={`${workload.app}:${workload.kind}:${workload.name}`}>
                  <Link
                    to="/w/$workspace/apps/$app/workloads/$kind/$name"
                    params={workloadRouteParams(workspace, workload)}
                    className="interactive-link inline-flex min-w-0 items-center gap-2"
                  >
                    <StubKindIcon kind={workload.kind} className="size-3.5 shrink-0" />
                    <span className="font-mono truncate">{workload.name}</span>
                    <span className="text-xs text-muted-foreground">{workload.app}</span>
                  </Link>
                </li>
              ))}
            </ul>
          ) : null}
          <DialogFooter>
            <Button type="button" onClick={onClose}>
              Done
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    );
  }

  return (
    <ConfirmDialog
      open
      onCancel={onClose}
      title={`Rotate ${credential.name}?`}
      description={`${credential.name} gets a new password and the old one stops signing in now. Every workload that uses ${credential.name} restarts with the new password; connections from outside the workspace need the new URL.`}
      confirmLabel="Rotate credential"
      icon={<RotateCw />}
      pending={rotate.isPending}
      error={rotate.error}
      onConfirm={() => rotate.mutate()}
    />
  );
}
