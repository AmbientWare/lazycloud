import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Eye, EyeOff, RotateCw, Trash2 } from "lucide-react";

import { ActionError } from "@/components/shared/ActionError";
import { ConfirmButton } from "@/components/shared/ConfirmButton";
import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { CopyButton } from "@/components/shared/CopyButton";
import { DisclosureChevron } from "@/components/shared/DisclosureChevron";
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

type Database = Schemas["Database"];
type Credential = Schemas["DatabaseCredential"];
type Access = Schemas["DatabaseCredentialAccess"];

const ACCESS: Record<Access, { label: string; detail: string }> = {
  admin: { label: "Admin", detail: "Every privilege" },
  read_write: { label: "Read-write", detail: "Reads and writes data" },
  read_only: { label: "Read-only", detail: "Reads data" },
};

const ACCESS_ORDER: Access[] = ["read_write", "read_only", "admin"];

const HOLDS: Record<Schemas["DatabaseCredentialSecretHolds"], string> = {
  url: "URL",
  read_url: "Read URL",
  public_url: "Public URL",
  public_read_url: "Public read URL",
  password: "Password",
};

const HOLDS_ORDER = ["password", "url", "read_url", "public_url", "public_read_url"];

const ROW_GRID =
  "grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4 gap-y-1 px-3 py-2 md:grid-cols-[minmax(0,1fr)_auto_auto_auto]";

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
  const [open, setOpen] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [rotating, setRotating] = useState<Credential | null>(null);
  const credentials = query.data ?? [];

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
        <LinearTab value="connect">Connect</LinearTab>
      </LinearTabsList>
      <TabsContent value="credentials" className="m-0 min-h-0 flex-1 overflow-y-auto">
        {query.isPending ? (
          <RowsSkeleton rows={2} height="h-9" />
        ) : query.isError ? (
          <PanelError message={query.error.message} />
        ) : credentials.length === 0 ? (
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
                open={credential.name === open}
                onToggle={() => setOpen(credential.name === open ? null : credential.name)}
                onRotate={() => setRotating(credential)}
              />
            ))}
          </ul>
        )}
      </TabsContent>
      <TabsContent value="connect" className="m-0 min-h-0 flex-1 data-[state=active]:flex">
        <DatabaseConnect database={database} />
      </TabsContent>
      {creating ? (
        <CreateCredentialDialog
          workspace={workspace}
          database={database}
          onCreated={(credential) => setOpen(credential.name)}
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
  open,
  onToggle,
  onRotate,
}: {
  workspace: string;
  database: Database;
  credential: Credential;
  open: boolean;
  onToggle: () => void;
  onRotate: () => void;
}) {
  const queryClient = useQueryClient();
  const remove = useMutation({
    mutationFn: () => deleteDatabaseCredential(workspace, database.id, credential.name),
    onSuccess: () => refreshDatabaseCredentials(queryClient, workspace, database.id),
  });
  const urlSecret = database.public ? credential.url_secret : undefined;
  const urlHolder = credential.secrets.find((secret) => secret.holds === "url")?.name;

  return (
    <li aria-label={`Credential ${credential.name}`} className={`interactive-row ${ROW_GRID}`}>
      <button
        type="button"
        aria-expanded={open}
        onClick={onToggle}
        className="flex min-w-0 items-baseline gap-2 text-left"
      >
        <DisclosureChevron open={open} className="self-center" />
        <span className="font-mono truncate text-sm font-medium text-foreground">
          {credential.name}
        </span>
        {credential.default && credential.name !== "default" ? (
          <span className="shrink-0 text-2xs text-muted-foreground">Default</span>
        ) : null}
        <span className="shrink-0 text-xs text-muted-foreground">
          {ACCESS[credential.access].label}
        </span>
      </button>
      <div className="col-span-2 row-start-2 flex min-w-0 flex-wrap items-center gap-x-4 gap-y-1 md:contents">
        <StatusChip status={credential.state} />
        <span className="text-2xs whitespace-nowrap text-muted-foreground">
          {credential.rotated_at === credential.created_at ? "Created" : "Rotated"}{" "}
          <LiveRelativeTime value={credential.rotated_at} />
        </span>
      </div>
      <div className="col-start-2 row-start-1 flex items-center justify-end gap-1 md:col-start-4">
        {urlSecret ? (
          <CopyButton
            value={() => revealSecretValue(workspace, urlSecret)}
            label={`URL of ${credential.name}`}
            size="icon-sm"
            className="shrink-0"
          />
        ) : null}
        {credential.default ? null : (
          <ConfirmButton
            label={`Delete credential ${credential.name}`}
            icon={Trash2}
            pending={remove.isPending}
            onConfirm={() => remove.mutate()}
          />
        )}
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
      </div>
      {open ? (
        <ul
          aria-label={`Connection details of ${credential.name}`}
          className="col-span-full min-w-0 space-y-1.5 py-2 pl-5"
        >
          <ConnectionField label="Username" owner={credential.name} value={credential.username} />
          {credential.default || !urlHolder ? null : (
            <ConnectionField
              label="Password"
              owner={credential.name}
              read={async () =>
                decodeURIComponent(new URL(await revealSecretValue(workspace, urlHolder)).password)
              }
            />
          )}
          {[...credential.secrets]
            .sort((a, b) => HOLDS_ORDER.indexOf(a.holds) - HOLDS_ORDER.indexOf(b.holds))
            .map((secret) => (
              <ConnectionField
                key={secret.name}
                label={HOLDS[secret.holds]}
                owner={credential.name}
                secret={secret.name}
                read={() => revealSecretValue(workspace, secret.name)}
              />
            ))}
        </ul>
      ) : null}
      {credential.state === "failed" && credential.message ? (
        <p className="col-span-full text-xs text-destructive">{credential.message}</p>
      ) : null}
      <ActionError error={remove.error} className="col-span-full text-right" />
    </li>
  );
}

type ConnectClient = { name: string; packages: string; body: (handle: string) => string };

const CONNECT_CLIENTS: Record<Database["engine"], ConnectClient[]> = {
  postgres: [
    {
      name: "psycopg",
      packages: '"psycopg[binary]"',
      body: (handle) => `def query():
    import psycopg

    with psycopg.connect(${handle}.url) as connection:
        return connection.execute("select now()").fetchone()`,
    },
    {
      name: "SQLAlchemy",
      packages: '"sqlalchemy", "psycopg2-binary"',
      body: (handle) => `def query():
    from sqlalchemy import create_engine, text

    with create_engine(${handle}.url).connect() as connection:
        return connection.execute(text("select now()")).scalar()`,
    },
    {
      name: "asyncpg",
      packages: '"asyncpg"',
      body: (handle) => `async def query():
    import asyncpg

    connection = await asyncpg.connect(${handle}.url)
    try:
        return await connection.fetchval("select now()")
    finally:
        await connection.close()`,
    },
  ],
  valkey: [
    {
      name: "valkey",
      packages: '"valkey"',
      body: (handle) => `def query():
    import valkey

    return valkey.Valkey.from_url(${handle}.url).ping()`,
    },
    {
      name: "redis",
      packages: '"redis"',
      body: (handle) => `def query():
    import redis

    return redis.Redis.from_url(${handle}.url).ping()`,
    },
  ],
};

function DatabaseConnect({ database }: { database: Database }) {
  const clients = CONNECT_CLIENTS[database.engine];
  const [chosen, setChosen] = useState(clients[0].name);
  const client = clients.find((item) => item.name === chosen) ?? clients[0];
  const handle = database.name.replaceAll("-", "_");
  const kind = database.engine === "postgres" ? "Postgres" : "Valkey";

  return (
    <Tabs
      value={client.name}
      onValueChange={setChosen}
      className="flex min-h-0 min-w-0 flex-1 flex-col gap-3 p-3"
    >
      <TabsContent value={client.name} className="m-0 flex min-h-0 flex-1 flex-col">
        <CodeBlock
          className="min-h-0 flex-1"
          bodyClassName="p-3"
          header={
            <LinearTabsList ariaLabel="Client library" className="bg-card px-1">
              {clients.map((item) => (
                <LinearTab key={item.name} value={item.name} className="h-8 text-xs">
                  {item.name}
                </LinearTab>
              ))}
            </LinearTabsList>
          }
        >
          {`from lazycloud import App, Image, ${kind}

app = App("${database.name}")
${handle} = ${kind}("${database.name}")

@app.function(
    image=Image().add_python_packages([${client.packages}]),
    databases=[${handle}],
)
${client.body(handle)}`}
        </CodeBlock>
      </TabsContent>
      <p className="shrink-0 text-xs leading-5 text-muted-foreground">
        <code className="font-mono text-foreground">{`${handle}.credential("name")`}</code> connects
        as another credential.{" "}
        {database.public
          ? "Outside a workload, use a credential's public URL."
          : "Only workloads that list it can connect."}
      </p>
    </Tabs>
  );
}

function ConnectionField({
  label,
  owner,
  secret,
  value: shown,
  read,
}: {
  label: string;
  owner: string;
  secret?: string;
  value?: string;
  read?: () => Promise<string>;
}) {
  const [revealed, setRevealed] = useState<string | null>(null);
  const reveal = useMutation({
    mutationFn: async () => (read ? read() : ""),
    onSuccess: setRevealed,
  });
  const value = shown ?? revealed;
  const name = `${label.toLowerCase()} of ${owner}`;

  return (
    <li className="grid min-w-0 grid-cols-[6.5rem_minmax(0,1fr)] items-center gap-x-3">
      <span className="truncate text-xs text-muted-foreground" title={secret}>
        {label}
      </span>
      <div className="flex h-8 min-w-0 items-center gap-1 rounded-md border border-input bg-muted pl-3">
        <code
          aria-live="polite"
          className="font-mono min-w-0 flex-1 truncate text-xs text-foreground"
          title={value ?? undefined}
        >
          {value ?? "••••••••••••••••"}
        </code>
        {read ? (
          <Button
            type="button"
            variant="ghost"
            size="icon-sm"
            pending={reveal.isPending}
            icon={revealed === null ? <Eye /> : <EyeOff />}
            onClick={() => {
              if (revealed === null) reveal.mutate();
              else setRevealed(null);
            }}
            aria-label={`${revealed === null ? "Reveal" : "Hide"} ${name}`}
            title={revealed === null ? "Reveal" : "Hide"}
          />
        ) : null}
        <CopyButton
          value={value ?? read ?? ""}
          label={name}
          size="icon-sm"
          className="mr-1 shrink-0"
        />
      </div>
      <ActionError error={reveal.error} className="col-span-full text-right" />
    </li>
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
